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

// RelationshipStage models the organic "stranger -> warming -> familiar -> deep_partner"
// arc grown from shared turns, milestones, and mutual calibration.
type RelationshipStage string

const (
	StageStranger    RelationshipStage = "stranger"
	StageWarming     RelationshipStage = "warming"
	StageFamiliar    RelationshipStage = "familiar"
	StageDeepPartner RelationshipStage = "deep_partner"
)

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

// Evolver manages the living evolution of WORLDVIEW.md, TASTE.md, SOUL.md, and
// RELATIONSHIP.md backed by time-aware memory_facts and conflict-safe Vault sync.
type Evolver struct {
	db    *sql.DB
	store *memory.LongTermStore
	vault *memory.Vault
	now   func() time.Time
}

func NewEvolver(db *sql.DB, vault *memory.Vault) *Evolver {
	return &Evolver{
		db:    db,
		store: memory.NewLongTermStore(db),
		vault: vault,
		now:   time.Now,
	}
}

// RecordBelief upserts an evidence-backed worldview perspective and syncs WORLDVIEW.md.
// External observations (e.g. from RSS macro feeds) are allowed with lower initial
// conviction and explicitly marked provenance_tier="external_observed".
func (e *Evolver) RecordBelief(ctx context.Context, b Belief, tainted bool) error {
	if e == nil || e.store == nil {
		return nil
	}
	topic := sanitizeKey(b.Topic)
	stance := strings.TrimSpace(b.Stance)
	if topic == "" || stance == "" {
		return nil
	}
	if security.ClassifySensitivity(stance) == security.SensitivityS0 {
		return security.ErrS0Blocked
	}
	if tainted && !b.External {
		return ErrTaintedInnerEvolution
	}
	conv := b.Conviction
	if conv <= 0 {
		conv = 0.65
	}
	if conv > 1 {
		conv = 1
	}
	prov := "co_experienced"
	if b.External || tainted {
		prov = "external_observed"
		if conv > 0.65 {
			conv = 0.65 // external macro observations never override strong co-experienced beliefs
		}
	}
	content := stance
	if ev := strings.TrimSpace(b.Evidence); ev != "" {
		content = fmt.Sprintf("%s（依据：%s）", stance, ev)
	}
	if _, err := e.store.UpsertFact(ctx, memory.LongTermFact{
		Scope:             "worldview",
		AttrKey:           "worldview." + topic,
		Content:           content,
		Confidence:        conv,
		ProvenanceTier:    prov,
		ShareableToAgents: false,
	}); err != nil {
		return err
	}
	return e.syncProfileFile(ctx, "WORLDVIEW.md", "worldview", "已沉淀的世界观与大局观")
}

// RecordTaste records an aesthetic or engineering standard and syncs TASTE.md.
// Taste standards are marked shareable_to_agents=true so BriefCompiler passes
// the user's & assistant's quality bar directly into Claude Code / Codex!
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
	if security.ClassifySensitivity(principle) == security.SensitivityS0 {
		return security.ErrS0Blocked
	}
	content := fmt.Sprintf("[%s] %s", domain, principle)
	if ap := strings.TrimSpace(ts.AntiPattern); ap != "" {
		content += fmt.Sprintf("；反模式：%s", ap)
	}
	if ev := strings.TrimSpace(ts.Evidence); ev != "" {
		content += fmt.Sprintf("（经历：%s）", ev)
	}
	key := "taste." + domain + "." + shortKeySlug(principle)
	if _, err := e.store.UpsertFact(ctx, memory.LongTermFact{
		Scope:             "taste",
		AttrKey:           key,
		Content:           content,
		Confidence:        0.88,
		ProvenanceTier:    "co_experienced",
		ShareableToAgents: true,
	}); err != nil {
		return err
	}
	return e.syncProfileFile(ctx, "TASTE.md", "taste", "共同沉淀的审美品味与工程标准")
}

// RecordMilestone logs a shared lived experience or mutual shorthand into RELATIONSHIP.md.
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
	if security.ClassifySensitivity(summary) == security.SensitivityS0 {
		return security.ErrS0Blocked
	}
	key := sanitizeKey(m.Key)
	if key == "" {
		key = shortKeySlug(summary)
	}
	dated := fmt.Sprintf("[%s] %s", e.now().UTC().Format("2006-01-02"), summary)
	if _, err := e.store.UpsertFact(ctx, memory.LongTermFact{
		Scope:             "relationship",
		AttrKey:           "milestone." + key,
		Content:           dated,
		Confidence:        0.92,
		ProvenanceTier:    "co_experienced",
		ShareableToAgents: false,
	}); err != nil {
		return err
	}
	return e.syncProfileFile(ctx, "RELATIONSHIP.md", "relationship", "共同经历的里程碑与相处默契")
}

// Snapshot builds the living MindSnapshot including relationship growth stage.
func (e *Evolver) Snapshot(ctx context.Context) (MindSnapshot, error) {
	if e == nil || e.db == nil || e.store == nil {
		return MindSnapshot{Stage: StageStranger}, nil
	}
	var turns int
	_ = e.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memory_events WHERE kind = 'conversation.turn' AND deleted_at = 0`,
	).Scan(&turns)

	wv, _ := e.store.ListActiveFacts(ctx, "worldview", 8)
	ts, _ := e.store.ListActiveFacts(ctx, "taste", 8)
	ms, _ := e.store.ListActiveFacts(ctx, "relationship", 6)

	stage := computeRelationshipStage(turns, len(ms), len(ts))
	out := MindSnapshot{
		Stage:     stage,
		TurnCount: turns,
	}
	for _, f := range wv {
		out.Worldview = append(out.Worldview, f.Content)
	}
	for _, f := range ts {
		out.Taste = append(out.Taste, f.Content)
	}
	for _, f := range ms {
		out.Milestones = append(out.Milestones, f.Content)
	}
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

const (
	managedBlockStart = "<!-- openpanda:evolved:start -->"
	managedBlockEnd   = "<!-- openpanda:evolved:end -->"
)

// syncProfileFile updates the managed section inside one Vault profile file
// via CAS without ever erasing human-written notes outside the managed markers.
func (e *Evolver) syncProfileFile(ctx context.Context, fileName, scope, heading string) error {
	if e.vault == nil {
		return nil
	}
	doc, err := e.vault.ReadProfile(fileName)
	if err != nil {
		return err
	}
	facts, err := e.store.ListActiveFacts(ctx, scope, 30)
	if err != nil {
		return err
	}
	var block strings.Builder
	block.WriteString(managedBlockStart + "\n")
	fmt.Fprintf(&block, "## %s\n\n", heading)
	for _, f := range facts {
		fmt.Fprintf(&block, "- `%s` %s\n", f.AttrKey, f.Content)
	}
	block.WriteString(managedBlockEnd)

	updated := spliceManagedBlock(doc.Content, block.String())
	if updated == doc.Content {
		return nil
	}
	_, err = e.vault.WriteProfileCAS(fileName, doc.SHA256, updated)
	if errors.Is(err, memory.ErrVaultConflict) {
		return nil // conflict copy preserved safely; do not fail caller
	}
	return err
}

func spliceManagedBlock(existing, replacement string) string {
	start := strings.Index(existing, managedBlockStart)
	end := strings.Index(existing, managedBlockEnd)
	if start >= 0 && end > start {
		return existing[:start] + replacement + existing[end+len(managedBlockEnd):]
	}
	trimmed := strings.TrimRight(existing, "\n")
	return trimmed + "\n\n" + replacement + "\n"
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
	runes := []rune(strings.TrimSpace(s))
	if len(runes) > 12 {
		runes = runes[:12]
	}
	var h uint32 = 2166136261
	for _, r := range s {
		h ^= uint32(r)
		h *= 16777619
	}
	return fmt.Sprintf("%08x", h)
}
