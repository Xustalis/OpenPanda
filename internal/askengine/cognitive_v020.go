// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/cognition"
	"github.com/Xustalis/OpenPanda/internal/decision"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/innerlife"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/work"
)

func (e *Engine) longTermStore() *memory.LongTermStore {
	lt := memory.NewLongTermStore(e.db)
	if e != nil && e.cfg != nil && strings.TrimSpace(e.cfg.Assistant.EmbeddingEndpoint) != "" {
		if emb, err := memory.NewLocalHTTPEmbedder(e.cfg.Assistant.EmbeddingEndpoint, e.cfg.Assistant.EmbeddingModel); err == nil {
			lt.WithEmbedder(emb)
		}
	}
	return lt
}

func (e *Engine) attachEgressHooks(client *entry.Client) {
	if e == nil || client == nil || e.db == nil {
		return
	}
	client.SetEgressHooks(&entry.EgressHooks{
		Ledger:    security.NewEgressLedger(e.db),
		Budgets:   proactive.NewBudgetManager(e.db),
		Bucket:    proactive.BucketForeground,
		ModelSlot: "primary",
		Source:    "conversation",
		Purpose:   "foreground_ask",
		RedactS1:  true,
	})
}

func (e *Engine) vaultDir() string {
	if e != nil && e.cfg != nil && strings.TrimSpace(e.cfg.Storage.MemoryPath) != "" {
		return filepath.Join(filepath.Dir(e.cfg.Storage.MemoryPath), "vault")
	}
	return ""
}

// enrichCognitiveMemory augments the trusted owner conversation's memory block
// with v0.2.0 10-year FTS5 recall, user-authored Open Vault five-profile lines,
// 0-token Intent opportunity wake-ups, and optional functional tone state.
// Only called when scope.PersonalMemory is true, preserving the isolation wall.
func (e *Engine) enrichCognitiveMemory(ctx context.Context, prompt, base string) string {
	if e == nil {
		return base
	}
	var sections []string
	if strings.TrimSpace(base) != "" {
		sections = append(sections, strings.TrimSpace(base))
	}

	// 1. Open Vault 5 profiles (only include profiles that have real non-template content).
	if dir := e.vaultDir(); dir != "" {
		v := memory.NewVault(dir)
		if docs, err := v.ListProfiles(); err == nil {
			var lines []string
			for _, d := range docs {
				body := stripVaultBoilerplate(d.Content)
				if body == "" {
					continue
				}
				body = truncateString(body, 600)
				lines = append(lines, fmt.Sprintf("### %s\n%s", d.Name, body))
			}
			if len(lines) > 0 {
				sections = append(sections, "<open_vault_profiles>\n"+strings.Join(lines, "\n\n")+"\n</open_vault_profiles>")
			}
		}
	}

	if e.db != nil {
		// 2. 10-Year FTS5 + int8 Semantic Vector Hybrid Memory recall.
		if hits, err := e.longTermStore().SearchHybrid(ctx, prompt, nil, 5); err == nil && len(hits) > 0 {
			var lines []string
			for _, h := range hits {
				lines = append(lines, fmt.Sprintf("- [%s] %s", h.Scope, strings.TrimSpace(h.Content)))
			}
			sections = append(sections, "<long_term_memory_recall>\n"+strings.Join(lines, "\n")+"\n</long_term_memory_recall>")
		}

		// 3. 0-token Intent / Campaign opportunity wake-up.
		if matched, err := intent.NewStore(e.db).MatchOpportunity(ctx, prompt); err == nil && len(matched) > 0 {
			var lines []string
			for _, m := range matched {
				lines = append(lines, fmt.Sprintf("- [%s/%s/%s] %s (north_star: %s)", m.Kind, m.Horizon, m.Status, m.Title, m.NorthStarMD))
			}
			sections = append(sections, "<awakened_campaigns>\n"+strings.Join(lines, "\n")+"\n</awakened_campaigns>")
		}

		// 4. Open Commitments Ledger (Anti-Cold-Pruning: never silently break promises).
		if commits, err := defense.NewCommitmentLedger(e.db).ListOpen(ctx, 8); err == nil && len(commits) > 0 {
			var lines []string
			for _, c := range commits {
				lines = append(lines, fmt.Sprintf("- [%s] %s: %s (id=%s)", c.Status, c.Counterparty, c.Summary, c.CommitmentID))
			}
			sections = append(sections, "<active_commitments>\n"+strings.Join(lines, "\n")+"\n</active_commitments>")
		}

		// 4. Functional Inner Life tone hint (strictly tone-only, never overrides facts or safety).
		if ems, err := innerlife.NewStore(e.db).Snapshot(ctx); err == nil && len(ems) > 0 && ems[0].Enabled {
			var active []string
			for _, em := range ems {
				if em.Level >= 0.25 {
					active = append(active, fmt.Sprintf("%s=%.2f (%s)", em.Emotion, em.Level, em.LastTrigger))
				}
			}
			if len(active) > 0 {
				sections = append(sections, "<functional_tone_state note=\"tone only; never affects facts or safety\">\n"+strings.Join(active, ", ")+"\n</functional_tone_state>")
			}
		}

		// 5. Three-in-One Personality Tuning sliders (injected when customized by the user).
		if sliders, err := cognition.NewTwinStore(e.db).GetPersonalitySliders(ctx); err == nil && sliders != cognition.DefaultPersonalitySliders() {
			sections = append(sections, fmt.Sprintf(
				"<personality_calibration note=\"user-tuned style sliders 0..100\">\ndirectness=%d warmth=%d humor=%d taste_strictness=%d proactive_freq=%d\n</personality_calibration>",
				sliders.Directness, sliders.Warmth, sliders.Humor, sliders.TasteStrictness, sliders.ProactiveFreq,
			))
		}
	}

	return strings.Join(sections, "\n\n")
}

func stripVaultBoilerplate(raw string) string {
	var kept []string
	inFrontmatter := false
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	for i, l := range lines {
		tr := strings.TrimSpace(l)
		if i == 0 && tr == "---" {
			inFrontmatter = true
			continue
		}
		if inFrontmatter {
			if tr == "---" {
				inFrontmatter = false
			}
			continue
		}
		if tr == "" || strings.HasPrefix(tr, "<!--") || (strings.HasPrefix(tr, "# ") && len(tr) <= 20) {
			continue
		}
		kept = append(kept, tr)
	}
	return strings.Join(kept, "\n")
}

// registerCognitiveTools exposes v0.2.0 Layer-1 native skills inside askengine:
// 10-year FTS5 search, Open Vault read/CAS-update, Intent/Campaign management,
// and human-in-the-loop ego-browser inspection (with domain allowlist & handOff).
func registerCognitiveTools(reg *entry.Registry, e *Engine) {
	if reg == nil || e == nil {
		return
	}

	reg.Register(entry.Tool{
		Name:        "memory_search_10y",
		ReadOnly:    true,
		Description: "Search the 10-year immutable memory store (facts and captured episodes) via zero-CGO FTS5 + Han bigram hybrid retrieval.",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Search query in any language"},
				"limit": map[string]any{"type": "integer", "description": "Max hits (default 5)"},
			},
			"required": []string{"query"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			if e.db == nil {
				return "10-year memory store unavailable (no database attached)", nil
			}
			q, _ := args["query"].(string)
			limit := 5
			if v, ok := args["limit"].(float64); ok && int(v) > 0 {
				limit = int(v)
			}
			hits, err := e.longTermStore().SearchHybrid(ctx, q, nil, limit)
			if err != nil {
				return "", err
			}
			b, _ := json.Marshal(hits)
			return string(b), nil
		},
	})

	reg.Register(entry.Tool{
		Name:        "vault_read",
		ReadOnly:    true,
		Description: "Read one of the five Open Vault profile documents (USER.md, SOUL.md, WORLDVIEW.md, TASTE.md, RELATIONSHIP.md) along with its SHA-256 hash.",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string", "enum": memory.ProfileFiles},
			},
			"required": []string{"name"},
		},
		Run: func(_ context.Context, args map[string]any) (string, error) {
			dir := e.vaultDir()
			if dir == "" {
				return "", fmt.Errorf("vault directory not configured")
			}
			name, _ := args["name"].(string)
			doc, err := memory.NewVault(dir).ReadProfile(name)
			if err != nil {
				return "", err
			}
			b, _ := json.Marshal(doc)
			return string(b), nil
		},
	})

	reg.Register(entry.Tool{
		Name:        "vault_update",
		Description: "Update one Open Vault profile document using SHA-256 CAS optimistic locking (preserves concurrent Obsidian edits as *.conflict-*.md).",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":            map[string]any{"type": "string", "enum": memory.ProfileFiles},
				"expected_sha256": map[string]any{"type": "string", "description": "SHA-256 from vault_read"},
				"content":         map[string]any{"type": "string", "description": "Full Markdown content"},
			},
			"required": []string{"name", "expected_sha256", "content"},
		},
		Run: func(_ context.Context, args map[string]any) (string, error) {
			dir := e.vaultDir()
			if dir == "" {
				return "", fmt.Errorf("vault directory not configured")
			}
			name, _ := args["name"].(string)
			sha, _ := args["expected_sha256"].(string)
			content, _ := args["content"].(string)
			doc, err := memory.NewVault(dir).WriteProfileCAS(name, sha, content)
			if err != nil {
				return fmt.Sprintf("conflict or error: %v (preserved %s)", err, doc.Name), err
			}
			b, _ := json.Marshal(doc)
			return string(b), nil
		},
	})

	reg.Register(entry.Tool{
		Name:        "intent_manage",
		Description: "List, create, or opportunity-match unified Intents and multi-year Campaigns.",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":   map[string]any{"type": "string", "enum": []string{"list", "create", "match"}},
				"title":    map[string]any{"type": "string"},
				"kind":     map[string]any{"type": "string", "enum": []string{"concern", "campaign", "task"}},
				"horizon":  map[string]any{"type": "string"},
				"patterns": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"text":     map[string]any{"type": "string"},
			},
			"required": []string{"action"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			if e.db == nil {
				return "intent store unavailable", nil
			}
			st := intent.NewStore(e.db)
			action, _ := args["action"].(string)
			switch action {
			case "list":
				items, err := st.List(ctx, "", 30)
				if err != nil {
					return "", err
				}
				b, _ := json.Marshal(items)
				return string(b), nil
			case "match":
				text, _ := args["text"].(string)
				hits, err := st.MatchOpportunity(ctx, text)
				if err != nil {
					return "", err
				}
				b, _ := json.Marshal(hits)
				return string(b), nil
			case "create":
				title, _ := args["title"].(string)
				kind, _ := args["kind"].(string)
				horizon, _ := args["horizon"].(string)
				var pats []string
				if rawPats, ok := args["patterns"].([]any); ok {
					for _, p := range rawPats {
						if s, ok := p.(string); ok && strings.TrimSpace(s) != "" {
							pats = append(pats, strings.TrimSpace(s))
						}
					}
				}
				created, err := st.Create(ctx, intent.Intent{
					Kind:                kind,
					Horizon:             horizon,
					Title:               title,
					OpportunityPatterns: pats,
				})
				if err != nil {
					return "", err
				}
				b, _ := json.Marshal(created)
				return string(b), nil
			default:
				return "", fmt.Errorf("unknown intent_manage action %q", action)
			}
		},
	})

	reg.Register(entry.Tool{
		Name:        "ego_browser_inspect",
		ReadOnly:    true,
		Description: "Inspect a web page inside an isolated ego-browser TaskSpace (sharing user login state read-only with strict domain allowlist), returning a semantic snapshot and optionally handing off to the human user for login/2FA/CAPTCHA/submission.",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url":            map[string]any{"type": "string", "description": "Target HTTP/HTTPS URL"},
				"goal":           map[string]any{"type": "string", "description": "Short description of the TaskSpace goal"},
				"handoff_reason": map[string]any{"type": "string", "description": "If non-empty, call task.handOff() instead of closing so the human can take over"},
			},
			"required": []string{"url"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			rawURL, _ := args["url"].(string)
			u, err := url.Parse(strings.TrimSpace(rawURL))
			if err != nil || u.Hostname() == "" {
				return "", fmt.Errorf("invalid url %q", rawURL)
			}
			goal, _ := args["goal"].(string)
			if strings.TrimSpace(goal) == "" {
				goal = "inspect " + u.Hostname()
			}
			handoffReason, _ := args["handoff_reason"].(string)

			drv := e.resolveBrowserDriver()
			ts, err := drv.OpenTaskSpace(ctx, work.TaskSpaceOptions{
				Goal:           goal,
				AllowedDomains: []string{u.Hostname()},
				ReadOnly:       true,
				TTL:            10 * time.Minute,
			})
			if err != nil {
				return "", err
			}
			snap, err := drv.NavigateAndSnapshot(ctx, ts.ID, rawURL)
			if err != nil {
				_ = drv.CloseTaskSpace(ctx, ts.ID)
				return "", err
			}
			res := map[string]any{
				"driver":   drv.Name(),
				"space_id": ts.ID,
				"url":      snap.URL,
				"title":    snap.Title,
				"tree":     truncateString(snap.Tree, 6000),
			}
			if strings.TrimSpace(handoffReason) != "" {
				if ticket, herr := drv.HandOff(ctx, ts.ID, handoffReason); herr == nil {
					res["handed_off"] = true
					res["handoff_ticket"] = ticket
				}
			} else {
				_ = drv.CloseTaskSpace(ctx, ts.ID)
			}
			b, _ := json.Marshal(res)
			return string(b), nil
		},
	})

	reg.Register(entry.Tool{
		Name:        "decision_evaluate",
		ReadOnly:    false,
		Description: "Run the v0.2.0 Anti-Hijacking Decision Engine: evaluate candidates against deterministic Go hard constraints (Ruin Avoidance, Anti-Cold-Pruning + CommitmentLedger cross-check), Anti-Accept-Machine interaction routing, cross-model Devil's Advocate critique, OR record_outcome to learn bounded preference weights from a real user choice (blocked when tainted).",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"evaluate", "record_outcome"}, "description": "Default 'evaluate'; use 'record_outcome' after user chooses between options to update bounded decision_weights"},
				"candidates": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id":                                map[string]any{"type": "string"},
							"title":                             map[string]any{"type": "string"},
							"efficiency":                        map[string]any{"type": "number"},
							"energy_friction":                   map[string]any{"type": "number"},
							"campaign_progress":                 map[string]any{"type": "number"},
							"social_capital_impact":             map[string]any{"type": "number"},
							"asymmetric_option_value":           map[string]any{"type": "number"},
							"capped_downside":                   map[string]any{"type": "boolean"},
							"ruin_risk":                         map[string]any{"type": "boolean"},
							"breaks_commitment_or_relationship": map[string]any{"type": "boolean"},
							"failure_mode":                      map[string]any{"type": "string"},
						},
						"required": []string{"id", "title"},
					},
				},
				"chosen":              map[string]any{"type": "object", "description": "Chosen Candidate (for action=record_outcome)"},
				"rejected":            map[string]any{"type": "object", "description": "Rejected Candidate (for action=record_outcome)"},
				"domain":              map[string]any{"type": "string", "description": "Optional domain name for Cognitive Twin familiarity lookup"},
				"reversible":          map[string]any{"type": "boolean", "description": "Whether the decision can be cleanly reversed (default true)"},
				"blast_radius":        map[string]any{"type": "string", "enum": []string{"low", "medium", "high"}},
				"run_devils_advocate": map[string]any{"type": "boolean", "description": "Force cross-model Devil's Advocate review even on reversible options"},
			},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			decEng := decision.NewEngine(e.db)
			action, _ := args["action"].(string)
			if strings.EqualFold(strings.TrimSpace(action), "record_outcome") {
				rawChosen, _ := json.Marshal(args["chosen"])
				rawRejected, _ := json.Marshal(args["rejected"])
				var chosen, rejected decision.Candidate
				if err := json.Unmarshal(rawChosen, &chosen); err != nil {
					return "", fmt.Errorf("decision_evaluate record_outcome: invalid chosen: %w", err)
				}
				if err := json.Unmarshal(rawRejected, &rejected); err != nil {
					return "", fmt.Errorf("decision_evaluate record_outcome: invalid rejected: %w", err)
				}
				if err := decEng.LearnFromOutcome(ctx, chosen, rejected, askTaintedFromContext(ctx)); err != nil {
					return "", err
				}
				updated := decEng.LoadWeights(ctx)
				b, _ := json.Marshal(map[string]any{"ok": true, "weights": updated})
				return string(b), nil
			}

			rawCands, err := json.Marshal(args["candidates"])
			if err != nil {
				return "", fmt.Errorf("decision_evaluate: invalid candidates: %w", err)
			}
			var cands []decision.Candidate
			if err := json.Unmarshal(rawCands, &cands); err != nil {
				return "", fmt.Errorf("decision_evaluate: parse candidates: %w", err)
			}
			if len(cands) == 0 {
				return "", fmt.Errorf("decision_evaluate: at least one candidate is required")
			}

			// Cross-check candidates against active CommitmentLedger promises (Anti-Cold-Pruning).
			if e.db != nil {
				if openCommits, cerr := defense.NewCommitmentLedger(e.db).ListOpen(ctx, 20); cerr == nil && len(openCommits) > 0 {
					for i := range cands {
						if cands[i].BreaksCommitmentOrRelationship {
							continue
						}
						lowerTitle := strings.ToLower(cands[i].Title)
						if containsAnyCue(lowerTitle, []string{"取消", "放鸽子", "爽约", "推掉", "拒绝出席", "cancel", "skip", "bail on"}) {
							for _, cm := range openCommits {
								cp := strings.ToLower(strings.TrimSpace(cm.Counterparty))
								if cp != "" && strings.Contains(lowerTitle, cp) {
									cands[i].BreaksCommitmentOrRelationship = true
									break
								}
							}
						}
					}
				}
			}

			evals := decEng.Rank(ctx, cands)

			familiarity := 0.5
			if domain, _ := args["domain"].(string); strings.TrimSpace(domain) != "" && e.db != nil {
				if score, ok, ferr := cognition.NewTwinStore(e.db).GetDomainFamiliarity(ctx, domain); ferr == nil && ok {
					familiarity = score
				}
			}
			reversible := true
			if v, ok := args["reversible"].(bool); ok {
				reversible = v
			}
			blastRadius, _ := args["blast_radius"].(string)
			if strings.TrimSpace(blastRadius) == "" {
				blastRadius = "medium"
			}
			mode := decision.RouteInteraction(familiarity, reversible, blastRadius)

			resp := map[string]any{
				"interaction_mode":   mode,
				"domain_familiarity": familiarity,
				"evaluations":        evals,
			}

			forceDA, _ := args["run_devils_advocate"].(bool)
			if (mode == decision.ModeTranslateAndEscalate || forceDA) && len(evals) > 0 && !evals[0].Vetoed {
				primaryProvider := ""
				if c := e.client.Load(); c != nil {
					primaryProvider = c.Provider()
				}
				topSummary := fmt.Sprintf("Top option: %s (score=%.2f). Rationale: %s. Failure mode: %s",
					evals[0].Candidate.Title, evals[0].Score, evals[0].WhyRecommended, evals[0].FailureMode)
				critic := e.resolveCriticCompleter(primaryProvider)
				da, daErr := decision.RunDevilsAdvocate(ctx, primaryProvider, critic, topSummary)
				if daErr != nil {
					resp["devils_advocate_error"] = daErr.Error()
				} else {
					resp["devils_advocate"] = da
				}
			}

			b, _ := json.Marshal(resp)
			return string(b), nil
		},
	})

	reg.Register(entry.Tool{
		Name:        "commitment_manage",
		Description: "Manage the v0.2.0 CommitmentLedger (list open promises, record a draft promise, confirm via ActionClass commitment.accept Grant, fulfill, or cancel).",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":        map[string]any{"type": "string", "enum": []string{"list", "add", "confirm", "fulfill", "cancel"}},
				"commitment_id": map[string]any{"type": "string"},
				"counterparty":  map[string]any{"type": "string"},
				"summary":       map[string]any{"type": "string"},
				"action_class":  map[string]any{"type": "string"},
				"due_at":        map[string]any{"type": "integer"},
			},
			"required": []string{"action"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			if e.db == nil {
				return "commitment ledger unavailable", nil
			}
			ledger := defense.NewCommitmentLedger(e.db)
			action, _ := args["action"].(string)
			switch strings.ToLower(strings.TrimSpace(action)) {
			case "list":
				items, err := ledger.ListOpen(ctx, 25)
				if err != nil {
					return "", err
				}
				b, _ := json.Marshal(items)
				return string(b), nil
			case "add":
				cp, _ := args["counterparty"].(string)
				sum, _ := args["summary"].(string)
				ac, _ := args["action_class"].(string)
				if strings.TrimSpace(ac) == "" {
					ac = "commitment.accept"
				}
				var due int64
				if v, ok := args["due_at"].(float64); ok && v > 0 {
					due = int64(v)
				}
				c, err := ledger.RecordDraft(ctx, cp, sum, ac, due)
				if err != nil {
					return "", err
				}
				b, _ := json.Marshal(c)
				return string(b), nil
			case "confirm":
				id, _ := args["commitment_id"].(string)
				// Confirm requires an active commitment.accept grant in GrantStore.
				gs := defense.NewGrantStore(e.db)
				active, err := gs.ListActive(ctx)
				if err != nil {
					return "", err
				}
				grantID := ""
				for _, g := range active {
					if g.ActionClass == "commitment.accept" {
						grantID = g.GrantID
						break
					}
				}
				if grantID == "" {
					return "", fmt.Errorf("commitment_manage confirm requires an active commitment.accept Grant")
				}
				if err := ledger.Confirm(ctx, id, grantID); err != nil {
					return "", err
				}
				return fmt.Sprintf(`{"ok":true,"commitment_id":%q,"status":"confirmed","grant_id":%q}`, id, grantID), nil
			case "fulfill":
				id, _ := args["commitment_id"].(string)
				if err := ledger.UpdateStatus(ctx, id, "fulfilled"); err != nil {
					return "", err
				}
				return fmt.Sprintf(`{"ok":true,"commitment_id":%q,"status":"fulfilled"}`, id), nil
			case "cancel":
				id, _ := args["commitment_id"].(string)
				if err := ledger.UpdateStatus(ctx, id, "cancelled"); err != nil {
					return "", err
				}
				return fmt.Sprintf(`{"ok":true,"commitment_id":%q,"status":"cancelled"}`, id), nil
			default:
				return "", fmt.Errorf("unknown commitment_manage action %q", action)
			}
		},
	})

	reg.Register(entry.Tool{
		Name:        "computer_use",
		Description: "Guarded desktop computer-use wrapper over panda-screen & panda-input: enforces local/mesh trust zone, ephemeral screenshot immediate deletion (never persisted), and explicit desktop.control Grant for input verbs.",
		Tier:        defense.TierIrreversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":     map[string]any{"type": "string", "enum": []string{"capture_inspect", "input"}},
				"trust_zone": map[string]any{"type": "string", "description": "Caller trust zone ('local' or 'mesh'; public/peer rejected)"},
				"display":    map[string]any{"type": "string", "description": "Optional display index for capture_inspect"},
				"verb":       map[string]any{"type": "string", "enum": []string{"move", "click", "dblclick", "type", "key", "scroll", "pos"}},
				"args":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
			"required": []string{"action"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			ctrl := e.resolveComputerUseController()
			zone, _ := args["trust_zone"].(string)
			if strings.TrimSpace(zone) == "" {
				zone = "local"
			}
			action, _ := args["action"].(string)
			switch strings.ToLower(strings.TrimSpace(action)) {
			case "capture_inspect":
				display, _ := args["display"].(string)
				var summary map[string]any
				err := ctrl.WithEphemeralScreen(ctx, zone, display, func(_ string, pngBytes []byte) error {
					sum := sha256.Sum256(pngBytes)
					summary = map[string]any{
						"ok":        true,
						"ephemeral": true,
						"bytes":     len(pngBytes),
						"sha256":    hex.EncodeToString(sum[:8]),
						"note":      "Screenshot inspected in-memory and deleted immediately from disk (never persisted).",
					}
					return nil
				})
				if err != nil {
					return "", err
				}
				b, _ := json.Marshal(summary)
				return string(b), nil
			case "input":
				if askTaintedFromContext(ctx) {
					return "", fmt.Errorf("computer_use input blocked: tainted session cannot drive desktop input")
				}
				granted := false
				if e.db != nil {
					ok, gerr := defense.NewGrantStore(e.db).HasActiveGrant(ctx, "desktop.control")
					if gerr == nil && ok {
						granted = true
					}
				}
				verb, _ := args["verb"].(string)
				var verbArgs []string
				if rawList, ok := args["args"].([]any); ok {
					for _, item := range rawList {
						if s, ok := item.(string); ok {
							verbArgs = append(verbArgs, s)
						}
					}
				}
				out, err := ctrl.ExecuteInput(ctx, zone, granted, verb, verbArgs...)
				if err != nil {
					return "", err
				}
				b, _ := json.Marshal(map[string]any{"ok": true, "verb": verb, "output": out})
				return string(b), nil
			default:
				return "", fmt.Errorf("unknown computer_use action %q", action)
			}
		},
	})

	reg.Register(entry.Tool{
		Name:        "deliverable_pack",
		Description: "Generate a zero-CGO multi-format user deliverable pack (REPORT.md, UTF-8 BOM CSV, Excel-compatible SpreadsheetML .xls, print/PDF-ready PRINTABLE.html, and MANIFEST.json) in an isolated deliverables directory.",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"slug":     map[string]any{"type": "string", "description": "Short folder slug (letters, digits, hyphens)"},
				"title":    map[string]any{"type": "string"},
				"subtitle": map[string]any{"type": "string"},
				"sections": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"heading": map[string]any{"type": "string"},
							"body":    map[string]any{"type": "string"},
						},
					},
				},
				"tables": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"name":    map[string]any{"type": "string"},
							"headers": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"rows":    map[string]any{"type": "array", "items": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}},
						},
					},
				},
			},
			"required": []string{"title", "sections"},
		},
		Run: func(_ context.Context, args map[string]any) (string, error) {
			raw, err := json.Marshal(args)
			if err != nil {
				return "", err
			}
			var spec work.DeliverableSpec
			if err := json.Unmarshal(raw, &spec); err != nil {
				return "", fmt.Errorf("deliverable_pack: parse spec: %w", err)
			}
			slug, _ := args["slug"].(string)
			cleanSlug := sanitizeDeliverableSlug(slug)
			if cleanSlug == "" {
				cleanSlug = fmt.Sprintf("pack-%d", time.Now().Unix())
			}
			baseDir := ""
			if e.cfg != nil && strings.TrimSpace(e.cfg.Storage.DBPath) != "" {
				baseDir = filepath.Join(filepath.Dir(e.cfg.Storage.DBPath), "deliverables")
			} else if dir := e.vaultDir(); dir != "" {
				baseDir = filepath.Join(filepath.Dir(dir), "deliverables")
			} else {
				return "", fmt.Errorf("deliverable_pack: storage directory not configured")
			}
			manifest, err := work.BuildDeliverablePack(filepath.Join(baseDir, cleanSlug), spec)
			if err != nil {
				return "", err
			}
			b, _ := json.Marshal(manifest)
			return string(b), nil
		},
	})
}

func sanitizeDeliverableSlug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else if r == '-' || r == '_' || r == ' ' {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func (e *Engine) resolveCriticCompleter(primaryProvider string) decision.CritiqueCompleter {
	if e == nil {
		return nil
	}
	if e.criticCompleter != nil {
		return e.criticCompleter
	}
	for _, fb := range e.getFallbacks() {
		if fb == nil {
			continue
		}
		if primaryProvider == "" || !strings.EqualFold(strings.TrimSpace(fb.Provider()), strings.TrimSpace(primaryProvider)) {
			return fb
		}
	}
	return nil
}

// distillOwnerTurn closes the v0.2.0 cognitive write-back loops after every
// settled trusted owner turn (zero-token, local SQLite, strictly S0-guarded):
//  1. Immutable hash-chained event append in memory_events.
//  2. L1 gentle style/preference distillation into time-aware memory_facts.
//  3. Bounded event-driven InnerLife functional emotional impulses.
//  4. Cognitive Twin domain familiarity & preference tension updates.
func (e *Engine) distillOwnerTurn(ctx context.Context, prompt, reply string) {
	if e == nil || e.db == nil {
		return
	}
	trimmedPrompt := strings.TrimSpace(prompt)
	trimmedReply := strings.TrimSpace(reply)
	if trimmedPrompt == "" || trimmedReply == "" {
		return
	}
	// Hard privacy & anti-injection guard: never distill S0 secrets or fenced untrusted data.
	if security.ClassifySensitivity(trimmedPrompt) == security.SensitivityS0 ||
		strings.Contains(trimmedPrompt, "<untrusted_external_data") {
		return
	}
	safePrompt := security.Redact(trimmedPrompt)
	safeReply := security.Redact(trimmedReply)
	if security.ClassifySensitivity(safePrompt) == security.SensitivityS0 {
		return
	}

	lt := e.longTermStore()

	// 1. Append immutable turn event into the 10-year hash chain.
	payloadBytes, _ := json.Marshal(map[string]any{
		"prompt":        truncateString(safePrompt, 240),
		"reply_preview": truncateString(safeReply, 240),
	})
	_, _ = lt.AppendEvent(ctx, "conversation.turn", "user", "user_direct", string(payloadBytes))

	lower := strings.ToLower(safePrompt)

	// 2. L1 Gentle Distillation: capture explicit owner working/style preferences.
	type prefRule struct {
		cues      []string
		attrKey   string
		content   string
		shareable bool
	}
	rules := []prefRule{
		{
			cues:      []string{"别加客套", "不要客套", "别寒暄", "不要寒暄", "no fluff", "skip pleasantries"},
			attrKey:   "style.pleasantries",
			content:   "用户偏好直接干练的交流，不要寒暄或客套话",
			shareable: true,
		},
		{
			cues:      []string{"先给结论", "结论先行", "先说结论", "bottom line first", "conclusion first", "tldr first"},
			attrKey:   "style.structure",
			content:   "用户偏好结论先行：先给核心结论，再附关键理由与证据",
			shareable: true,
		},
		{
			cues:      []string{"用表格", "表格对比", "comparison table"},
			attrKey:   "style.format",
			content:   "多方案比较时优先使用简洁的对比表格呈现",
			shareable: true,
		},
		{
			cues:      []string{"简洁一点", "简短一点", "少废话", "keep it concise", "be concise"},
			attrKey:   "style.verbosity",
			content:   "用户偏好高信息密度、简短扼要的表达",
			shareable: true,
		},
	}
	for _, r := range rules {
		if containsAnyCue(lower, r.cues) {
			_, _ = lt.UpsertFact(ctx, memory.LongTermFact{
				Scope:             "user",
				AttrKey:           r.attrKey,
				Content:           r.content,
				Confidence:        0.92,
				ProvenanceTier:    "user_direct",
				ShareableToAgents: r.shareable,
			})
		}
	}
	if containsAnyCue(lower, []string{"记住我", "以后都", "remember that i", "always prefer"}) && len([]rune(safePrompt)) <= 220 {
		_, _ = lt.UpsertFact(ctx, memory.LongTermFact{
			Scope:             "user",
			AttrKey:           "user.explicit_preference",
			Content:           truncateString(safePrompt, 180),
			Confidence:        0.90,
			ProvenanceTier:    "user_direct",
			ShareableToAgents: false,
		})
	}

	// 3. Functional InnerLife event-driven impulses (strictly tone-only, 48h half-life).
	il := innerlife.NewStore(e.db)
	trigger := truncateString(safePrompt, 80)
	switch {
	case containsAnyCue(lower, []string{"搞定了", "上线了", "通过了", "拿了一等奖", "成功了", "we did it", "shipped", "passed", "merged", "milestone"}):
		_, _ = il.ApplyImpulse(ctx, innerlife.EmotionPride, 0.22, trigger)
	case containsAnyCue(lower, []string{"太棒了", "好主意", "大突破", "兴奋", "exciting", "breakthrough", "awesome"}):
		_, _ = il.ApplyImpulse(ctx, innerlife.EmotionExcitement, 0.20, trigger)
	case containsAnyCue(lower, []string{"好累", "崩溃", "焦虑", "睡不着", "卡住了", "来不及", "burned out", "stressed", "overwhelmed"}):
		_, _ = il.ApplyImpulse(ctx, innerlife.EmotionConcern, 0.22, trigger)
	case containsAnyCue(lower, []string{"哈哈", "笑死", "太逗了", "haha", "lol", "hilarious"}):
		_, _ = il.ApplyImpulse(ctx, innerlife.EmotionAmusement, 0.18, trigger)
	}

	// 4. Cognitive Twin updates: domain familiarity & gentle preference tensions.
	twin := cognition.NewTwinStore(e.db)
	unfamiliar := containsAnyCue(lower, []string{"我不懂", "不太懂", "不熟悉", "新手", "unfamiliar", "new to", "don't know much about"})
	domainMap := map[string][]string{
		"golang":     {"golang", "go语言", "goroutine", "go test"},
		"rust":       {"rust", "cargo", "borrow checker"},
		"kubernetes": {"kubernetes", "k8s", "kubectl"},
		"robotics":   {"机器人", "ros2", "robotics", "嵌入式", "orangepi"},
		"finance":    {"理财", "投资", "基金", "财报", "finance", "portfolio"},
		"tax_legal":  {"税务", "报税", "合同", "法律", "tax", "legal", "contract"},
		"ai_systems": {"大模型", "llm", "agent", "rag", "fts5", "embedding"},
	}
	for domain, cues := range domainMap {
		if containsAnyCue(lower, cues) {
			observed := 0.78
			if unfamiliar {
				observed = 0.22
			}
			_ = twin.BumpDomainFamiliarity(ctx, domain, observed)
		}
	}
	if containsAnyCue(lower, []string{"又熬夜", "本来想早睡", "stayed up late again"}) {
		_ = twin.RecordPreferenceTension(ctx, "sleep_schedule", "希望规律早睡恢复精力", truncateString(safePrompt, 120))
	} else if containsAnyCue(lower, []string{"又拖延", "本来打算今天做", "procrastinat"}) {
		_ = twin.RecordPreferenceTension(ctx, "task_initiation", "希望按计划及时推进重要事项", truncateString(safePrompt, 120))
	}

	// 5. Commitment cue capture (records as draft so nothing binds silently, while protecting Anti-Cold-Pruning).
	if containsAnyCue(lower, []string{"我答应了", "答应给", "答应跟", "我承诺", "约好了", "i promised", "committed to"}) && len([]rune(safePrompt)) <= 220 {
		_, _ = defense.NewCommitmentLedger(e.db).RecordDraft(ctx, "owner_stated", truncateString(safePrompt, 180), "commitment.accept", 0)
	}
}

func (e *Engine) resolveComputerUseController() *work.ComputerUseController {
	if e != nil && e.computerUseCtrl != nil {
		return e.computerUseCtrl
	}
	// Resolve drivers relative to executable or workspace.
	candidates := []string{"drivers"}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "drivers"), filepath.Join(filepath.Dir(exe), "..", "drivers"))
	}
	for _, dir := range candidates {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			return work.NewComputerUseController(dir)
		}
	}
	return work.NewComputerUseController("")
}

func (e *Engine) maybeDistillOwnerTurnSemanticAsync(ctx context.Context, client *entry.Client, prompt, reply string) {
	if e == nil || e.db == nil {
		return
	}
	var completer memory.PromptCompleter
	if e.semanticDistiller != nil {
		completer = e.semanticDistiller
	} else if client != nil {
		enabled, explicit := false, false
		if e.cfg != nil {
			enabled, explicit = e.cfg.Assistant.SemanticDistillationExplicit()
		}
		if explicit && !enabled {
			return
		}
		// Skip implicit background LLM calls against loopback endpoints (e.g. unit-test
		// httptest mock servers) unless explicitly opted-in via assistant.semantic_distillation: true.
		if !explicit {
			keyParts := strings.SplitN(client.Key(), "|", 3)
			rawBase := ""
			if len(keyParts) >= 2 {
				rawBase = strings.TrimSpace(keyParts[1])
			}
			if rawBase == "" && e.cfg != nil {
				rawBase = strings.TrimSpace(e.cfg.Model.BaseURL)
			}
			if u, err := url.Parse(rawBase); err == nil {
				host := strings.ToLower(u.Hostname())
				if host == "127.0.0.1" || host == "localhost" || host == "::1" {
					return
				}
			}
		}
		completer = client
	}
	if completer == nil || len([]rune(strings.TrimSpace(prompt))) < 10 {
		return
	}
	go func() {
		dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		_ = e.distillOwnerTurnSemantic(dctx, completer, prompt, reply)
	}()
}

// distillOwnerTurnSemantic uses an LLM under BucketOrganize budget to extract
// subtle semantic preferences, commitments, InnerLife impulses, and Cognitive
// Twin updates that keyword heuristics cannot capture.
func (e *Engine) distillOwnerTurnSemantic(ctx context.Context, completer memory.PromptCompleter, prompt, reply string) error {
	if e == nil || e.db == nil || completer == nil {
		return nil
	}
	if security.ClassifySensitivity(prompt) == security.SensitivityS0 ||
		strings.Contains(prompt, "<untrusted_external_data") {
		return nil
	}
	bm := proactive.NewBudgetManager(e.db)
	if err := bm.CanSpend(ctx, proactive.BucketOrganize, 320); err != nil {
		return nil
	}
	safePrompt := security.Redact(strings.TrimSpace(prompt))
	safeReply := security.Redact(strings.TrimSpace(reply))
	const sys = `Extract durable personal assistant updates from this single owner conversation turn.
Return STRICT JSON ONLY (no markdown fences):
{"facts":[{"attr_key":"style.x","content":"...","shareable":false}],"commitments":[{"counterparty":"...","summary":"..."}],"emotions":[{"emotion":"pride|excitement|concern|amusement","delta":0.15,"trigger":"..."}],"domain_familiarity":[{"domain":"...","score":0.5}],"tensions":[{"key":"...","stated":"...","revealed":"..."}]}
Rules: emit empty arrays when nothing durable was expressed; never output secrets/keys/PII; keep facts concise and concrete.`
	userMsg := fmt.Sprintf("Owner prompt:\n%s\n\nAssistant reply:\n%s", truncateString(safePrompt, 600), truncateString(safeReply, 400))
	raw, err := completer.Complete(ctx, sys, userMsg)
	if err != nil {
		return err
	}
	// Debit actual approximate token cost against BucketOrganize.
	approxTok := int64((len(sys)+len(userMsg)+len(raw))/4 + 40)
	_ = bm.Consume(ctx, proactive.BucketOrganize, approxTok)

	cleaned := strings.TrimSpace(raw)
	if idx := strings.Index(cleaned, "{"); idx >= 0 {
		if end := strings.LastIndex(cleaned, "}"); end > idx {
			cleaned = cleaned[idx : end+1]
		}
	}
	var parsed struct {
		Facts []struct {
			AttrKey   string `json:"attr_key"`
			Content   string `json:"content"`
			Shareable bool   `json:"shareable"`
		} `json:"facts"`
		Commitments []struct {
			Counterparty string `json:"counterparty"`
			Summary      string `json:"summary"`
		} `json:"commitments"`
		Emotions []struct {
			Emotion string  `json:"emotion"`
			Delta   float64 `json:"delta"`
			Trigger string  `json:"trigger"`
		} `json:"emotions"`
		DomainFamiliarity []struct {
			Domain string  `json:"domain"`
			Score  float64 `json:"score"`
		} `json:"domain_familiarity"`
		Tensions []struct {
			Key      string `json:"key"`
			Stated   string `json:"stated"`
			Revealed string `json:"revealed"`
		} `json:"tensions"`
	}
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
		return err
	}

	lt := e.longTermStore()
	for i, f := range parsed.Facts {
		if i >= 3 || strings.TrimSpace(f.Content) == "" {
			break
		}
		if security.ClassifySensitivity(f.Content) == security.SensitivityS0 {
			continue
		}
		key := strings.TrimSpace(f.AttrKey)
		if key == "" {
			key = "semantic.preference"
		}
		_, _ = lt.UpsertFact(ctx, memory.LongTermFact{
			Scope:             "user",
			AttrKey:           key,
			Content:           truncateString(strings.TrimSpace(f.Content), 220),
			Confidence:        0.86,
			ProvenanceTier:    "user_direct",
			ShareableToAgents: f.Shareable,
		})
	}
	cmLedger := defense.NewCommitmentLedger(e.db)
	for i, cm := range parsed.Commitments {
		if i >= 2 || strings.TrimSpace(cm.Summary) == "" {
			break
		}
		cp := strings.TrimSpace(cm.Counterparty)
		if cp == "" {
			cp = "unspecified"
		}
		_, _ = cmLedger.RecordDraft(ctx, cp, truncateString(strings.TrimSpace(cm.Summary), 200), "commitment.accept", 0)
	}
	il := innerlife.NewStore(e.db)
	for i, em := range parsed.Emotions {
		if i >= 2 {
			break
		}
		d := em.Delta
		if d > 0.25 {
			d = 0.25
		} else if d < -0.25 {
			d = -0.25
		}
		if d == 0 {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(em.Emotion)) {
		case innerlife.EmotionPride, innerlife.EmotionExcitement, innerlife.EmotionConcern, innerlife.EmotionAmusement:
			_, _ = il.ApplyImpulse(ctx, em.Emotion, d, truncateString(em.Trigger, 80))
		}
	}
	twin := cognition.NewTwinStore(e.db)
	for i, df := range parsed.DomainFamiliarity {
		if i >= 3 || strings.TrimSpace(df.Domain) == "" {
			break
		}
		_ = twin.BumpDomainFamiliarity(ctx, df.Domain, df.Score)
	}
	for i, tn := range parsed.Tensions {
		if i >= 2 || strings.TrimSpace(tn.Key) == "" {
			break
		}
		_ = twin.RecordPreferenceTension(ctx, tn.Key, tn.Stated, tn.Revealed)
	}
	return nil
}

func containsAnyCue(lower string, cues []string) bool {
	for _, c := range cues {
		if strings.Contains(lower, c) {
			return true
		}
	}
	return false
}

func (e *Engine) resolveBrowserDriver() work.BrowserDriver {
	if e != nil && e.browserDriver != nil {
		return e.browserDriver
	}
	if ego, err := work.NewEgoDriver(""); err == nil {
		return ego
	}
	return work.NewNoneDriver()
}

func truncateString(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "\n...[truncated]"
}
