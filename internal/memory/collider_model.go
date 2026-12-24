// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// PromptCompleter abstracts a single system+user LLM completion call (satisfied
// by *entry.Client) without introducing a package dependency cycle.
type PromptCompleter interface {
	Complete(ctx context.Context, system, user string) (string, error)
}

// LLMColliderModel implements ColliderModel on top of any PromptCompleter.
// Silence is strictly the default: malformed output or missing insight fields
// degrade cleanly to Silent=true so background dreaming never spams the user.
type LLMColliderModel struct {
	resolve func() PromptCompleter
}

// NewLLMColliderModel constructs a production ColliderModel backed by a dynamic
// PromptCompleter resolver (e.g. coreNode.BusinessModel). Returning nil from
// resolve causes Collide to return Silent=true without error.
func NewLLMColliderModel(resolve func() PromptCompleter) *LLMColliderModel {
	return &LLMColliderModel{resolve: resolve}
}

const colliderSystemPrompt = `You are OpenPanda's world-side background presence collider (diverge-then-evaluate).
Your job is to inspect unresolved long-term questions (UNRESOLVED.md) alongside recent unfiltered fragments — strictly WITHOUT relying on user-profile personal preferences.
Step 1 (Diverge): Brainstorm up to 3 genuinely distinct cross-domain hypotheses connecting a fragment to an unresolved question (or return an empty candidates array when no genuine connection exists).
Step 2 (Critique & Score): For each candidate, write a concrete counterexample, what happens if wrong, and score novelty, relevance, falsifiability, and overall confidence in [0.0, 1.0]. Never invent facts, never flatter, and never propose autonomous external actions.

Respond with a single JSON object ONLY (no prose outside JSON):
{
  "candidates": [
    {
      "unresolved_id": "",
      "trigger_fragment": "",
      "insight_md": "",
      "counterexample": "",
      "if_wrong_impact": "",
      "novelty": 0.0,
      "relevance": 0.0,
      "falsifiability": 0.0,
      "confidence": 0.0
    }
  ]
}`

type colliderCandidateWire struct {
	UnresolvedID    string  `json:"unresolved_id"`
	TriggerFragment string  `json:"trigger_fragment"`
	InsightMD       string  `json:"insight_md"`
	Counterexample  string  `json:"counterexample"`
	IfWrongImpact   string  `json:"if_wrong_impact"`
	Novelty         float64 `json:"novelty"`
	Relevance       float64 `json:"relevance"`
	Falsifiability  float64 `json:"falsifiability"`
	Confidence      float64 `json:"confidence"`
}

type colliderWireResponse struct {
	Silent          bool                    `json:"silent"`
	UnresolvedID    string                  `json:"unresolved_id"`
	TriggerFragment string                  `json:"trigger_fragment"`
	InsightMD       string                  `json:"insight_md"`
	Counterexample  string                  `json:"counterexample"`
	IfWrongImpact   string                  `json:"if_wrong_impact"`
	Confidence      float64                 `json:"confidence"`
	Candidates      []colliderCandidateWire `json:"candidates"`
}

// Collide invokes the configured LLM with unresolved questions and recent
// fragments, parsing a strict JSON response with silence-by-default fallback.
func (m *LLMColliderModel) Collide(ctx context.Context, unresolved []UnresolvedItem, unfilteredFragments []string) (CollisionResult, error) {
	if m == nil || m.resolve == nil || len(unresolved) == 0 || len(unfilteredFragments) == 0 {
		return CollisionResult{Silent: true}, nil
	}
	client := m.resolve()
	if client == nil {
		return CollisionResult{Silent: true}, nil
	}

	var b strings.Builder
	b.WriteString("## UNRESOLVED QUESTIONS\n")
	for _, u := range unresolved {
		fmt.Fprintf(&b, "- [%s] (weight=%.2f): %s\n", u.ID, u.Weight, u.Question)
	}
	b.WriteString("\n## RECENT UNFILTERED FRAGMENTS\n")
	for _, f := range unfilteredFragments {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		fmt.Fprintf(&b, "- %s\n", f)
	}

	ctx = security.WithEgressSourceIfAbsent(ctx, security.EgressSource{Kind: "dream", ID: "collider"})
	raw, err := client.Complete(ctx, colliderSystemPrompt, b.String())
	if err != nil {
		return CollisionResult{Silent: true}, err
	}
	return parseColliderJSON(raw), nil
}

func parseColliderJSON(raw string) CollisionResult {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if idx := strings.Index(s, "\n"); idx != -1 {
			s = s[idx+1:]
		}
		if end := strings.LastIndex(s, "```"); end != -1 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	if start := strings.IndexByte(s, '{'); start != -1 {
		if end := strings.LastIndexByte(s, '}'); end > start {
			s = s[start : end+1]
		}
	}
	var w colliderWireResponse
	if err := json.Unmarshal([]byte(s), &w); err != nil {
		return CollisionResult{Silent: true}
	}
	// Multi-candidate diverge-then-evaluate payload: pick the highest-scoring
	// candidate after blending novelty, relevance, falsifiability, and
	// confidence (penalizing candidates that omit a counterexample).
	if len(w.Candidates) > 0 {
		var best *CollisionResult
		bestScore := -1.0
		for _, c := range w.Candidates {
			insight := strings.TrimSpace(c.InsightMD)
			if insight == "" {
				continue
			}
			conf := clamp01(c.Confidence)
			score := conf
			if c.Novelty > 0 || c.Relevance > 0 || c.Falsifiability > 0 {
				score = 0.45*conf + 0.25*clamp01(c.Novelty) + 0.15*clamp01(c.Relevance) + 0.15*clamp01(c.Falsifiability)
			}
			if strings.TrimSpace(c.Counterexample) == "" && score > 0.75 {
				score = 0.75
			}
			if score > bestScore {
				bestScore = score
				best = &CollisionResult{
					Silent:          false,
					UnresolvedID:    strings.TrimSpace(c.UnresolvedID),
					TriggerFragment: strings.TrimSpace(c.TriggerFragment),
					InsightMD:       insight,
					Counterexample:  strings.TrimSpace(c.Counterexample),
					IfWrongImpact:   strings.TrimSpace(c.IfWrongImpact),
					Confidence:      score,
				}
			}
		}
		if best == nil {
			return CollisionResult{Silent: true}
		}
		return *best
	}
	if w.Silent || strings.TrimSpace(w.InsightMD) == "" {
		return CollisionResult{Silent: true, Confidence: clamp01(w.Confidence)}
	}
	return CollisionResult{
		Silent:          false,
		UnresolvedID:    strings.TrimSpace(w.UnresolvedID),
		TriggerFragment: strings.TrimSpace(w.TriggerFragment),
		InsightMD:       strings.TrimSpace(w.InsightMD),
		Counterexample:  strings.TrimSpace(w.Counterexample),
		IfWrongImpact:   strings.TrimSpace(w.IfWrongImpact),
		Confidence:      clamp01(w.Confidence),
	}
}

// RecentEventFragments reads up to maxLines recent episodic observation texts
// from the last N days to feed the Collider. The input is deliberately
// unfiltered — whatever the assistant noticed, not what relates to the user —
// and carries no user-profile content: only work observations and distillation
// candidates are eligible, never raw conversation turns.
func RecentEventFragments(db *sql.DB, now time.Time, days, maxLines int) []string {
	if db == nil || days <= 0 || maxLines <= 0 {
		return nil
	}
	since := now.AddDate(0, 0, -days).Unix()
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(candidateKinds)), ",")
	args := make([]any, 0, len(candidateKinds)+2)
	args = append(args, since)
	for _, k := range candidateKinds {
		args = append(args, k)
	}
	args = append(args, maxLines)
	rows, err := db.Query(
		`SELECT payload_json FROM memory_events
		 WHERE created_at >= ? AND deleted_at = 0 AND visibility!='private' AND kind IN (`+placeholders+`)
		 ORDER BY seq DESC LIMIT ?`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			break
		}
		if text := observationText(payload); text != "" {
			out = append(out, text)
		}
	}
	return out
}

// RecentDailyFragments reads up to maxLines non-empty lines from the last N
// days of daily logs to feed the Collider without pre-filtering by topic.
// Since V92 the daily logs are frozen; new installations should use
// RecentEventFragments.
func RecentDailyFragments(daily *Daily, now time.Time, days, maxLines int) []string {
	if daily == nil || days <= 0 || maxLines <= 0 {
		return nil
	}
	var out []string
	for d := 0; d < days && len(out) < maxLines; d++ {
		path := daily.PathFor(now.AddDate(0, 0, -d))
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		lines := strings.Split(string(raw), "\n")
		for i := len(lines) - 1; i >= 0 && len(out) < maxLines; i-- {
			line := strings.TrimSpace(lines[i])
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			out = append(out, line)
		}
	}
	return out
}
