// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// ErrSlotUnavailable reports that a purpose has no usable slot right now: the
// schedule is off, the purpose has no slot, its model is not in the registry,
// the loop is paused, the hour is outside the slot's window, or no model is
// configured at all.
var ErrSlotUnavailable = errors.New("proactive: autonomy slot is not available")

// ErrPoolBudgetExhausted reports that a model pool (notably background) has
// hit its daily token cap and must sleep rather than fall back to primary.
var ErrPoolBudgetExhausted = errors.New("proactive: model pool daily budget exhausted")

// ModelRouter is the single way autonomous work calls a model. A purpose is
// resolved to its slot, the slot to a model, and every call is gated by the
// global pause, the slot's hours and its budget, then debited and recorded in
// the egress ledger (memory-and-autonomy-redesign.md, "模型调度表").
type ModelRouter struct {
	cfg      config.AutonomyConfig
	models   map[string]func() memory.PromptCompleter
	fallback func() memory.PromptCompleter
	now      func() time.Time
	budgets  *BudgetManager
	// slotBudgets carries the per-slot daily ceilings. They are fixed at
	// construction, so the manager is never mutated while calls are in flight.
	slotBudgets *BudgetManager
	loop        *LoopStore
	ledger      *security.EgressLedger
	// fallbackLocal reports whether the fallback model runs on this machine.
	// A router nobody told says no: unknown is not local.
	fallbackLocal func() bool
}

// NewModelRouter builds a router over the schedule. models maps a registry
// name to a completer factory; fallback is the primary model. A nil now
// means time.Now.
func NewModelRouter(db *sql.DB, cfg config.AutonomyConfig, models map[string]func() memory.PromptCompleter, fallback func() memory.PromptCompleter, now func() time.Time) *ModelRouter {
	if now == nil {
		now = time.Now
	}
	shared := NewBudgetManager(db)
	shared.now = now
	slots := NewBudgetManager(db)
	slots.now = now
	cfg.Normalize()
	for _, slot := range cfg.Slots {
		if slot.DailyLimitTokens > 0 {
			slots.SetDailyLimit(slotBucket(slot), slot.DailyLimitTokens)
		}
		if slot.Pool != nil && slot.Pool.DailyLimitTokens > 0 {
			slots.SetDailyLimit(poolBucket(config.SlotForPurpose(slot.Purpose)), slot.Pool.DailyLimitTokens)
		}
	}
	for slotName, pool := range cfg.ModelPools {
		if pool.DailyLimitTokens > 0 {
			slots.SetDailyLimit(poolBucket(slotName), pool.DailyLimitTokens)
		}
	}
	return &ModelRouter{
		cfg: cfg, models: models, fallback: fallback, now: now,
		budgets: shared, slotBudgets: slots, loop: NewLoopStore(db), ledger: security.NewEgressLedger(db),
	}
}

// WithFallbackLocalCheck declares whether the fallback model — the primary,
// for a slot that names none — runs on this machine. Callers that send it
// anything the node must not export ask before they do.
func (r *ModelRouter) WithFallbackLocalCheck(f func() bool) *ModelRouter {
	r.fallbackLocal = f
	return r
}

// FallbackIsLocal reports whether the fallback model runs on this machine.
func (r *ModelRouter) FallbackIsLocal() bool {
	return r.fallbackLocal != nil && r.fallbackLocal()
}

// UsesFallback reports whether a slot runs on the fallback model rather than
// one it names itself.
func (r *ModelRouter) UsesFallback(slot config.AutonomySlot) bool {
	name := strings.TrimSpace(slot.Model)
	return name == "" || name == "primary"
}

// slotBucket names the per-slot budget row that carries the slot's own daily
// ceiling, beside the shared bucket it draws from.
func slotBucket(slot config.AutonomySlot) string {
	return slot.Bucket + ":" + strings.TrimSpace(slot.Purpose)
}

func poolBucket(slotName string) string {
	return "pool:" + strings.ToLower(strings.TrimSpace(slotName))
}

func (r *ModelRouter) poolFor(purpose string, slot config.AutonomySlot) (string, *config.ModelPool) {
	slotName := config.SlotForPurpose(purpose)
	if slot.Pool != nil {
		return slotName, slot.Pool
	}
	if r.cfg.ModelPools != nil {
		if p, ok := r.cfg.ModelPools[slotName]; ok && len(p.Members) > 0 {
			cp := p
			return slotName, &cp
		}
	}
	return slotName, nil
}

func (r *ModelRouter) availableModelNames() []string {
	var out []string
	for name, f := range r.models {
		if f != nil {
			out = append(out, name)
		}
	}
	if r.fallback != nil {
		out = append(out, "primary")
	}
	return out
}

// For resolves a purpose to the completer it runs on, its slot, and whether
// the slot may run right now. The completer is returned even when the slot is
// not available, so a caller can report what it would have used.
func (r *ModelRouter) For(purpose string) (memory.PromptCompleter, config.AutonomySlot, bool) {
	completer, slot, err := r.resolve(purpose)
	return completer, slot, err == nil
}

func (r *ModelRouter) resolve(purpose string) (memory.PromptCompleter, config.AutonomySlot, error) {
	slotName := config.SlotForPurpose(purpose)
	slot, configured := r.cfg.Slot(purpose)
	_, pool := r.poolFor(purpose, slot)

	// Foreground primary calls are never cut by background tempo or budgets.
	if strings.EqualFold(strings.TrimSpace(purpose), "primary") {
		completer := r.resolveFromPoolOrModel(slotName, slot, pool)
		if completer == nil {
			return nil, slot, fmt.Errorf("%w: primary has no model configured", ErrSlotUnavailable)
		}
		return completer, slot, nil
	}

	completer := r.resolveFromPoolOrModel(slotName, slot, pool)
	if !r.cfg.IsEnabled() || (!configured && pool == nil) {
		return completer, slot, fmt.Errorf("%w: %s is not scheduled", ErrSlotUnavailable, purpose)
	}
	if !r.cfg.TempoAllows(purpose) {
		return completer, slot, fmt.Errorf("%w: %s blocked by tempo %s", ErrTempoOff, purpose, r.cfg.EffectiveTempo())
	}
	if pool == nil {
		if name := strings.TrimSpace(slot.Model); name != "" && name != "primary" {
			if _, known := r.models[name]; !known {
				return completer, slot, fmt.Errorf("%w: %s names model %q, which is not in the registry", ErrSlotUnavailable, purpose, name)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if paused, err := r.loop.IsGlobalPaused(ctx); err != nil || paused {
		return completer, slot, fmt.Errorf("%w: proactive actions are paused", ErrSlotUnavailable)
	}
	if configured && !slot.WithinActiveHours(r.now()) {
		return completer, slot, fmt.Errorf("%w: %s is outside its active hours", ErrSlotUnavailable, purpose)
	}
	if err := r.canSpend(ctx, slotName, slot, pool, 1); err != nil {
		if slotName == "background" && errors.Is(err, ErrPoolBudgetExhausted) {
			return nil, slot, err
		}
		return completer, slot, err
	}
	if completer == nil {
		return nil, slot, fmt.Errorf("%w: %s has no model configured", ErrSlotUnavailable, purpose)
	}
	return completer, slot, nil
}

func (r *ModelRouter) resolveFromPoolOrModel(slotName string, slot config.AutonomySlot, pool *config.ModelPool) memory.PromptCompleter {
	if pool != nil && len(pool.Members) > 0 {
		if picked, ok := pool.Pick(r.availableModelNames(), func() int64 { return r.now().UnixNano() }); ok {
			if picked == "primary" {
				if r.fallback != nil {
					return r.fallback()
				}
			}
			if factory, exists := r.models[picked]; exists && factory != nil {
				return factory()
			}
		}
		// background pool never falls back to expensive primary.
		if slotName == "background" {
			return nil
		}
	}
	return r.resolveModel(slot)
}

func (r *ModelRouter) resolveModel(slot config.AutonomySlot) memory.PromptCompleter {
	name := strings.TrimSpace(slot.Model)
	if name != "" && name != "primary" {
		if factory, ok := r.models[name]; ok && factory != nil {
			return factory()
		}
	}
	if r.fallback == nil {
		return nil
	}
	return r.fallback()
}

func (r *ModelRouter) canSpend(ctx context.Context, slotName string, slot config.AutonomySlot, pool *config.ModelPool, tokens int64) error {
	if slotName == "primary" && strings.TrimSpace(slot.Purpose) == "" {
		return nil
	}
	if pool != nil && pool.DailyLimitTokens > 0 {
		if err := r.slotBudgets.CanSpend(ctx, poolBucket(slotName), tokens); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrPoolBudgetExhausted, slotName, err)
		}
	}
	if slot.Bucket != "" {
		if err := r.budgets.CanSpend(ctx, slot.Bucket, tokens); err != nil {
			return fmt.Errorf("proactive: %s: %w", slot.Purpose, err)
		}
	}
	if slot.DailyLimitTokens > 0 {
		if err := r.slotBudgets.CanSpend(ctx, slotBucket(slot), tokens); err != nil {
			return fmt.Errorf("proactive: %s daily limit: %w", slot.Purpose, err)
		}
	}
	return nil
}

// Complete runs one model call for a purpose: it refuses when the slot may
// not run, scrubs credentials from the prompt, debits the shared bucket and
// the slot's own ceiling by the call's estimated size, and records the call
// in the egress ledger under the slot's model.
func (r *ModelRouter) Complete(ctx context.Context, purpose string, sys, user string) (string, config.AutonomySlot, error) {
	completer, slot, err := r.resolve(purpose)
	if err != nil {
		return "", slot, err
	}
	slotName, pool := r.poolFor(purpose, slot)
	if err := r.canSpend(ctx, slotName, slot, pool, estimateTokens(sys, user, "")); err != nil {
		return "", slot, err
	}
	sys, user = security.Redact(sys), security.Redact(user)
	raw, err := completer.Complete(ctx, sys, user)
	if err != nil {
		return "", slot, err
	}
	tokens := estimateTokens(sys, user, raw)
	if !(slotName == "primary" && strings.TrimSpace(slot.Purpose) == "") {
		if slot.Bucket != "" {
			if err := r.budgets.Consume(ctx, slot.Bucket, tokens); err != nil {
				return "", slot, fmt.Errorf("proactive: %s: %w", purpose, err)
			}
		}
		if slot.DailyLimitTokens > 0 {
			if err := r.slotBudgets.Consume(ctx, slotBucket(slot), tokens); err != nil {
				return "", slot, fmt.Errorf("proactive: %s daily limit: %w", purpose, err)
			}
		}
		if pool != nil && pool.DailyLimitTokens > 0 {
			if err := r.slotBudgets.Consume(ctx, poolBucket(slotName), tokens); err != nil {
				return "", slot, fmt.Errorf("%w: %s: %v", ErrPoolBudgetExhausted, slotName, err)
			}
		}
	}
	model := strings.TrimSpace(slot.Model)
	if model == "" {
		model = slotName
	}
	_ = r.ledger.Record(ctx, security.EgressEntry{
		Source:           "autonomous",
		Sensitivity:      security.ClassifySensitivity(sys + user),
		ModelSlot:        model,
		Provider:         model,
		Tokens:           tokens,
		RedactionApplied: security.Redact(sys+user) != sys+user,
		Purpose:          purpose,
	})
	return raw, slot, nil
}

// estimateTokens approximates one call's size from its text, the way the
// other background callers do: four characters per token plus a fixed
// overhead for the request envelope.
func estimateTokens(sys, user, reply string) int64 {
	return int64((len(sys)+len(user)+len(reply))/4 + 40)
}
