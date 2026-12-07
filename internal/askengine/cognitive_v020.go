// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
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
		// 2. 10-Year FTS5 Hybrid Memory recall.
		if hits, err := memory.NewLongTermStore(e.db).SearchHybrid(ctx, prompt, nil, 5); err == nil && len(hits) > 0 {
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
			hits, err := memory.NewLongTermStore(e.db).SearchHybrid(ctx, q, nil, limit)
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
		ReadOnly:    true,
		Description: "Run the v0.2.0 Anti-Hijacking Decision Engine: deterministic Go hard constraints (Ruin Avoidance & Anti-Cold-Pruning), bounded user preference weights, Anti-Accept-Machine interaction routing, and cross-model Devil's Advocate critique for high-impact/irreversible decisions.",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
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
				"domain":              map[string]any{"type": "string", "description": "Optional domain name for Cognitive Twin familiarity lookup"},
				"reversible":          map[string]any{"type": "boolean", "description": "Whether the decision can be cleanly reversed (default true)"},
				"blast_radius":        map[string]any{"type": "string", "enum": []string{"low", "medium", "high"}},
				"run_devils_advocate": map[string]any{"type": "boolean", "description": "Force cross-model Devil's Advocate review even on reversible options"},
			},
			"required": []string{"candidates"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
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

			decEng := decision.NewEngine(e.db)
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

	lt := memory.NewLongTermStore(e.db)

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
