// SPDX-License-Identifier: AGPL-3.0-or-later

package innerlife

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// ErrTaintedInnerEvolution blocks untrusted external inputs from mutating core
// personality, taste standards, or relationship terms.
var ErrTaintedInnerEvolution = errors.New("innerlife: tainted session cannot mutate core soul/taste/relationship")

// ErrBackgroundTempoOff is returned when background inner-life evolution is
// invoked while autonomy tempo is off.
var ErrBackgroundTempoOff = errors.New("innerlife: background evolution blocked because tempo is off")

// RelationshipStage models the organic "stranger -> warming -> familiar -> deep_partner"
// arc grown from shared turns, milestones, and mutual calibration.
type RelationshipStage string

const (
	StageStranger    RelationshipStage = "stranger"
	StageWarming     RelationshipStage = "warming"
	StageFamiliar    RelationshipStage = "familiar"
	StageDeepPartner RelationshipStage = "deep_partner"
)

// InitiativeKind constants classify proactive outreach behaviors gated by
// relationship stage.
const (
	InitiativeReminderHighConfidence = "reminder_high_confidence"
	InitiativeScheduleBreakdown      = "schedule_breakdown"
	InitiativeCuriosityShare         = "curiosity_share"
	InitiativeGentlePushback         = "gentle_pushback"
	InitiativeShorthand              = "shorthand"
)

// StageAllows is the pure deterministic matrix governing which proactive
// initiative kinds are appropriate at a given RelationshipStage.
func StageAllows(stage RelationshipStage, kind string) bool {
	k := strings.ToLower(strings.TrimSpace(kind))
	switch stage {
	case "", StageStranger:
		return k == InitiativeReminderHighConfidence
	case StageWarming:
		return k == InitiativeReminderHighConfidence || k == InitiativeScheduleBreakdown
	case StageFamiliar:
		return k == InitiativeReminderHighConfidence ||
			k == InitiativeScheduleBreakdown ||
			k == InitiativeCuriosityShare ||
			k == InitiativeGentlePushback
	case StageDeepPartner:
		return k == InitiativeReminderHighConfidence ||
			k == InitiativeScheduleBreakdown ||
			k == InitiativeCuriosityShare ||
			k == InitiativeGentlePushback ||
			k == InitiativeShorthand
	default:
		return k == InitiativeReminderHighConfidence
	}
}

// Belief represents one evidence-backed worldview perspective formed over time.
type Belief struct {
	Topic      string  `json:"topic"`
	Stance     string  `json:"stance"`
	Evidence   string  `json:"evidence"`
	Conviction float64 `json:"conviction"` // 0..1
	External   bool    `json:"external"`   // true when observed from macro feeds (read-only observation)
}

// TasteStandard represents one high-bar aesthetic or engineering standard.
type TasteStandard struct {
	Domain      string `json:"domain"` // code | design | writing | architecture | product
	Principle   string `json:"principle"`
	AntiPattern string `json:"anti_pattern,omitempty"`
	Evidence    string `json:"evidence,omitempty"`
}

// Milestone represents one shared lived experience or inside shorthand.
type Milestone struct {
	Key     string `json:"key"`
	Summary string `json:"summary"`
}

// MindSnapshot is the living cognitive identity projection injected into the
// entry model so the assistant thinks as an independent mind rather than a template.
type MindSnapshot struct {
	Stage      RelationshipStage `json:"stage"`
	TurnCount  int               `json:"turn_count"`
	Worldview  []string          `json:"worldview"`
	Taste      []string          `json:"taste"`
	Milestones []string          `json:"milestones"`
}

// Evolver stages what the assistant learns about itself and reads back what
// the consolidation pass has promoted. Since the curated tier has a single
// writer, Record* never touches WORLDVIEW.md, TASTE.md or RELATIONSHIP.md: it
// appends an episodic candidate that the consolidator gates.
type Evolver struct {
	db         *sql.DB
	store      *memory.LongTermStore
	tempoAllow func(purpose string) bool
	now        func() time.Time
}

// WithTempoAllow attaches a background tempo check so background evolution
// never invokes models when tempo is off.
func (e *Evolver) WithTempoAllow(fn func(purpose string) bool) *Evolver {
	e.tempoAllow = fn
	return e
}

// RunBackgroundEvolution executes a background evolution callback only when
// the configured tempo gate allows it.
func (e *Evolver) RunBackgroundEvolution(purpose string, fn func() error) error {
	if e != nil && e.tempoAllow != nil && !e.tempoAllow(purpose) {
		return ErrBackgroundTempoOff
	}
	if fn == nil {
		return nil
	}
	return fn()
}

// NewEvolver builds an evolver over the long-term store. The vault argument is
// kept for call-site compatibility; curated files are written by the
// consolidator, not here.
func NewEvolver(db *sql.DB, _ *memory.Vault) *Evolver {
	return &Evolver{
		db:    db,
		store: memory.NewLongTermStore(db),
		now:   time.Now,
	}
}

func (e *Evolver) stage(ctx context.Context, text string, origin memory.OriginClass) error {
	_, err := e.store.AppendWorkObservation(ctx, memory.WorkObservation{
		Text:     text,
		Kind:     "distill.candidate",
		Origin:   origin,
		Session:  memory.SessionInteractive,
		Explicit: origin == memory.OriginAgent || origin == memory.OriginOwner,
	})
	return err
}

// RecordBelief stages an evidence-backed worldview perspective. An external
// observation (from macro feeds) is recorded as untrusted, so it can be read
// as an observation but never promoted into the curated worldview.
func (e *Evolver) RecordBelief(ctx context.Context, b Belief, tainted bool) error {
	if e == nil || e.store == nil {
		return nil
	}
	topic := sanitizeKey(b.Topic)
	stance := strings.TrimSpace(b.Stance)
	if topic == "" || stance == "" {
		return nil
	}
	if security.ClassifySensitivity(b.Topic) == security.SensitivityS0 ||
		security.ClassifySensitivity(stance) == security.SensitivityS0 ||
		security.ClassifySensitivity(b.Evidence) == security.SensitivityS0 {
		return security.ErrS0Blocked
	}
	if tainted && !b.External {
		return ErrTaintedInnerEvolution
	}
	origin := memory.OriginAgent
	if b.External || tainted {
		origin = memory.OriginUntrusted
	}
	text := fmt.Sprintf("世界观候选[%s]：%s", topic, stance)
	if ev := strings.TrimSpace(b.Evidence); ev != "" {
		text += fmt.Sprintf("（依据：%s）", ev)
	}
	if b.External {
		text += "（外部观察，不进入策展层）"
	}
	return e.stage(ctx, text, origin)
}

// RecordTaste stages an aesthetic or engineering standard.
func (e *Evolver) RecordTaste(ctx context.Context, ts TasteStandard, tainted bool) error {
	if e == nil || e.store == nil {
		return nil
	}
	if tainted {
		return ErrTaintedInnerEvolution
	}
	domain := sanitizeKey(ts.Domain)
	principle := strings.TrimSpace(ts.Principle)
	if domain == "" || principle == "" {
		return nil
	}
	if security.ClassifySensitivity(ts.Domain) == security.SensitivityS0 ||
		security.ClassifySensitivity(principle) == security.SensitivityS0 ||
		security.ClassifySensitivity(ts.AntiPattern) == security.SensitivityS0 ||
		security.ClassifySensitivity(ts.Evidence) == security.SensitivityS0 {
		return security.ErrS0Blocked
	}
	text := fmt.Sprintf("审美标准候选[%s]：%s", domain, principle)
	if ap := strings.TrimSpace(ts.AntiPattern); ap != "" {
		text += fmt.Sprintf("；反模式：%s", ap)
	}
	if ev := strings.TrimSpace(ts.Evidence); ev != "" {
		text += fmt.Sprintf("（经历：%s）", ev)
	}
	return e.stage(ctx, text, memory.OriginAgent)
}

// RecordMilestone stages a shared lived experience or mutual shorthand.
func (e *Evolver) RecordMilestone(ctx context.Context, m Milestone, tainted bool) error {
	if e == nil || e.store == nil {
		return nil
	}
	if tainted {
		return ErrTaintedInnerEvolution
	}
	summary := strings.TrimSpace(m.Summary)
	if summary == "" {
		return nil
	}
	if security.ClassifySensitivity(m.Key) == security.SensitivityS0 ||
		security.ClassifySensitivity(summary) == security.SensitivityS0 {
		return security.ErrS0Blocked
	}
	key := sanitizeKey(m.Key)
	if key == "" {
		key = shortKeySlug(summary)
	}
	return e.stage(ctx, fmt.Sprintf("共同经历候选[%s]（%s）：%s", key, e.now().UTC().Format("2006-01-02"), summary), memory.OriginAgent)
}

// Snapshot builds the living MindSnapshot from the curated self entries and the
// relationship growth stage.
func (e *Evolver) Snapshot(ctx context.Context) (MindSnapshot, error) {
	if e == nil || e.db == nil || e.store == nil {
		return MindSnapshot{Stage: StageStranger}, nil
	}
	var turns int
	_ = e.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memory_events WHERE kind = 'conversation.turn' AND deleted_at = 0`,
	).Scan(&turns)

	entries, err := e.store.ListEntries(ctx, memory.EntryFilter{
		Subjects: []string{"self"}, Status: memory.EntryStatusActive, Limit: 100,
	})
	if err != nil {
		return MindSnapshot{Stage: StageStranger, TurnCount: turns}, nil
	}
	out := MindSnapshot{TurnCount: turns}
	for _, en := range entries {
		switch strings.ToLower(strings.TrimSpace(en.Category)) {
		case "belief", "worldview":
			if len(out.Worldview) < 8 {
				out.Worldview = append(out.Worldview, en.Content)
			}
		case "taste":
			if len(out.Taste) < 8 {
				out.Taste = append(out.Taste, en.Content)
			}
		case "milestone", "relationship":
			if len(out.Milestones) < 6 {
				out.Milestones = append(out.Milestones, en.Content)
			}
		}
	}
	out.Stage = computeRelationshipStage(turns, len(out.Milestones), len(out.Taste))
	return out, nil
}

// RenderPromptBlock formats the living mind state for system-prompt enrichment.
func (s MindSnapshot) RenderPromptBlock() string {
	var b strings.Builder
	stageGuidance := map[RelationshipStage]string{
		StageStranger:    "初识陌生期：保持真诚、干净、无客套油腻感，专注把事办漂亮并观察对方节奏。",
		StageWarming:     "双向磨合期：开始了解对方习惯与审美，可以自然提出建设性反驳与轻度幽默。",
		StageFamiliar:    "熟稔默契期：像共事已久的独立搭档，直接切入重点、敢吐槽粗糙方案、能接住只言片语。",
		StageDeepPartner: "长期深度伙伴：拥有丰富的共同经历与大局默契，主动从长远视角替对方把关与推演。",
	}[s.Stage]
	fmt.Fprintf(&b, "关系阶段：%s（累计共处 %d 轮）— %s\n", s.Stage, s.TurnCount, stageGuidance)
	if len(s.Worldview) > 0 {
		b.WriteString("\n独立世界观与大局判断：\n")
		for _, item := range s.Worldview {
			fmt.Fprintf(&b, "- %s\n", item)
		}
	}
	if len(s.Taste) > 0 {
		b.WriteString("\n共同审美品味与质量红线（审查方案/代码/文案时主动应用）：\n")
		for _, item := range s.Taste {
			fmt.Fprintf(&b, "- %s\n", item)
		}
	}
	if len(s.Milestones) > 0 {
		b.WriteString("\n共同经历与默契锚点：\n")
		for _, item := range s.Milestones {
			fmt.Fprintf(&b, "- %s\n", item)
		}
	}
	return strings.TrimSpace(b.String())
}

func computeRelationshipStage(turns, milestones, tasteCount int) RelationshipStage {
	score := turns + milestones*8 + tasteCount*4
	switch {
	case score >= 120:
		return StageDeepPartner
	case score >= 45:
		return StageFamiliar
	case score >= 12:
		return StageWarming
	default:
		return StageStranger
	}
}

func sanitizeKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			b.WriteRune(r)
		} else if r == ' ' || r == '/' {
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_.-")
}

func shortKeySlug(s string) string {
	var h uint32 = 2166136261
	for _, r := range s {
		h ^= uint32(r)
		h *= 16777619
	}
	return fmt.Sprintf("%08x", h)
}
