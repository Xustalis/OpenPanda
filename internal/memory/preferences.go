// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/google/uuid"
)

const (
	minObservationsToPromote = 3
	minProjectsToPromoteUser = 2
)

// ErrCrossProjectPromotionBlocked is returned when attempting to promote a
// project-scoped preference to global user scope without >=2 distinct projects
// and explicit user confirmation.
var ErrCrossProjectPromotionBlocked = errors.New("memory/preferences: requires >=2 independent projects and explicit user confirmation to promote to user scope")

// PreferenceConflict represents an unresolved disagreement between an existing
// stored preference and a newly induced candidate (zero silent overwrite).
type PreferenceConflict struct {
	ConflictID      string `json:"conflict_id"`
	Scope           string `json:"scope"`
	AttrKey         string `json:"attr_key"`
	ExistingFactID  string `json:"existing_fact_id"`
	ExistingContent string `json:"existing_content"`
	ProposedContent string `json:"proposed_content"`
	Status          string `json:"status"` // "pending_confirm" | "accepted_new" | "kept_old"
	CreatedAt       int64  `json:"created_at"`
}

// ObserveResult describes the outcome of recording one preference signal.
type ObserveResult struct {
	Status           string              `json:"status"` // "observed" | "promoted" | "pending_confirm" | "unchanged"
	ObservationCount int                 `json:"observation_count"`
	Fact             *LongTermFact       `json:"fact,omitempty"`
	Conflict         *PreferenceConflict `json:"conflict,omitempty"`
	ConfirmPrompt    string              `json:"confirm_prompt,omitempty"`
}

// InterviewQuestion defines one step of the optional 10-minute cold-start
// values & work-habits onboarding interview.
type InterviewQuestion struct {
	AttrKey  string `json:"attr_key"`
	Category string `json:"category"`
	Prompt   string `json:"prompt"`
}

// PreferenceEngine implements the preference understanding pipeline:
//   - Single observation stays an observation (never becomes a rule)
//   - >= 3 matching observations promote to a rule in scope=project:<id> by default
//   - Conflicts NEVER silently overwrite existing rules (zero mis-overwrite rate)
//   - Promotion from project:<id> to global user scope requires >= 2 independent
//     projects AND explicit user confirmation
type PreferenceEngine struct {
	db    *sql.DB
	store *LongTermStore
	now   func() time.Time
}

func NewPreferenceEngine(db *sql.DB) *PreferenceEngine {
	return &PreferenceEngine{
		db:    db,
		store: NewLongTermStore(db),
		now:   time.Now,
	}
}

// Observe records a preference observation. By default, observations
// live inside "project:<projectID>" when projectID is provided, preventing
// unconfirmed project habits from contaminating sibling projects.
func (p *PreferenceEngine) Observe(ctx context.Context, projectID, attrKey, content, sourceKind string) (ObserveResult, error) {
	attrKey = strings.TrimSpace(attrKey)
	content = strings.TrimSpace(content)
	if attrKey == "" || content == "" {
		return ObserveResult{}, fmt.Errorf("memory/preferences: attr_key and content are required")
	}
	if security.ClassifySensitivity(content) == security.SensitivityS0 {
		return ObserveResult{}, security.ErrS0Blocked
	}
	scope := "user"
	proj := strings.TrimSpace(projectID)
	if proj != "" {
		scope = "project:" + proj
	}
	if strings.TrimSpace(sourceKind) == "" {
		sourceKind = "implicit"
	}

	now := p.now().Unix()
	obsID := "obs-" + uuid.NewString()
	if _, err := p.db.ExecContext(ctx,
		`INSERT INTO preference_observations(obs_id, scope, attr_key, content, source_kind, project_id, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?)`,
		obsID, scope, attrKey, content, sourceKind, proj, now,
	); err != nil {
		return ObserveResult{}, err
	}

	// Count matching normalized OR semantically similar (Han-bigram Jaccard
	// >= 0.65) observations for (scope, attr_key) so paraphrased CN/EN
	// preferences still cluster and promote.
	normContent := normalizePrefText(content)
	candTokens := bigramTokenSet(content)
	rows, err := p.db.QueryContext(ctx,
		`SELECT content FROM preference_observations WHERE scope = ? AND attr_key = ?`, scope, attrKey)
	if err != nil {
		return ObserveResult{}, err
	}
	matchCount := 0
	for rows.Next() {
		var c string
		if rows.Scan(&c) == nil && prefTextsMatch(normContent, candTokens, c) {
			matchCount++
		}
	}
	_ = rows.Close()

	// Single or double observation stays strictly an observation (never a rule).
	if matchCount < minObservationsToPromote {
		return ObserveResult{
			Status:           "observed",
			ObservationCount: matchCount,
		}, nil
	}

	// Check if an active fact already exists for (scope, attr_key).
	var existingID, existingContent string
	err = p.db.QueryRowContext(ctx,
		`SELECT fact_id, content FROM memory_facts WHERE scope = ? AND attr_key = ? AND valid_to = 0 ORDER BY updated_at DESC LIMIT 1`,
		scope, attrKey,
	).Scan(&existingID, &existingContent)

	if err == nil && existingID != "" {
		if prefTextsMatch(normContent, candTokens, existingContent) {
			return ObserveResult{
				Status:           "unchanged",
				ObservationCount: matchCount,
			}, nil
		}
		// zero mis-overwrite invariant: conflicting preference enters pending_confirm!
		conf := PreferenceConflict{
			ConflictID:      "pconf-" + uuid.NewString(),
			Scope:           scope,
			AttrKey:         attrKey,
			ExistingFactID:  existingID,
			ExistingContent: existingContent,
			ProposedContent: content,
			Status:          "pending_confirm",
			CreatedAt:       now,
		}
		if _, ierr := p.db.ExecContext(ctx,
			`INSERT INTO preference_conflicts(conflict_id, scope, attr_key, existing_fact_id, existing_content, proposed_content, status, created_at, resolved_at)
			 VALUES(?, ?, ?, ?, ?, ?, 'pending_confirm', ?, 0)`,
			conf.ConflictID, conf.Scope, conf.AttrKey, conf.ExistingFactID, conf.ExistingContent, conf.ProposedContent, conf.CreatedAt,
		); ierr != nil {
			return ObserveResult{}, ierr
		}
		return ObserveResult{
			Status:           "pending_confirm",
			ObservationCount: matchCount,
			Conflict:         &conf,
			ConfirmPrompt:    fmt.Sprintf("关于 %s，之前记住的是「%s」，近期多次观察到你更倾向「%s」——以后按新的来，还是保留旧规则？", attrKey, existingContent, content),
		}, nil
	}

	// No existing conflict: promote induced rule into memory_facts!
	// project-scoped rules stay strictly inside project:<id> (ShareableToAgents=false
	// globally; BriefCompiler explicitly loads current project's own scope).
	fact, err := p.savePreference(ctx, LongTermFact{
		Scope:             scope,
		AttrKey:           attrKey,
		Content:           content,
		Confidence:        0.85,
		ProvenanceTier:    "induced_preference",
		ShareableToAgents: scope == "user",
	})
	if err != nil {
		return ObserveResult{}, err
	}
	return ObserveResult{
		Status:           "promoted",
		ObservationCount: matchCount,
		Fact:             &fact,
	}, nil
}

// ListPendingConflicts returns all unresolved preference conflicts waiting for
// a 1-sentence user confirmation.
func (p *PreferenceEngine) ListPendingConflicts(ctx context.Context, limit int) ([]PreferenceConflict, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := p.db.QueryContext(ctx,
		`SELECT conflict_id, scope, attr_key, existing_fact_id, existing_content, proposed_content, status, created_at
		 FROM preference_conflicts WHERE status = 'pending_confirm' ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PreferenceConflict
	for rows.Next() {
		var c PreferenceConflict
		if err := rows.Scan(&c.ConflictID, &c.Scope, &c.AttrKey, &c.ExistingFactID, &c.ExistingContent, &c.ProposedContent, &c.Status, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ResolveConflict resolves a pending preference conflict after explicit user confirmation.
func (p *PreferenceEngine) ResolveConflict(ctx context.Context, conflictID string, acceptProposed bool) error {
	var c PreferenceConflict
	if err := p.db.QueryRowContext(ctx,
		`SELECT conflict_id, scope, attr_key, existing_fact_id, existing_content, proposed_content, status, created_at
		 FROM preference_conflicts WHERE conflict_id = ?`, strings.TrimSpace(conflictID),
	).Scan(&c.ConflictID, &c.Scope, &c.AttrKey, &c.ExistingFactID, &c.ExistingContent, &c.ProposedContent, &c.Status, &c.CreatedAt); err != nil {
		return err
	}
	if c.Status != "pending_confirm" {
		return errors.New("memory/preferences: conflict already resolved")
	}
	var proposedFact LongTermFact
	var prefVec precomputedVec
	if acceptProposed {
		proposedFact = LongTermFact{
			Scope:             c.Scope,
			AttrKey:           c.AttrKey,
			Content:           c.ProposedContent,
			Confidence:        0.92,
			ProvenanceTier:    "user_confirmed_conflict",
			ShareableToAgents: c.Scope == "user",
		}
		prefVec = p.store.precomputeFactVec(ctx, proposedFact)
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := p.now().Unix()
	status := "kept_old"
	if acceptProposed {
		status = "accepted_new"
		var current string
		if err := tx.QueryRowContext(ctx, `SELECT fact_id FROM memory_facts WHERE scope=? AND attr_key=? AND valid_to=0`, c.Scope, c.AttrKey).Scan(&current); err != nil {
			return err
		}
		if current != c.ExistingFactID {
			return errors.New("memory/preferences: stale conflict")
		}
		if _, err := p.savePreferenceTx(ctx, tx, proposedFact, prefVec); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE preference_conflicts SET status=?,resolved_at=? WHERE conflict_id=? AND status='pending_confirm'`, status, now, c.ConflictID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("memory/preferences: conflict already resolved")
	}
	return tx.Commit()
}

func (p *PreferenceEngine) savePreference(ctx context.Context, f LongTermFact) (LongTermFact, error) {
	if security.ClassifySensitivity(f.Content) == security.SensitivityS0 {
		return LongTermFact{}, security.ErrS0Blocked
	}
	prefVec := p.store.precomputeFactVec(ctx, f)
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return LongTermFact{}, err
	}
	defer tx.Rollback()
	fact, err := p.savePreferenceTx(ctx, tx, f, prefVec)
	if err != nil {
		return LongTermFact{}, err
	}
	return fact, tx.Commit()
}

// Keep the curated brief and the conflict history in the same transaction.
func (p *PreferenceEngine) savePreferenceTx(ctx context.Context, tx *sql.Tx, f LongTermFact, prefVec precomputedVec) (LongTermFact, error) {
	var protected bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memory_entries WHERE subject=? AND attr_key=? AND status='active' AND (visibility='private' OR category!='preference'))`, f.Scope, f.AttrKey).Scan(&protected); err != nil {
		return LongTermFact{}, err
	}
	if protected {
		return LongTermFact{}, errors.New("memory/preferences: protected entry already exists")
	}
	fact, err := p.store.upsertFactTx(ctx, tx, f, prefVec)
	if err != nil {
		return LongTermFact{}, err
	}
	origin := OriginOwner
	if f.ProvenanceTier == "induced_preference" {
		origin = OriginAgent
	}
	_, err = p.store.upsertEntryTx(ctx, tx, Entry{Subject: f.Scope, AttrKey: f.AttrKey, Category: "preference", Content: f.Content, Confidence: f.Confidence, OriginClass: string(origin), Shareable: f.ShareableToAgents, SourceIDs: []string{fact.FactID}}, prefVec, precomputedVec{})
	return fact, err
}

// PromoteProjectPrefToUser promotes a project preference to global user scope
// ONLY when the same preference appears independently across >= 2 distinct
// projects AND userConfirmed is true.
func (p *PreferenceEngine) PromoteProjectPrefToUser(ctx context.Context, attrKey, content string, userConfirmed bool) (LongTermFact, error) {
	if !userConfirmed {
		return LongTermFact{}, ErrCrossProjectPromotionBlocked
	}
	attrKey = strings.TrimSpace(attrKey)
	content = strings.TrimSpace(content)
	if security.ClassifySensitivity(content) == security.SensitivityS0 {
		return LongTermFact{}, security.ErrS0Blocked
	}

	// Require matching content, not merely two uses of the same key.
	projects := map[string]bool{}
	rows, err := p.db.QueryContext(ctx, `SELECT scope,content FROM memory_facts WHERE attr_key=? AND valid_to=0 AND scope LIKE 'project:%' UNION SELECT scope,content FROM preference_observations WHERE attr_key=? AND scope LIKE 'project:%'`, attrKey, attrKey)
	if err != nil {
		return LongTermFact{}, err
	}
	for rows.Next() {
		var scope, value string
		if err := rows.Scan(&scope, &value); err != nil {
			rows.Close()
			return LongTermFact{}, err
		}
		if normalizePrefText(value) == normalizePrefText(content) {
			projects[scope] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return LongTermFact{}, err
	}
	if len(projects) < minProjectsToPromoteUser {
		return LongTermFact{}, fmt.Errorf("%w (found %d project(s))", ErrCrossProjectPromotionBlocked, len(projects))
	}

	return p.savePreference(ctx, LongTermFact{
		Scope:             "user",
		AttrKey:           attrKey,
		Content:           content,
		Confidence:        0.95,
		ProvenanceTier:    "user_confirmed_cross_project",
		ShareableToAgents: true,
	})
}

// ColdStartInterviewQuestions returns the concise, skippable 10-minute values
// & work-habits cold-start interview.
func ColdStartInterviewQuestions() []InterviewQuestion {
	return []InterviewQuestion{
		{AttrKey: "preference.communication_style", Category: "communication", Prompt: "你更希望我直接给结论和反驳，还是先铺垫再给温和建议？"},
		{AttrKey: "preference.work_rhythm", Category: "rhythm", Prompt: "你一天中深度专注的黄金时段是什么时候？哪些时段不想被打扰？"},
		{AttrKey: "preference.decision_values", Category: "values", Prompt: "做重要取舍时，你最看重哪些底线（例如长期复利、重要人际关系、现金流安全、自由度）？"},
		{AttrKey: "preference.quality_taste", Category: "taste", Prompt: "写代码、文档或方案时，你最不能忍受哪些粗糙做法？"},
		{AttrKey: "preference.proactive_boundary", Category: "autonomy", Prompt: "哪些事希望我默默提前预制好草稿，哪些事必须先问你再动？"},
	}
}

// RecordInterviewAnswer persists a cold-start interview answer as high-confidence
// user_declared memory.
func (p *PreferenceEngine) RecordInterviewAnswer(ctx context.Context, attrKey, answer string, shareableToAgents bool) (LongTermFact, error) {
	attrKey = strings.TrimSpace(attrKey)
	answer = strings.TrimSpace(answer)
	if attrKey == "" || answer == "" {
		return LongTermFact{}, fmt.Errorf("memory/preferences: attr_key and answer are required")
	}
	return p.savePreference(ctx, LongTermFact{
		Scope:             "user",
		AttrKey:           attrKey,
		Content:           answer,
		Confidence:        0.95,
		ProvenanceTier:    "user_declared",
		ShareableToAgents: shareableToAgents,
	})
}

func normalizePrefText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(s)), " "))
}

// hasNegationPolarityMismatch rejects clustering two preferences whose
// negation/polarity markers disagree (e.g. "always use tabs" vs "never use tabs",
// "尽量结论先行" vs "不要结论先行"), even when their bigram Jaccard is high.
func hasNegationPolarityMismatch(normA, normB string) bool {
	return prefHasNegation(normA) != prefHasNegation(normB)
}

func prefHasNegation(norm string) bool {
	cnMarkers := []string{"不要", "不能", "禁止", "切勿", "别再", "别用", "别加", "别写", "别输出", "先不", "不必", "不用", "不给", "不放", "不留", "不希望", "不喜欢", "不推荐", "避免", "勿", "不"}
	for _, m := range cnMarkers {
		if m == "不" {
			// Skip benign compounds like "不同"/"不错" — match key directive verbs only.
			for _, verb := range []string{"不输出", "不使用", "不显示", "不加", "不写", "不修改", "不先", "不采用", "不默认", "不自动", "不开启", "不主动", "不保留"} {
				if strings.Contains(norm, verb) {
					return true
				}
			}
			continue
		}
		if strings.Contains(norm, m) {
			return true
		}
	}
	for _, tok := range strings.FieldsFunc(norm, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '\'')
	}) {
		switch tok {
		case "no", "not", "never", "don't", "dont", "avoid", "without", "forbid", "forbidden", "stop", "disable", "disabled":
			return true
		}
	}
	return false
}

// prefTextsMatch treats two preference observations as the same rule when
// their normalized strings match OR their Han-bigram Jaccard similarity is at
// least 0.65 (allowing paraphrased Chinese/English expressions to cluster)
// without disagreeing on negation polarity.
func prefTextsMatch(normA string, tokensA map[string]struct{}, b string) bool {
	normB := normalizePrefText(b)
	if normB == normA {
		return true
	}
	if hasNegationPolarityMismatch(normA, normB) {
		return false
	}
	if len(tokensA) == 0 {
		return false
	}
	tokensB := bigramTokenSet(b)
	if len(tokensB) == 0 {
		return false
	}
	inter := 0
	for tok := range tokensA {
		if _, ok := tokensB[tok]; ok {
			inter++
		}
	}
	union := len(tokensA) + len(tokensB) - inter
	return union > 0 && float64(inter)/float64(union) >= 0.65
}
