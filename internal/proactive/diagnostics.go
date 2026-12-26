// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/innerlife"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// SilenceReason is one condition that currently keeps Panda from reaching out.
// Code is stable and localized by the console; Blocking means the sweep would
// not speak even with trigger material present. Params carry the values the
// copy interpolates (limits, stage, hours).
type SilenceReason struct {
	Code     string         `json:"code"`
	Blocking bool           `json:"blocking"`
	Params   map[string]any `json:"params,omitempty"`
}

// ProactiveMaterial counts what the sweep could base an outreach on right now.
type ProactiveMaterial struct {
	CalendarUpcoming int  `json:"calendar_upcoming"`
	CommitmentsDue   int  `json:"commitments_due"`
	EphemeralDue     int  `json:"ephemeral_due"`
	PeerNotes        int  `json:"peer_notes"`
	PendingCards     int  `json:"pending_cards"`
	CuriosityReady   bool `json:"curiosity_ready"`
	CandidateReady   bool `json:"candidate_ready"`
}

// ProactiveDiagnostics answers "why hasn't Panda talked to me?" with the same
// gates RunOnce applies, without side effects.
type ProactiveDiagnostics struct {
	Exploration       *ExplorationSnapshot `json:"exploration,omitempty"`
	Paused            bool                 `json:"paused"`
	Tempo             string               `json:"tempo"`
	CanSpeak          bool                 `json:"can_speak"`
	Reasons           []SilenceReason      `json:"reasons"`
	Material          ProactiveMaterial    `json:"material"`
	RelationshipStage string               `json:"relationship_stage"`
	RelationshipTurns int                  `json:"relationship_turns"`
	Rhythm            RhythmState          `json:"rhythm"`
	QuietStartHour    int                  `json:"quiet_start_hour"`
	QuietEndHour      int                  `json:"quiet_end_hour"`
	LastProactiveAt   int64                `json:"last_proactive_at,omitempty"`
	HasCuriosityTopic bool                 `json:"has_curiosity_topic"`
	CuriosityAllowed  bool                 `json:"curiosity_allowed"`
}

// dailyContactBudget resolves the daily outreach cap from the runner config,
// the live autonomy policy, or the built-in default, in that order.
func (r *InnerMindRunner) dailyContactBudget() int {
	budget := r.cfg.DailyContactBudget
	if budget <= 0 {
		if r.cfg.ResolveAutonomy != nil {
			if b := r.cfg.ResolveAutonomy().DailyContactBudget(); b > 0 {
				budget = b
			}
		}
		if budget <= 0 {
			budget = defaultDailyContactBudget
		}
	}
	return budget
}

// Diagnose explains the current outreach state without writing anything. It
// mirrors RunOnce's decisions: the tempo gate, the pause switch, the
// InitiativeGate conditions, and whether pickCandidate would return anything.
func (r *InnerMindRunner) pausedSourcesFor(ctx context.Context) []string {
	if r == nil || r.db == nil {
		return nil
	}
	policy := security.NewEgressPolicy(r.db, nil)
	var out []string
	for _, source := range []string{"calendar_ics", "commitment", "proactive_card", "curiosity", "imap_readonly", "journal"} {
		if policy.PausedForSource(ctx, source) {
			out = append(out, source)
		}
	}
	return out
}

func (r *InnerMindRunner) Diagnose(ctx context.Context) ProactiveDiagnostics {
	out := ProactiveDiagnostics{
		Tempo:          string(config.TempoOff),
		Reasons:        []SilenceReason{},
		QuietStartHour: defaultQuietStartHour,
		QuietEndHour:   defaultQuietEndHour,
	}
	if r == nil || r.db == nil || r.cfg.Sessions == nil {
		return out
	}
	if r.cfg.ResolveAutonomy != nil {
		auto := r.cfg.ResolveAutonomy()
		auto.Normalize()
		out.Tempo = string(auto.EffectiveTempo())
	} else if r.gate != nil {
		out.Tempo = string(r.gate.cfg.EffectiveTempo())
	}
	now := r.now()
	out.QuietStartHour = r.cfg.QuietStartHour
	out.QuietEndHour = r.cfg.QuietEndHour

	add := func(code string, params map[string]any) {
		out.Reasons = append(out.Reasons, SilenceReason{Code: code, Blocking: true, Params: params})
	}

	loop := NewLoopStore(r.db)
	loop.now = r.now
	if paused, err := loop.IsGlobalPaused(ctx); err == nil && paused {
		out.Paused = true
		add("paused", nil)
	}

	gate := r.activeTempoGate()
	if !gate.Allow("ephemeral_recheck") {
		add("tempo_off", nil)
	}

	partnerTitle := r.resolvePartnerTitle(ctx)
	sess, err := r.cfg.Sessions.EnsurePrimaryPartner(partnerTitle)
	if err != nil {
		return out
	}
	for i := len(sess.Turns) - 1; i >= 0; i-- {
		if t := sess.Turns[i]; t.Role == "assistant" && isProactiveOutreachKey(t.IdempotencyKey) {
			out.LastProactiveAt = t.TS
			break
		}
	}

	rhythm := r.computeRhythm(sess, now)
	out.Rhythm = rhythm
	if rhythm.BudgetRemaining <= 0 {
		add("budget_exhausted", map[string]any{"limit": r.dailyContactBudget()})
	}
	if rhythm.LateNightLastNight {
		add("late_night_defer", nil)
	}
	if rhythm.UnansweredStreak >= 2 {
		add("unanswered_streak", map[string]any{"count": rhythm.UnansweredStreak})
	}
	if rhythm.QuietHours {
		add("quiet_hours", map[string]any{"start": r.cfg.QuietStartHour, "end": r.cfg.QuietEndHour})
	}
	if pausedSources := r.pausedSourcesFor(ctx); len(pausedSources) > 0 {
		add("source_paused", map[string]any{"sources": strings.Join(pausedSources, ", ")})
		out.Material.CalendarUpcoming = 0
	}
	bm := r.budgetManager()
	for _, b := range []string{BucketOrganize, BucketWork} {
		st, berr := bm.Status(ctx, b)
		if berr != nil {
			continue
		}
		if st.PausedUntil > now.Unix() {
			add("bucket_paused", map[string]any{"bucket": b, "reason": st.PauseReason, "until": st.PausedUntil})
		} else if st.DailyLimitTokens > 0 && st.UsedTodayTokens >= st.DailyLimitTokens {
			add("budget_exhausted", map[string]any{"bucket": b, "limit": st.DailyLimitTokens, "used": st.UsedTodayTokens})
		}
	}

	rel := innerlife.StageStranger
	turns := 0
	if snap, snapErr := innerlife.NewEvolver(r.db, nil).Snapshot(ctx); snapErr == nil && snap.Stage != "" {
		rel = snap.Stage
		turns = snap.TurnCount
	}
	out.RelationshipStage = string(rel)
	out.RelationshipTurns = turns

	ext := r.collectExternalSignals(ctx, now)
	sit, err := BuildSituation(ctx, r.db, now, ext, rhythm)
	if err != nil {
		return out
	}
	notes := r.listRecentPeerNotes(ctx, now)
	seen := collectTurnKeys(sess)

	if r.sourceAllowed(ctx, "calendar_ics") {
		for _, ev := range sit.Upcoming {
			if ev.Status != "active" || !ev.StartAt.After(now) || ev.StartAt.Sub(now) > calendarUpcomingLeadWindow {
				continue
			}
			if ev.Kind == CalendarKindAgentBlock || (ev.NodeKind != NodeKindEvent && ev.NodeKind != NodeKindReminder) {
				continue
			}
			out.Material.CalendarUpcoming++
		}
	}
	for _, e := range sit.Ephemeral {
		if strings.TrimSpace(e.Content) == "" {
			continue
		}
		due := false
		if e.RecheckAt > 0 {
			due = now.Unix() >= e.RecheckAt
		} else if e.ObservedAt > 0 {
			due = now.Sub(time.Unix(e.ObservedAt, 0)) >= ephemeralFallbackAge
		}
		if due {
			out.Material.EphemeralDue++
		}
	}
	for _, note := range notes {
		if strings.TrimSpace(note.Summary) == "" || seen["proactive:peer:"+note.NoteID] {
			continue
		}
		out.Material.PeerNotes++
	}
	if r.sourceAllowed(ctx, "commitment") {
		out.Material.CommitmentsDue = len(r.listDueCommitments(ctx, now))
	}
	if r.sourceAllowed(ctx, "proactive_card") {
		out.Material.PendingCards = len(r.listAnnounceableCards(ctx, seen, now))
	}

	out.Exploration = r.explorationSnapshot(ctx, gate, out.Paused)
	if out.Exploration != nil {
		out.HasCuriosityTopic = len(out.Exploration.Topics) > 0
	}
	out.CuriosityAllowed = gate.Allow("curiosity") &&
		innerlife.StageAllows(rel, innerlife.InitiativeCuriosityShare) &&
		loop.KindAllowed(ctx, "curiosity") &&
		r.sourceAllowed(ctx, "curiosity")
	if out.CuriosityAllowed && out.Exploration != nil {
		for _, th := range out.Exploration.Topics {
			if th.Observation != "" {
				out.Material.CuriosityReady = true
				break
			}
		}
	}

	cand := r.pickCandidate(ctx, gate, rel, sit, notes, seen, sess, now)
	if cand != nil && cand.sourceKind != "" && !r.sourceAllowed(ctx, cand.sourceKind) {
		cand = nil
	}
	out.Material.CandidateReady = cand != nil

	if cand == nil {
		switch {
		case out.Material.CalendarUpcoming+out.Material.CommitmentsDue+out.Material.EphemeralDue+out.Material.PeerNotes+out.Material.PendingCards > 0:
			add("already_delivered", nil)
		case out.HasCuriosityTopic && !gate.Allow("curiosity") && out.Tempo != string(config.TempoOff):
			add("tempo_too_low", map[string]any{"tempo": out.Tempo, "purpose": "curiosity"})
		case out.HasCuriosityTopic && !innerlife.StageAllows(rel, innerlife.InitiativeCuriosityShare):
			add("relationship_stage", map[string]any{"stage": string(rel), "turns": turns, "kind": innerlife.InitiativeCuriosityShare})
		default:
			add("no_trigger_material", nil)
		}
	}

	out.CanSpeak = cand != nil
	for _, reason := range out.Reasons {
		if reason.Blocking {
			out.CanSpeak = false
			break
		}
	}
	return out
}

// ExplorationSnapshot separates permission to explore from permission to
// contact the user. A configured schedule is not proof a worker is running.
type ExplorationSnapshot struct {
	Allowed      bool               `json:"allowed"`
	SourcePaused bool               `json:"source_paused"`
	Topics       []ExplorationTopic `json:"topics"`
	Background   *ExplorationBudget `json:"background,omitempty"`
}

type ExplorationBudget struct {
	Used  int64 `json:"used"`
	Limit int64 `json:"limit"`
}

type ExplorationTopic struct {
	Topic       string `json:"topic"`
	Interest    bool   `json:"interest"`
	Visited     int64  `json:"visited,omitempty"`
	Observation string `json:"observation,omitempty"`
	Hypothesis  string `json:"hypothesis,omitempty"`
}

func (r *InnerMindRunner) explorationSnapshot(ctx context.Context, gate *TempoGate, paused bool) *ExplorationSnapshot {
	out := &ExplorationSnapshot{Topics: []ExplorationTopic{}, SourcePaused: !r.sourceAllowed(ctx, "curiosity")}
	out.Allowed = !paused && !out.SourcePaused && gate.Allow("curiosity") && NewLoopStore(r.db).KindAllowed(ctx, "curiosity")
	router := NewModelRouter(r.db, r.currentAutonomy(), nil, nil, r.now)
	if st, err := router.slotBudgets.Status(ctx, poolBucket("background")); err == nil {
		out.Background = &ExplorationBudget{Used: st.UsedTodayTokens, Limit: st.DailyLimitTokens}
	}
	if out.SourcePaused {
		return out
	}
	threads, err := NewCuriosityStore(r.db).ListActive(ctx)
	if err != nil {
		return nil
	}
	for _, th := range threads {
		if len(out.Topics) >= CuriosityMaxThreads {
			break
		}
		if security.ClassifySensitivity(th.Topic) != security.SensitivityS2 {
			continue
		}
		t := ExplorationTopic{Topic: th.Topic, Interest: th.SourceEntryID != ""}
		if !th.LastVisitedAt.IsZero() {
			t.Visited = th.LastVisitedAt.Unix()
		}
		obs, hypothesis := latestEvidence(th.Notes)
		if obs != "" && security.ClassifySensitivity(obs) == security.SensitivityS2 {
			t.Observation = truncateUTF8(obs, 640)
			if security.ClassifySensitivity(hypothesis) == security.SensitivityS2 {
				t.Hypothesis = truncateUTF8(hypothesis, 280)
			}
		}
		out.Topics = append(out.Topics, t)
	}
	return out
}
