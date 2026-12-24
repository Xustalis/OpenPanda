// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// DiscoveryBlocker explains one reason a trigger kind or the whole planner is
// not producing work. Code is machine-readable and stable; Detail is a short
// human hint for logs/console.
type DiscoveryBlocker struct {
	Code    string `json:"code"`
	Kind    string `json:"kind,omitempty"`
	Purpose string `json:"purpose,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Fix     string `json:"fix,omitempty"`
}

// DiscoveryKindStatus is the per-trigger-kind verdict shared by RunOnce,
// Explain and doctor.
type DiscoveryKindStatus struct {
	Kind       TriggerKind        `json:"kind"`
	Purpose    string             `json:"purpose"`
	TempoOK    bool               `json:"tempo_ok"`
	Scheduled  bool               `json:"scheduled"`
	PolicyOK   bool               `json:"policy_ok"`
	RouterOK   bool               `json:"router_ok"`
	Candidates int                `json:"candidates"`
	Blockers   []DiscoveryBlocker `json:"blockers,omitempty"`
}

// DiscoveryExplanation answers "why is autonomous work not producing tasks?"
// using the same eligibility helper RunOnce applies.
type DiscoveryExplanation struct {
	Tempo          string                `json:"tempo"`
	EffectiveTempo string                `json:"effective_tempo"`
	Enabled        bool                  `json:"enabled"`
	Paused         bool                  `json:"paused"`
	Primary        bool                  `json:"primary"`
	Kinds          []DiscoveryKindStatus `json:"kinds"`
	Blockers       []DiscoveryBlocker    `json:"blockers,omitempty"`
	LastTickAt     int64                 `json:"last_tick_at"`
	LastProposalAt int64                 `json:"last_proposal_at"`
}

// hasScheduledPurpose reports whether cfg schedules purpose, either through an
// explicit slot row or a model pool bound to its semantic slot name.
func hasScheduledPurpose(cfg config.AutonomyConfig, purpose string) bool {
	if _, ok := cfg.Slot(purpose); ok {
		return true
	}
	if pool, ok := cfg.ModelPools[config.SlotForPurpose(purpose)]; ok && len(pool.Members) > 0 {
		return true
	}
	return false
}

func tempoGateAllows(gate *TempoGate, cfg config.AutonomyConfig, purpose string) bool {
	if gate != nil {
		return gate.Allow(purpose)
	}
	return cfg.TempoAllows(purpose)
}

func countDiscoveryCandidates(ctx context.Context, db *sql.DB, kind TriggerKind, now time.Time) int {
	if db == nil {
		return 0
	}
	var n int
	err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM ("+discoverySQL+") WHERE kind=?4",
		now.Unix(), now.Add(24*time.Hour).Unix(), now.Add(-DefaultSpeculativeTTL).Unix(), string(kind),
	).Scan(&n)
	if err != nil {
		return 0
	}
	return n
}

// planEligibility is the single source of truth for whether each trigger kind
// may be planned right now. RunOnce, Explain and doctor all call it.
func planEligibility(ctx context.Context, db *sql.DB, cfg config.AutonomyConfig, gate *TempoGate, now time.Time) []DiscoveryKindStatus {
	kinds := make([]TriggerKind, 0, len(triggerPurposes))
	for k := range triggerPurposes {
		kinds = append(kinds, k)
	}
	sort.Slice(kinds, func(i, j int) bool { return kinds[i] < kinds[j] })

	var loop *LoopStore
	paused := false
	if db != nil {
		loop = NewLoopStore(db)
		loop.now = func() time.Time { return now }
		if p, err := loop.IsGlobalPaused(ctx); err != nil || p {
			paused = true
		}
	}

	out := make([]DiscoveryKindStatus, 0, len(kinds))
	for _, kind := range kinds {
		purpose := triggerPurposes[kind]
		st := DiscoveryKindStatus{Kind: kind, Purpose: purpose}
		if !cfg.IsEnabled() || cfg.EffectiveTempo() == config.TempoOff {
			st.Blockers = append(st.Blockers, DiscoveryBlocker{
				Code: "tempo_off", Kind: string(kind), Purpose: purpose,
				Detail: "assistant.autonomy.tempo is off", Fix: "enable light, balanced, or abundant",
			})
		} else if !cfg.TempoAllows(purpose) || !tempoGateAllows(gate, cfg, purpose) {
			st.Blockers = append(st.Blockers, DiscoveryBlocker{
				Code: "tempo_blocks_purpose", Kind: string(kind), Purpose: purpose,
				Detail: "effective tempo " + string(cfg.EffectiveTempo()) + " does not allow " + purpose,
				Fix:    "raise tempo or enable the capability that synthesizes this slot",
			})
		} else {
			st.TempoOK = true
		}

		st.Scheduled = hasScheduledPurpose(cfg, purpose)
		if !st.Scheduled {
			st.Blockers = append(st.Blockers, DiscoveryBlocker{
				Code: "slot_missing", Kind: string(kind), Purpose: purpose,
				Detail: "no autonomy slot or model pool schedules " + purpose,
				Fix:    "add the slot or enable the matching autonomy capability",
			})
		}

		st.PolicyOK = true
		if loop != nil && !loop.KindAllowed(ctx, discoveryPolicyKind(kind)) {
			st.PolicyOK = false
			st.Blockers = append(st.Blockers, DiscoveryBlocker{
				Code: "policy_suppressed", Kind: string(kind), Purpose: purpose,
				Detail: "proactive_policy suppressed " + discoveryPolicyKind(kind),
				Fix:    "restore the kind in the autonomy settings or wait for feedback decay",
			})
		}

		st.RouterOK = st.TempoOK && st.Scheduled && !paused
		if paused {
			st.Blockers = append(st.Blockers, DiscoveryBlocker{
				Code: "paused", Kind: string(kind), Purpose: purpose,
				Detail: "proactive actions are globally paused", Fix: "resume proactive work",
			})
		}
		if slot, ok := cfg.Slot(purpose); ok && !slot.WithinActiveHours(now) {
			st.RouterOK = false
			st.Blockers = append(st.Blockers, DiscoveryBlocker{
				Code: "outside_active_hours", Kind: string(kind), Purpose: purpose,
				Detail: "outside active_hours " + slot.ActiveHours, Fix: "wait for the window or widen active_hours",
			})
		}

		st.Candidates = countDiscoveryCandidatesWithSensitivity(ctx, db, kind, now)
		if st.TempoOK && st.Scheduled && st.PolicyOK && st.Candidates == 0 {
			st.Blockers = append(st.Blockers, DiscoveryBlocker{
				Code: "no_candidates", Kind: string(kind), Purpose: purpose,
				Detail: "no eligible records for " + string(kind),
				Fix:    "create an intent/campaign, due todo, or connect a source that emits this trigger",
			})
		}
		out = append(out, st)
	}
	return out
}

func explanationLastTick(ctx context.Context, db *sql.DB) int64 {
	if db == nil {
		return 0
	}
	var holder string
	if err := db.QueryRowContext(ctx, `SELECT holder FROM partner_jobs WHERE job_key = 'discovery:tick'`).Scan(&holder); err != nil {
		return 0
	}
	v, _ := strconv.ParseInt(strings.TrimSpace(holder), 10, 64)
	return v
}

func explanationLastProposal(ctx context.Context, db *sql.DB) int64 {
	if db == nil {
		return 0
	}
	var ts int64
	_ = db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(created_at), 0) FROM proactive_cards WHERE kind IN ('speculative_draft','autonomous_task')`,
	).Scan(&ts)
	return ts
}

// ExplainAutonomy computes the explanation from config + database alone, so
// the console can call it without constructing a live router/executor.
func ExplainAutonomy(ctx context.Context, db *sql.DB, cfg config.AutonomyConfig, now time.Time) DiscoveryExplanation {
	cfg.Normalize()
	if now.IsZero() {
		now = time.Now()
	}
	gate := NewTempoGate(cfg)
	statuses := planEligibility(ctx, db, cfg, gate, now)
	expl := DiscoveryExplanation{
		Tempo:          string(cfg.Tempo),
		EffectiveTempo: string(cfg.EffectiveTempo()),
		Enabled:        cfg.IsEnabled(),
		Primary:        true,
		Kinds:          statuses,
		LastTickAt:     explanationLastTick(ctx, db),
		LastProposalAt: explanationLastProposal(ctx, db),
	}
	if db != nil {
		if p, err := NewLoopStore(db).IsGlobalPaused(ctx); err == nil && p {
			expl.Paused = true
		}
	}
	if !expl.Enabled {
		expl.Blockers = append(expl.Blockers, DiscoveryBlocker{
			Code: "tempo_off", Detail: "assistant.autonomy.tempo is off", Fix: "enable light, balanced, or abundant",
		})
	}
	if expl.Paused {
		expl.Blockers = append(expl.Blockers, DiscoveryBlocker{
			Code: "paused", Detail: "proactive actions are globally paused", Fix: "resume proactive work",
		})
	}
	seen := map[string]bool{}
	for _, st := range statuses {
		for _, b := range st.Blockers {
			if seen[b.Code] {
				continue
			}
			seen[b.Code] = true
			expl.Blockers = append(expl.Blockers, b)
		}
	}
	if expl.Enabled && !expl.Paused {
		anyEligible := false
		for _, st := range statuses {
			if st.TempoOK && st.Scheduled && st.PolicyOK && st.Candidates > 0 {
				anyEligible = true
				break
			}
		}
		if !anyEligible {
			// Top-level summary for the common "everything is configured but
			// there is nothing to work on" case.
			has := false
			for _, b := range expl.Blockers {
				if b.Code == "no_candidates" {
					has = true
					break
				}
			}
			if !has {
				expl.Blockers = append(expl.Blockers, DiscoveryBlocker{
					Code: "no_candidates", Detail: "no eligible trigger records in any source",
					Fix: "create an intent/campaign, due todo, or connect a source that emits triggers",
				})
			}
		}
	}
	return expl
}

// Explain returns the DiscoveryRunner's current view, including the
// single-brain lease check that only the runner knows about.
func (r DiscoveryRunner) Explain(ctx context.Context) (DiscoveryExplanation, error) {
	if r.DB == nil {
		return DiscoveryExplanation{Blockers: []DiscoveryBlocker{{Code: "no_database", Detail: "database unavailable"}}}, nil
	}
	var cfg config.AutonomyConfig
	var now time.Time
	if r.Router != nil {
		if router := r.Router(); router != nil {
			cfg = router.cfg
			now = router.now()
		}
	}
	if now.IsZero() {
		now = time.Now()
	}
	expl := ExplainAutonomy(ctx, r.DB, cfg, now)
	if r.Primary != nil {
		expl.Primary = r.Primary()
	}
	if !expl.Primary {
		expl.Blockers = append([]DiscoveryBlocker{{
			Code: "not_primary", Detail: "this node does not hold the single-brain lease", Fix: "run autonomous work on the primary brain node",
		}}, expl.Blockers...)
	}
	if r.Router == nil {
		expl.Blockers = append(expl.Blockers, DiscoveryBlocker{Code: "no_router", Detail: "model router is not wired"})
	}
	return expl, nil
}

// countDiscoveryCandidatesWithSensitivity counts eligible candidates the way
// RunOnce admits them: S0 (secrets) are never admitted; S1/S2 count.
func countDiscoveryCandidatesWithSensitivity(ctx context.Context, db *sql.DB, kind TriggerKind, now time.Time) int {
	if db == nil {
		return 0
	}
	rows, err := db.QueryContext(ctx,
		"SELECT body FROM ("+discoverySQL+") WHERE kind=?4",
		now.Unix(), now.Add(24*time.Hour).Unix(), now.Add(-DefaultSpeculativeTTL).Unix(), string(kind),
	)
	if err != nil {
		return 0
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var body string
		if rows.Scan(&body) != nil {
			continue
		}
		if security.ClassifySensitivity(body) == security.SensitivityS0 {
			continue
		}
		n++
	}
	return n
}
