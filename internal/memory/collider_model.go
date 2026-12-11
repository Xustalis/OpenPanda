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

const colliderSystemPrompt = `You are OpenPanda's world-side background presence collider.
Your job is to inspect a small list of unresolved long-term questions (UNRESOLVED.md) alongside recent unfiltered fragments — strictly WITHOUT relying on user-profile personal preferences.
Silence is the default state (at least 65% of windows should remain silent).
Only set "silent": false when a fragment genuinely illuminates, challenges, or unlocks one of the unresolved questions with a concrete, non-obvious, cross-domain connection.
Every non-silent insight MUST include a counterexample and what happens if wrong.
Never invent facts, never flatter, and never propose autonomous external actions.

Respond with a single JSON object ONLY (no prose outside JSON):
{
  "silent": true,
  "unresolved_id": "",
  "trigger_fragment": "",
  "insight_md": "",
  "counterexample": "",
  "if_wrong_impact": "",
  "confidence": 0.0
}`

type colliderWireResponse struct {
	Silent          bool    `json:"silent"`
	UnresolvedID    string  `json:"unresolved_id"`
	TriggerFragment string  `json:"trigger_fragment"`
	InsightMD       string  `json:"insight_md"`
	Counterexample  string  `json:"counterexample"`
	IfWrongImpact   string  `json:"if_wrong_impact"`
	Confidence      float64 `json:"confidence"`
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
	if w.Silent || strings.TrimSpace(w.InsightMD) == "" {
		return CollisionResult{Silent: true, Confidence: w.Confidence}
	}
	if w.Confidence < 0 {
		w.Confidence = 0
	}
	if w.Confidence > 1 {
		w.Confidence = 1
	}
	return CollisionResult{
		Silent:          false,
		UnresolvedID:    strings.TrimSpace(w.UnresolvedID),
		TriggerFragment: strings.TrimSpace(w.TriggerFragment),
		InsightMD:       strings.TrimSpace(w.InsightMD),
		Counterexample:  strings.TrimSpace(w.Counterexample),
		IfWrongImpact:   strings.TrimSpace(w.IfWrongImpact),
		Confidence:      w.Confidence,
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
	args = append(args, since, maxLines)
	for _, k := range candidateKinds {
		args = append(args, k)
	}
	rows, err := db.Query(
		`SELECT payload_json FROM memory_events
		 WHERE created_at >= ? AND deleted_at = 0 AND kind IN (`+placeholders+`)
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
