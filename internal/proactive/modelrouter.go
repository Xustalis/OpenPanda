// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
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

// MaxBackgroundDailyTokens is the hard ceiling for autonomous exploration in
// the independent background lane. A configured pool may choose a lower cap.
const MaxBackgroundDailyTokens int64 = 20_000

// ModelRouter is the single way autonomous work calls a model. A purpose is
// resolved to its slot, the slot to a model, and every call is gated by the
// global pause, the slot's hours and its budget, then debited and recorded in
// the egress ledger (memory-and-autonomy-redesign.md, "模型调度表").
type ModelRouter struct {
	gate     *TempoGate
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

// WithTempoGate rechecks the operator setting immediately before every attempt,
// including retries selected from a previously resolved pool.
func (r *ModelRouter) WithTempoGate(g *TempoGate) *ModelRouter { r.gate = g; return r }

// NewModelRouter builds a router over the schedule. models maps a registry
// name to a completer factory; fallback is the primary model. A nil now
// means time.Now.
func NewModelRouter(db *sql.DB, cfg config.AutonomyConfig, models map[string]func() memory.PromptCompleter, fallback func() memory.PromptCompleter, now func() time.Time) *ModelRouter {
	if now == nil {
		now = time.Now
	}
	cfg.Normalize()
	shared := NewBudgetManagerForAutonomy(db, cfg)
	slots := NewBudgetManager(db)
	shared.now = now
	slots.now = now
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
	// Exploration receives at most one fifth of the configured autonomous
	// organize/work budget, with an absolute 20k ceiling. Foreground has its own
	// uncapped priority lane and is never included in this calculation.
	dailyAutonomy := shared.limits[BucketOrganize] + shared.limits[BucketWork]
	backgroundLimit := dailyAutonomy / 5
	if backgroundLimit > MaxBackgroundDailyTokens {
		backgroundLimit = MaxBackgroundDailyTokens
	}
	if p, ok := cfg.ModelPools["background"]; ok && p.DailyLimitTokens > 0 && p.DailyLimitTokens < backgroundLimit {
		backgroundLimit = p.DailyLimitTokens
	}
	for _, slot := range cfg.Slots {
		if config.SlotForPurpose(slot.Purpose) == "background" && slot.Pool != nil &&
			slot.Pool.DailyLimitTokens > 0 && slot.Pool.DailyLimitTokens < backgroundLimit {
			backgroundLimit = slot.Pool.DailyLimitTokens
		}
	}
	slots.SetDailyLimit(poolBucket("background"), backgroundLimit)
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
// one it names itself or resolves through a non-primary ModelPool.
func (r *ModelRouter) UsesFallback(slot config.AutonomySlot) bool {
	if _, pool := r.poolFor(slot.Purpose, slot); pool != nil && len(pool.Members) > 0 {
		for _, m := range pool.Members {
			if name := strings.TrimSpace(m.Model); name != "" && name != "primary" {
				if _, ok := r.models[name]; ok {
					return false
				}
			}
		}
	}
	name := strings.TrimSpace(slot.Model)
	return name == "" || name == "primary"
}

// defaultSlotBucket mirrors the fallback Complete applies when a slot has no
// explicit bucket: organizing purposes draw from organize, the rest from work.
func defaultSlotBucket(purpose string) string {
	switch strings.ToLower(strings.TrimSpace(purpose)) {
	case "dream", "collision", "sense_summarize", "journal", "curiosity", "weekly_review", "research", "ephemeral_recheck":
		return BucketOrganize
	default:
		return BucketWork
	}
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

// SlotFor returns the configured slot for purpose, or a zero slot carrying
// only the purpose when the schedule relies on a model pool alone. Callers use
// it to read level/actions/bucket without requiring an explicit slot row.
func (r *ModelRouter) SlotFor(purpose string) config.AutonomySlot {
	if r != nil {
		if slot, ok := r.cfg.Slot(purpose); ok {
			return slot
		}
	}
	return config.AutonomySlot{Purpose: purpose}
}

// HasPurpose reports whether purpose is scheduled, either by an explicit slot
// or by a model pool bound to its semantic slot name.
func (r *ModelRouter) HasPurpose(purpose string) bool {
	if r == nil {
		return false
	}
	if _, ok := r.cfg.Slot(purpose); ok {
		return true
	}
	_, pool := r.poolFor(purpose, config.AutonomySlot{Purpose: purpose})
	return pool != nil && len(pool.Members) > 0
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
	if r.gate != nil && !r.gate.Allow(purpose) {
		return completer, slot, fmt.Errorf("%w: %s blocked by live tempo gate", ErrTempoOff, purpose)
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
	if pool != nil {
		if len(pool.Members) > 0 {
			available := r.availableModelNames()
			if slotName == "background" {
				available = slices.DeleteFunc(slices.Clone(available), func(name string) bool { return strings.EqualFold(strings.TrimSpace(name), "primary") })
			}
			var reqCaps []string
			if slotName == "multimodal" {
				reqCaps = []string{"vision"}
			}
			var quotaWeights map[string]int
			if strings.EqualFold(strings.TrimSpace(pool.Strategy), "quota_aware") {
				quotaWeights = r.quotaWeightsForPool(pool)
			}
			for len(available) > 0 {
				picked, ok := pool.PickWithQuota(available, reqCaps, quotaWeights, func() int64 { return r.now().UnixNano() })
				if !ok && len(reqCaps) > 0 {
					// If no member explicitly declared capability tags, fall back to any available pool member.
					picked, ok = pool.PickWithQuota(available, nil, quotaWeights, func() int64 { return r.now().UnixNano() })
				}
				if !ok {
					break
				}
				factory := r.models[picked]
				if picked == "primary" {
					factory = r.fallback
				}
				if factory != nil {
					if client := factory(); client != nil {
						return &poolClient{PromptCompleter: client, name: picked}
					}
				}
				available = slices.DeleteFunc(available, func(name string) bool { return name == picked })
			}
		}
		// background pool never falls back to expensive primary.
		if slotName == "background" {
			return nil
		}
	}
	return r.resolveModel(slotName, slot)
}

// quotaWeightsForPool computes relative weights inversely proportional to today's
// recorded spend per pool member, so quota_aware genuinely shifts traffic away
// from heavily spent members.
func (r *ModelRouter) quotaWeightsForPool(pool *config.ModelPool) map[string]int {
	if r == nil || r.ledger == nil || pool == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	spent := make(map[string]int64, len(pool.Members))
	var maxSpent int64
	if rows, err := r.ledger.SummaryLastDays(ctx, 1); err == nil {
		for _, row := range rows {
			key := strings.ToLower(strings.TrimSpace(row.Provider))
			spent[key] = row.TotalTokens
			if row.TotalTokens > maxSpent {
				maxSpent = row.TotalTokens
			}
		}
	}
	weights := make(map[string]int, len(pool.Members))
	ceiling := maxSpent + 10_000
	for _, m := range pool.Members {
		name := strings.TrimSpace(m.Model)
		if name == "" {
			continue
		}
		used := spent[strings.ToLower(name)]
		rem := ceiling - used
		if rem < 1000 {
			rem = 1000
		}
		w := int(rem / 1000)
		if m.Weight > 0 {
			w = (w * m.Weight) / 50
			if w < 1 {
				w = 1
			}
		}
		weights[name] = w
	}
	return weights
}

// CheckMultimodalBudget verifies the multimodal pool's daily cap before an
// out-of-band vision/STT call runs, returning ErrPoolBudgetExhausted when capped.
func (r *ModelRouter) CheckMultimodalBudget(ctx context.Context, estTokens int64) error {
	if r == nil {
		return nil
	}
	if estTokens <= 0 {
		estTokens = 1000
	}
	if pool, ok := r.cfg.ModelPools["multimodal"]; ok && pool.DailyLimitTokens > 0 {
		if err := r.slotBudgets.CanSpend(ctx, poolBucket("multimodal"), estTokens); err != nil {
			return fmt.Errorf("%w: multimodal: %v", ErrPoolBudgetExhausted, err)
		}
	}
	return nil
}

// RecordMultimodalUsage debits the multimodal pool budget and records an
// egress_ledger row after a vision/multimodal call completes.
func (r *ModelRouter) RecordMultimodalUsage(ctx context.Context, model, purpose string, tokens int64, sensitivity security.Sensitivity, redacted bool) {
	if r == nil {
		return
	}
	if tokens <= 0 {
		tokens = 1200
	}
	if pool, ok := r.cfg.ModelPools["multimodal"]; ok && pool.DailyLimitTokens > 0 {
		_ = r.slotBudgets.Consume(ctx, poolBucket("multimodal"), tokens)
	}
	if r.ledger != nil {
		source := strings.TrimSpace(security.EgressSourceFrom(ctx).Kind)
		if source == "" {
			source = "multimodal"
		}
		_ = r.ledger.Record(ctx, security.EgressEntry{
			Source:           source,
			Sensitivity:      sensitivity,
			ModelSlot:        "multimodal",
			Provider:         model,
			Tokens:           tokens,
			RedactionApplied: redacted,
			Purpose:          purpose,
		})
	}
}

func egressSourceKind(ctx context.Context) string {
	if kind := strings.TrimSpace(security.EgressSourceFrom(ctx).Kind); kind != "" {
		return kind
	}
	return "autonomous"
}

func (r *ModelRouter) resolveModel(slotName string, slot config.AutonomySlot) memory.PromptCompleter {
	name := strings.TrimSpace(slot.Model)
	// Background purposes use the independent exploration pool. An empty model
	// used to silently select the primary completer, which made this cheap
	// autonomous lane capable of consuming foreground capacity and credentials.
	// Require an explicit non-primary model for every background purpose.
	if slotName == "background" && (name == "" || strings.EqualFold(name, "primary") || r.models[name] == nil) {
		return nil
	}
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
	if slotName == "background" {
		// BudgetManager uses zero for unlimited. A rounded-down daily
		// share of zero must instead disable this lane entirely.
		if r.slotBudgets.limits[poolBucket("background")] <= 0 {
			return ErrPoolBudgetExhausted
		}
		if err := r.slotBudgets.CanSpend(ctx, poolBucket("background"), tokens); err != nil {
			return fmt.Errorf("%w: background: %v", ErrPoolBudgetExhausted, err)
		}
	} else if pool != nil && pool.DailyLimitTokens > 0 {
		if err := r.slotBudgets.CanSpend(ctx, poolBucket(slotName), tokens); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrPoolBudgetExhausted, slotName, err)
		}
	}
	bucket := strings.TrimSpace(slot.Bucket)
	if bucket == "" && strings.TrimSpace(slot.Purpose) != "" {
		bucket = defaultSlotBucket(slot.Purpose)
	}
	if bucket != "" {
		if err := r.budgets.CanSpend(ctx, bucket, tokens); err != nil {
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
	// Background model calls carry a source identity so the unified egress
	// gate can enforce provider/global pauses and source privacy tiers even
	// when the completer is a plain entry.Client. The router owns overrides
	// only when the caller has not attached a more specific source (e.g. a
	// calendar/IMAP signal or a discovery trigger).
	callCtx := security.WithEgressSourceIfAbsent(ctx, security.EgressSource{Kind: "proactive", ID: purpose})
	slotName, pool := r.poolFor(purpose, slot)
	var charges []charge
	if !strings.EqualFold(strings.TrimSpace(purpose), "primary") {
		if slot.Bucket == "" {
			slot.Bucket = defaultSlotBucket(purpose)
		}
		charges = append(charges, charge{r.budgets, slot.Bucket})
		if slot.DailyLimitTokens > 0 {
			charges = append(charges, charge{r.slotBudgets, slotBucket(slot)})
		}
		if slotName == "background" {
			charges = append(charges, charge{r.slotBudgets, poolBucket("background")})
		} else if pool != nil && pool.DailyLimitTokens > 0 {
			charges = append(charges, charge{r.slotBudgets, poolBucket(slotName)})
		}
	}
	// Full S0 secret scrubbing + reversible S1 PII placeholder redaction before
	// sending autonomous prompts to any cloud model, restoring placeholders on
	// return so autonomous work never leaks PII or loses fidelity.
	sess := security.NewRedactionSession()
	cleanSys := sess.SanitizeOutbound(sys)
	cleanUser := sess.SanitizeOutbound(user)
	sensitivity := sess.HighestSensitivity()
	redacted := sess.Redacted()
	mapping := sess.Mapping()
	prompt := estimateTokens(cleanSys, cleanUser, "")
	if r.gate != nil && !r.gate.Allow(purpose) {
		return "", slot, ErrTempoOff
	}
	// Reserve prompt budget once before the retry loop so 429/5xx retries across
	// pool members never double-charge the same prompt tokens.
	if err := debitBudgets(callCtx, charges, prompt, false); err != nil {
		return "", slot, err
	}
	tried := map[string]bool{}
	for {
		model := strings.TrimSpace(slot.Model)
		if model == "" {
			model = slotName
		}
		pc, inPool := completer.(*poolClient)
		triedKey := model
		if inPool {
			model = pc.name
			triedKey = pc.name
		} else if strings.TrimSpace(slot.Model) == "" || strings.TrimSpace(slot.Model) == "primary" {
			triedKey = "primary"
		}
		if r.gate != nil && !r.gate.Allow(purpose) {
			settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			_ = debitBudgets(settle, charges, -prompt, true)
			cancel()
			return "", slot, ErrTempoOff
		}
		raw, callErr := completer.Complete(callCtx, cleanSys, cleanUser)
		if callErr == nil {
			tokens := estimateTokens(cleanSys, cleanUser, raw)
			settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			err = debitBudgets(settle, charges, tokens-prompt, true)
			_ = r.ledger.Record(settle, security.EgressEntry{Source: egressSourceKind(callCtx), Sensitivity: sensitivity, ModelSlot: model, Provider: model, Tokens: tokens, RedactionApplied: redacted, Purpose: purpose})
			cancel()
			if err != nil {
				return "", slot, err
			}
			if len(mapping) > 0 && raw != "" {
				raw = security.RestorePlaceholders(raw, mapping)
			}
			return raw, slot, nil
		}
		var status interface{ HTTPStatusCode() int }
		canRetryInPool := inPool && ctx.Err() == nil && errors.As(callErr, &status) && (status.HTTPStatusCode() == 429 || status.HTTPStatusCode() >= 500)
		if !canRetryInPool {
			settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			_ = r.ledger.Record(settle, security.EgressEntry{Source: egressSourceKind(callCtx), Sensitivity: sensitivity, ModelSlot: model, Provider: model, Tokens: prompt, RedactionApplied: redacted, Purpose: purpose})
			cancel()
			return "", slot, callErr
		}
		tried[triedKey] = true
		remaining := *pool
		remaining.Members = slices.DeleteFunc(slices.Clone(pool.Members), func(m config.PoolMember) bool { return tried[strings.TrimSpace(m.Model)] })
		// Retry inside the configured pool first. Only fall back to slot.Model
		// or primary if it was not already tried during this call.
		fallbackSlot := slot
		if tried[strings.TrimSpace(fallbackSlot.Model)] {
			fallbackSlot.Model = ""
		}
		if tried["primary"] && (strings.TrimSpace(fallbackSlot.Model) == "" || strings.TrimSpace(fallbackSlot.Model) == "primary") && len(remaining.Members) == 0 {
			completer = nil
		} else {
			completer = r.resolveFromPoolOrModel(slotName, fallbackSlot, &remaining)
			if completer != nil {
				if _, isPool := completer.(*poolClient); !isPool && tried["primary"] && (strings.TrimSpace(fallbackSlot.Model) == "" || strings.TrimSpace(fallbackSlot.Model) == "primary") {
					completer = nil
				}
			}
		}
		if completer == nil {
			settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			_ = r.ledger.Record(settle, security.EgressEntry{Source: egressSourceKind(callCtx), Sensitivity: sensitivity, ModelSlot: model, Provider: model, Tokens: prompt, RedactionApplied: redacted, Purpose: purpose})
			cancel()
			return "", slot, callErr
		}
	}
}

type poolClient struct {
	memory.PromptCompleter
	name string
}

// estimateTokens approximates one call's size from its text, the way the
// other background callers do: four characters per token plus a fixed
// overhead for the request envelope.
func estimateTokens(sys, user, reply string) int64 {
	return int64((len(sys)+len(user)+len(reply))/4 + 40)
}

// PurposeClient keeps legacy PromptCompleter consumers behind the router.
func (r *ModelRouter) PurposeClient(purpose string) memory.PromptCompleter {
	return routerPurposeCompleter{router: r, purpose: purpose}
}

func chargeUnrouted(ctx context.Context, client memory.PromptCompleter, bm *BudgetManager, bucket string, tokens int64) {
	if _, alreadyCharged := client.(routerPurposeCompleter); !alreadyCharged {
		_ = bm.Consume(ctx, bucket, tokens)
	}
}
