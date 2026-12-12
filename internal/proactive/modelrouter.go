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
	for _, slot := range cfg.Slots {
		if slot.DailyLimitTokens > 0 {
			slots.SetDailyLimit(slotBucket(slot), slot.DailyLimitTokens)
		}
	}
	return &ModelRouter{
		cfg: cfg, models: models, fallback: fallback, now: now,
		budgets: shared, slotBudgets: slots, loop: NewLoopStore(db), ledger: security.NewEgressLedger(db),
	}
}

// slotBucket names the per-slot budget row that carries the slot's own daily
// ceiling, beside the shared bucket it draws from.
func slotBucket(slot config.AutonomySlot) string {
	return slot.Bucket + ":" + strings.TrimSpace(slot.Purpose)
}

// For resolves a purpose to the completer it runs on, its slot, and whether
// the slot may run right now. The completer is returned even when the slot is
// not available, so a caller can report what it would have used.
func (r *ModelRouter) For(purpose string) (memory.PromptCompleter, config.AutonomySlot, bool) {
	completer, slot, err := r.resolve(purpose)
	return completer, slot, err == nil
}

func (r *ModelRouter) resolve(purpose string) (memory.PromptCompleter, config.AutonomySlot, error) {
	slot, configured := r.cfg.Slot(purpose)
	completer := r.resolveModel(slot)
	if !r.cfg.Enabled || !configured {
		return completer, slot, fmt.Errorf("%w: %s is not scheduled", ErrSlotUnavailable, purpose)
	}
	if name := strings.TrimSpace(slot.Model); name != "" && name != "primary" {
		if _, known := r.models[name]; !known {
			return completer, slot, fmt.Errorf("%w: %s names model %q, which is not in the registry", ErrSlotUnavailable, purpose, name)
		}
	}
	if completer == nil {
		return nil, slot, fmt.Errorf("%w: %s has no model configured", ErrSlotUnavailable, purpose)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if paused, err := r.loop.IsGlobalPaused(ctx); err != nil || paused {
		return completer, slot, fmt.Errorf("%w: proactive actions are paused", ErrSlotUnavailable)
	}
	if !slot.WithinActiveHours(r.now()) {
		return completer, slot, fmt.Errorf("%w: %s is outside its active hours", ErrSlotUnavailable, purpose)
	}
	if err := r.canSpend(ctx, slot, 1); err != nil {
		return completer, slot, err
	}
	return completer, slot, nil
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

func (r *ModelRouter) canSpend(ctx context.Context, slot config.AutonomySlot, tokens int64) error {
	if err := r.budgets.CanSpend(ctx, slot.Bucket, tokens); err != nil {
		return fmt.Errorf("proactive: %s: %w", slot.Purpose, err)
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
	if err := r.canSpend(ctx, slot, estimateTokens(sys, user, "")); err != nil {
		return "", slot, err
	}
	sys, user = security.Redact(sys), security.Redact(user)
	raw, err := completer.Complete(ctx, sys, user)
	if err != nil {
		return "", slot, err
	}
	tokens := estimateTokens(sys, user, raw)
	if err := r.budgets.Consume(ctx, slot.Bucket, tokens); err != nil {
		return "", slot, fmt.Errorf("proactive: %s: %w", purpose, err)
	}
	if slot.DailyLimitTokens > 0 {
		if err := r.slotBudgets.Consume(ctx, slotBucket(slot), tokens); err != nil {
			return "", slot, fmt.Errorf("proactive: %s daily limit: %w", purpose, err)
		}
	}
	model := strings.TrimSpace(slot.Model)
	if model == "" {
		model = "primary"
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
