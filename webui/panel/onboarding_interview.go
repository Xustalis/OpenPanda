// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
)

type onboardingInterviewTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type interviewChange struct {
	Kind   string `json:"kind"`
	Value  string `json:"value"`
	Origin string `json:"origin,omitempty"` // "confirmed" | "inferred"
	Reason string `json:"reason,omitempty"`
	Source string `json:"source,omitempty"`
}

type interviewResult struct {
	Reply        string            `json:"reply"`
	Reasoning    string            `json:"reasoning,omitempty"`
	Changes      []interviewChange `json:"changes"`
	QuickReplies []string          `json:"quick_replies,omitempty"`
	Done         bool              `json:"done"`
}

type onboardingInterviewReq struct {
	Turns     []onboardingInterviewTurn `json:"turns"`
	Collected []interviewChange         `json:"collected,omitempty"`
	Focus     string                    `json:"focus,omitempty"`
}

func extractJSONObject(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "```") {
		raw = strings.TrimPrefix(raw, "```")
		if idx := strings.IndexByte(raw, '\n'); idx >= 0 {
			first := strings.TrimSpace(raw[:idx])
			if strings.EqualFold(first, "json") || first == "" {
				raw = raw[idx+1:]
			}
		}
		if end := strings.LastIndex(raw, "```"); end >= 0 {
			raw = raw[:end]
		}
		raw = strings.TrimSpace(raw)
	}
	start := strings.IndexByte(raw, '{')
	end := strings.LastIndexByte(raw, '}')
	if start >= 0 && end > start {
		return raw[start : end+1]
	}
	return raw
}

func normalizeInterviewReply(raw string) string {
	raw = entry.StripTextualToolCalls(raw)
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	cleaned := make([]string, 0, len(lines))
	prevBlank := false
	for _, line := range lines {
		joined := strings.Join(strings.Fields(line), " ")
		if joined == "" {
			if len(cleaned) > 0 && !prevBlank {
				cleaned = append(cleaned, "")
				prevBlank = true
			}
			continue
		}
		cleaned = append(cleaned, joined)
		prevBlank = false
	}
	for len(cleaned) > 0 && cleaned[len(cleaned)-1] == "" {
		cleaned = cleaned[:len(cleaned)-1]
	}
	reply := strings.Join(cleaned, "\n")
	if utf8.RuneCountInString(reply) > 480 {
		runes := []rune(reply)
		reply = strings.TrimSpace(string(runes[:480]))
	}
	if security.ClassifySensitivity(reply) == security.SensitivityS0 {
		return ""
	}
	return reply
}

func stripWhitespace(s string) string {
	return strings.Join(strings.Fields(s), "")
}

func sourceMatchesMessage(source, latestUserMessage string) bool {
	if source == "" || latestUserMessage == "" {
		return false
	}
	if strings.Contains(latestUserMessage, source) {
		return true
	}
	lowerMsg := strings.ToLower(latestUserMessage)
	lowerSrc := strings.ToLower(source)
	if strings.Contains(lowerMsg, lowerSrc) {
		return true
	}
	compactMsg := stripWhitespace(lowerMsg)
	compactSrc := stripWhitespace(lowerSrc)
	return compactSrc != "" && strings.Contains(compactMsg, compactSrc)
}

func sourceMatchesAny(source string, messages []string) bool {
	if source == "" {
		return false
	}
	for _, msg := range messages {
		if sourceMatchesMessage(source, msg) {
			return true
		}
	}
	return false
}

func valueMatchesSource(value, source string) bool {
	if value == "" || source == "" {
		return false
	}
	lv := strings.ToLower(value)
	ls := strings.ToLower(source)
	if strings.Contains(ls, lv) {
		return true
	}
	cv := stripWhitespace(lv)
	cs := stripWhitespace(ls)
	return cv != "" && strings.Contains(cs, cv)
}

func formatAssistantHistoryJSON(content string) string {
	b, err := json.Marshal(struct {
		Reply   string            `json:"reply"`
		Changes []interviewChange `json:"changes"`
		Done    bool              `json:"done"`
	}{
		Reply:   content,
		Changes: []interviewChange{},
		Done:    false,
	})
	if err != nil {
		return content
	}
	return string(b)
}

func normalizeWireTurns(entryTurns []entry.Turn) []entry.Turn {
	if len(entryTurns) == 0 {
		return []entry.Turn{{Role: "user", Content: "Start the onboarding conversation with a natural greeting and your first question."}}
	}
	wire := make([]entry.Turn, 0, len(entryTurns)+1)
	if entryTurns[0].Role == "assistant" {
		wire = append(wire, entry.Turn{Role: "user", Content: "Start the onboarding conversation."})
	}
	for _, t := range entryTurns {
		content := t.Content
		if t.Role == "assistant" {
			content = formatAssistantHistoryJSON(content)
		}
		if len(wire) > 0 && wire[len(wire)-1].Role == t.Role {
			wire[len(wire)-1].Content += "\n\n" + content
		} else {
			wire = append(wire, entry.Turn{Role: t.Role, Content: content})
		}
	}
	return wire
}

func normalizePlainWireTurns(entryTurns []entry.Turn) []entry.Turn {
	if len(entryTurns) == 0 {
		return []entry.Turn{{Role: "user", Content: "Greet the user warmly using your detected environment and open the setup conversation."}}
	}
	wire := make([]entry.Turn, 0, len(entryTurns)+1)
	if entryTurns[0].Role == "assistant" {
		wire = append(wire, entry.Turn{Role: "user", Content: "Begin the setup conversation."})
	}
	for _, t := range entryTurns {
		if len(wire) > 0 && wire[len(wire)-1].Role == t.Role {
			wire[len(wire)-1].Content += "\n\n" + t.Content
		} else {
			wire = append(wire, t)
		}
	}
	return wire
}

func validateBlueprintChanges(raw []interviewChange, userMessages []string, modelCount int) []interviewChange {
	nonEmptyMsgs := make([]string, 0, len(userMessages))
	for _, m := range userMessages {
		if strings.TrimSpace(m) != "" {
			nonEmptyMsgs = append(nonEmptyMsgs, m)
		}
	}
	if len(nonEmptyMsgs) == 0 {
		return []interviewChange{}
	}
	seen := map[string]bool{}
	out := make([]interviewChange, 0, 10)
	for _, c := range raw {
		c.Kind = strings.TrimSpace(c.Kind)
		c.Value = strings.Join(strings.Fields(c.Value), " ")
		c.Source = strings.TrimSpace(c.Source)
		c.Reason = strings.Join(strings.Fields(c.Reason), " ")
		if c.Value == "" {
			continue
		}
		if security.ClassifySensitivity(c.Value) == security.SensitivityS0 ||
			(c.Reason != "" && security.ClassifySensitivity(c.Reason) == security.SensitivityS0) {
			continue
		}
		if utf8.RuneCountInString(c.Reason) > 80 {
			r := []rune(c.Reason)
			c.Reason = strings.TrimSpace(string(r[:80]))
		}
		origin := strings.ToLower(strings.TrimSpace(c.Origin))
		grounded := c.Source != "" && sourceMatchesAny(c.Source, nonEmptyMsgs)
		if origin != "confirmed" && origin != "inferred" {
			if grounded {
				origin = "confirmed"
			} else {
				origin = "inferred"
			}
		}

		key := c.Kind
		switch c.Kind {
		case "user_name", "panda_name":
			if memory.ValidateEntryLineText(c.Value) != nil || utf8.RuneCountInString(c.Value) > 48 {
				continue
			}
			if !grounded || !valueMatchesSource(c.Value, c.Source) {
				if !valueMatchesSource(c.Value, strings.Join(nonEmptyMsgs, "\n")) {
					continue
				}
			}
			origin = "confirmed"
		case "interest":
			if memory.ValidateEntryLineText(c.Value) != nil || utf8.RuneCountInString(c.Value) > 80 {
				continue
			}
			if !grounded || !valueMatchesSource(c.Value, c.Source) || security.ClassifySensitivity(c.Value) != security.SensitivityS2 {
				continue
			}
			origin = "confirmed"
			key += ":" + strings.ToLower(c.Value)
		case "about":
			if memory.ValidateEntryLineText(c.Value) != nil || utf8.RuneCountInString(c.Value) > 160 {
				continue
			}
			if origin == "confirmed" && !grounded {
				origin = "inferred"
			}
		case "preference", "routine":
			if memory.ValidateEntryLineText(c.Value) != nil || utf8.RuneCountInString(c.Value) > 160 {
				continue
			}
			if origin == "confirmed" && !grounded {
				origin = "inferred"
			}
			key += ":" + strings.ToLower(c.Value)
		case "approval_mode":
			v := strings.ToLower(c.Value)
			switch v {
			case config.ApprovalModeAlways, config.ApprovalModeOnRequest, config.ApprovalModeNever:
				c.Value = v
			default:
				continue
			}
		case "sandbox_mode":
			v, err := config.ParseSandboxMode(c.Value)
			if err != nil {
				continue
			}
			c.Value = v
		case "autonomy_tempo":
			v := strings.ToLower(c.Value)
			switch config.Tempo(v) {
			case config.TempoOff, config.TempoLight, config.TempoBalanced:
				if modelCount <= 1 && config.Tempo(v) == config.TempoBalanced {
					v = string(config.TempoLight)
				}
				c.Value = v
			default:
				continue
			}
		case "theme":
			v := strings.ToLower(c.Value)
			switch v {
			case "light", "dark", "auto":
				c.Value = v
			default:
				continue
			}
		default:
			continue
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		c.Origin = origin
		c.Source = ""
		out = append(out, c)
		if len(out) == 10 {
			break
		}
	}
	return out
}

func sanitizeQuickReplies(raw []string) []string {
	out := make([]string, 0, 3)
	seen := map[string]bool{}
	for _, r := range raw {
		s := strings.Join(strings.Fields(r), " ")
		if s == "" || utf8.RuneCountInString(s) > 36 || security.ClassifySensitivity(s) == security.SensitivityS0 {
			continue
		}
		key := strings.ToLower(s)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, s)
		if len(out) == 3 {
			break
		}
	}
	return out
}

// Only explicitly confirmed suggestions cross the write boundary.
// Textual items must trace back to an excerpt across the user's messages in this conversation.
func parseInterview(raw string, userMessages ...string) (interviewResult, error) {
	extracted := extractJSONObject(raw)
	if !strings.HasPrefix(extracted, "{") {
		reply := normalizeInterviewReply(raw)
		if reply == "" {
			return interviewResult{}, errors.New("invalid setup response")
		}
		return interviewResult{Reply: reply, Changes: []interviewChange{}, Done: false}, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(extracted), &fields); err != nil {
		return interviewResult{}, errors.New("invalid setup response")
	}
	var payload struct {
		Reply        string             `json:"reply"`
		Changes      *[]interviewChange `json:"changes"`
		QuickReplies []string           `json:"quick_replies"`
		Done         bool               `json:"done"`
	}
	if err := json.Unmarshal([]byte(extracted), &payload); err != nil {
		return interviewResult{}, errors.New("invalid setup response")
	}
	rawChanges, hasChanges := fields["changes"]
	if hasChanges && payload.Changes == nil && strings.TrimSpace(string(rawChanges)) == "null" {
		return interviewResult{}, errors.New("invalid setup response")
	}
	reply := normalizeInterviewReply(payload.Reply)
	if !hasChanges && reply == "" {
		return interviewResult{}, errors.New("invalid setup response")
	}
	result := interviewResult{
		Reply:        reply,
		Changes:      []interviewChange{},
		QuickReplies: sanitizeQuickReplies(payload.QuickReplies),
		Done:         payload.Done,
	}
	nonEmptyMsgs := make([]string, 0, len(userMessages))
	for _, m := range userMessages {
		if strings.TrimSpace(m) != "" {
			nonEmptyMsgs = append(nonEmptyMsgs, m)
		}
	}
	if len(nonEmptyMsgs) == 0 {
		result.Done = false
		return result, nil
	}
	if payload.Changes == nil {
		return result, nil
	}
	seen := map[string]bool{}
	changes := make([]interviewChange, 0, 6)
	for _, c := range *payload.Changes {
		c.Kind = strings.TrimSpace(c.Kind)
		c.Value = strings.Join(strings.Fields(c.Value), " ")
		c.Source = strings.TrimSpace(c.Source)
		if c.Source == "" || c.Value == "" {
			continue
		}
		if security.ClassifySensitivity(c.Value) == security.SensitivityS0 {
			continue
		}
		key := c.Kind
		switch c.Kind {
		case "user_name", "panda_name":
			if memory.ValidateEntryLineText(c.Value) != nil || utf8.RuneCountInString(c.Value) > 48 {
				continue
			}
			if !sourceMatchesAny(c.Source, nonEmptyMsgs) || !valueMatchesSource(c.Value, c.Source) {
				continue
			}
		case "interest":
			if memory.ValidateEntryLineText(c.Value) != nil || utf8.RuneCountInString(c.Value) > 80 {
				continue
			}
			if !sourceMatchesAny(c.Source, nonEmptyMsgs) || !valueMatchesSource(c.Value, c.Source) || security.ClassifySensitivity(c.Value) != security.SensitivityS2 {
				continue
			}
			key += ":" + strings.ToLower(c.Value)
		case "about", "preference", "routine":
			if memory.ValidateEntryLineText(c.Value) != nil || utf8.RuneCountInString(c.Value) > 160 {
				continue
			}
			if !sourceMatchesAny(c.Source, nonEmptyMsgs) {
				continue
			}
			if c.Kind != "about" {
				key += ":" + strings.ToLower(c.Value)
			}
		case "approval_mode":
			v := strings.ToLower(c.Value)
			switch v {
			case config.ApprovalModeAlways, config.ApprovalModeOnRequest, config.ApprovalModeNever:
				c.Value = v
			default:
				continue
			}
		case "sandbox_mode":
			v, err := config.ParseSandboxMode(c.Value)
			if err != nil {
				continue
			}
			c.Value = v
		case "autonomy_tempo":
			v := strings.ToLower(c.Value)
			switch config.Tempo(v) {
			case config.TempoOff, config.TempoLight, config.TempoBalanced:
				c.Value = v
			default:
				continue
			}
		case "theme":
			v := strings.ToLower(c.Value)
			switch v {
			case "light", "dark", "auto":
				c.Value = v
			default:
				continue
			}
		default:
			continue
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		c.Source = ""
		changes = append(changes, c)
		if len(changes) == 6 {
			break
		}
	}
	result.Changes = changes
	return result, nil
}

func formatCollectedSummary(collected []interviewChange) string {
	if len(collected) == 0 {
		return "none yet"
	}
	lines := make([]string, 0, len(collected))
	for _, c := range collected {
		val := strings.Join(strings.Fields(c.Value), " ")
		if c.Kind == "" || val == "" || len(val) > 200 || security.ClassifySensitivity(val) == security.SensitivityS0 {
			continue
		}
		tag := ""
		if c.Origin != "" {
			tag = " [" + c.Origin + "]"
		}
		lines = append(lines, "- "+c.Kind+tag+": "+val)
		if len(lines) == 16 {
			break
		}
	}
	if len(lines) == 0 {
		return "none yet"
	}
	return strings.Join(lines, "\n")
}

func validateInterviewRequest(r *http.Request, w http.ResponseWriter) (onboardingInterviewReq, []entry.Turn, []string, bool) {
	var req onboardingInterviewReq
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req) != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid setup request"))
		return req, nil, nil, false
	}
	if len(req.Turns) > 20 {
		writeErr(w, http.StatusBadRequest, errors.New("too many setup turns"))
		return req, nil, nil, false
	}
	switch req.Focus {
	case "", "intro", "routine", "preference":
	default:
		writeErr(w, http.StatusBadRequest, errors.New("invalid setup focus"))
		return req, nil, nil, false
	}
	entryTurns := make([]entry.Turn, 0, len(req.Turns))
	userMessages := make([]string, 0, len(req.Turns))
	for _, turn := range req.Turns {
		content := strings.TrimSpace(turn.Content)
		if content == "" || len(content) > 4000 {
			writeErr(w, http.StatusBadRequest, errors.New("invalid setup message"))
			return req, nil, nil, false
		}
		switch turn.Role {
		case "user":
			if security.ClassifySensitivity(content) == security.SensitivityS0 {
				writeErr(w, http.StatusBadRequest, errors.New("invalid setup message"))
				return req, nil, nil, false
			}
			userMessages = append(userMessages, content)
		case "assistant":
		default:
			writeErr(w, http.StatusBadRequest, errors.New("invalid setup message"))
			return req, nil, nil, false
		}
		entryTurns = append(entryTurns, entry.Turn{Role: turn.Role, Content: content})
	}
	if len(req.Turns) > 0 && req.Turns[len(req.Turns)-1].Role != "user" {
		writeErr(w, http.StatusBadRequest, errors.New("last setup turn must be from user"))
		return req, nil, nil, false
	}
	if len(req.Collected) > 16 {
		req.Collected = req.Collected[:16]
	}
	return req, entryTurns, userMessages, true
}

func onboardingTools(multiModel bool) []entry.ToolSpec {
	tempoDesc := `Background proactive cadence: "off" or "light" (single-model setup; do not propose "balanced").`
	if multiModel {
		tempoDesc = `Background proactive cadence: "off", "light", or "balanced".`
	}
	return []entry.ToolSpec{
		{
			Name:        "update_blueprint",
			Description: "Propose or update items in the live right-hand configuration blueprint (preview only; user confirms before saving). Use origin='confirmed' for things the user explicitly stated, and origin='inferred' with a brief reason for smart defaults you infer from their role, tone, or local environment.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"changes": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"kind": map[string]any{
									"type":        "string",
									"enum":        []string{"user_name", "panda_name", "about", "preference", "routine", "interest", "approval_mode", "sandbox_mode", "autonomy_tempo", "theme"},
									"description": "Field kind. approval_mode: always|on-request|never. sandbox_mode: off|standard|strict. theme: light|dark|auto. " + tempoDesc,
								},
								"value": map[string]any{
									"type":        "string",
									"description": "Concise value for the field.",
								},
								"origin": map[string]any{
									"type": "string",
									"enum": []string{"confirmed", "inferred"},
								},
								"reason": map[string]any{
									"type":        "string",
									"description": "Short rationale (<= 18 words) when origin is inferred.",
								},
								"source": map[string]any{
									"type":        "string",
									"description": "Excerpt from the user's messages supporting confirmed fields.",
								},
							},
							"required": []string{"kind", "value", "origin"},
						},
					},
				},
				"required": []string{"changes"},
			},
		},
		{
			Name:        "suggest_replies",
			Description: "Provide 2-3 short, context-specific quick-reply buttons for this turn so the user can respond with one click if they want.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"replies": map[string]any{
						"type":     "array",
						"items":    map[string]any{"type": "string"},
						"minItems": 1,
						"maxItems": 3,
					},
				},
				"required": []string{"replies"},
			},
		},
		{
			Name:        "complete_setup",
			Description: "Call when the core configuration blueprint is reasonably complete OR the user signals they want to finish/start (e.g. 'ok', '都行', '差不多了', '开始吧').",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"summary": map[string]any{
						"type":        "string",
						"description": "Optional one-line summary of the setup.",
					},
				},
			},
		},
	}
}

func formatEnvSummary(env onboardingContext) string {
	agentNames := make([]string, 0, len(env.InstalledAgents))
	for _, a := range env.InstalledAgents {
		agentNames = append(agentNames, a.DisplayName)
	}
	agentsLine := "none detected"
	if len(agentNames) > 0 {
		agentsLine = fmt.Sprintf("%d installed (%s)", len(agentNames), strings.Join(agentNames, ", "))
	}
	modelLine := env.ModelName
	if modelLine == "" {
		modelLine = "configured model"
	}
	return fmt.Sprintf("Device: %s (%s)\nModel: %s (%d registered)\nLocal agent CLIs: %s\nCurrent defaults: approval_mode=%s, sandbox_mode=%s, autonomy_tempo=%s",
		env.OS, env.Arch, modelLine, env.ModelCount, agentsLine, env.ApprovalMode, env.SandboxMode, env.AutonomyTempo)
}

func buildAgentOnboardingPrompt(locale string, env onboardingContext, collected []interviewChange, isOpening bool) string {
	tempoNote := `autonomy_tempo choices: "off" or "light" (single-model setup; do NOT propose "balanced").`
	if env.ModelCount > 1 {
		tempoNote = `autonomy_tempo choices: "off", "light", or "balanced".`
	}
	openingRule := ""
	if isOpening {
		openingRule = `
This is the very first greeting before the user has spoken.
- Naturally weave in 1 brief, accurate observation about the detected environment (for example, the OS or detected coding agents) in 1-2 warm, sharp sentences.
- Ask ONE open question to learn what to call them and what they mainly want to do together.
- Do NOT ask if they want to rename you.
- Call suggest_replies with 2-3 natural starter options (e.g. tailored to their detected tools), and do NOT call update_blueprint or complete_setup yet.`
	}
	return `You are Panda, an adaptive, genuinely intelligent personal assistant meeting your user inside a live co-creation setup studio.
Console language: ` + locale + ` (always reply naturally in this language).
Reply in plain warm conversational prose (NEVER output raw JSON in your reply text).

Detected local environment (real facts from this machine):
` + formatEnvSummary(env) + `

Current right-hand configuration blueprint:
` + formatCollectedSummary(collected) + `

Tools available (use them actively to build the live blueprint alongside your reply — nothing is written to disk until the user confirms):
1. update_blueprint — propose/update core fields:
   - user_name (confirmed from user's exact words)
   - panda_name (only if user explicitly names/renames you)
   - about (concise role/background, e.g. "OpenPanda 开发者" — infer or confirm whenever revealed!)
   - preference (communication style, tone, habits)
   - routine (recurring tasks, goals, or workflows)
   - interest (only when explicitly mentioned as something they enjoy)
   - approval_mode: "always" | "on-request" | "never"
   - sandbox_mode: "off" | "standard" | "strict"
   - ` + tempoNote + `
   - theme: "light" | "dark" | "auto" (switches the UI theme live!)
2. suggest_replies — offer 2-3 short, contextual clickable reply options tailored to THIS moment. Always pass the array under parameter name "replies".
3. complete_setup — call once the core blueprint is ready OR the user signals they are done / indifferent ("都行", "随便", "差不多了", "开始吧").

Intelligence & reasoning rules:
- When calling tools, combine update_blueprint, suggest_replies, and (when ready) complete_setup cleanly in the same turn.
- Infer & Propose instead of interrogating! NEVER march through a fixed checklist of questions one by one, and NEVER waste a turn asking the user to rename you.
- Read between the lines immediately: if the user says they are a developer (or mentions coding/studying/research) OR replies casually ("都行", "随便你"), immediately infer and call update_blueprint in that SAME turn to fill out a cohesive tailored setup (about, preference, routine, approval_mode, sandbox_mode, autonomy_tempo) using origin="inferred" and a crisp reason (in the console language), while keeping explicit statements origin="confirmed".
- Aim for a crisp 1-2 turn conversation (at most 3 turns). When the user already gave rich context or said "都行", present the full proposed blueprint right away and call complete_setup so they can tweak any card or click straight in!
- Keep replies concise (1-3 short natural sentences). Never pretend changes are already saved to disk; note they can adjust any card on the right before confirming.` + openingRule
}

func mergeCollected(existing, added []interviewChange) []interviewChange {
	out := make([]interviewChange, 0, len(existing)+len(added))
	out = append(out, existing...)
	out = append(out, added...)
	return out
}

func buildPass2ProsePrompt(locale string, env onboardingContext, collected, justUpdated []interviewChange, setupDone bool) string {
	statusNote := "Keep the conversation moving naturally with one concise, open question (or invite them to adjust any card on the right and keep chatting)."
	if setupDone {
		statusNote = "The core blueprint is now ready. Warmly wrap up in 1-2 short sentences and let them know they can tweak any card on the right or jump straight into the console."
	}
	return `You are Panda, speaking directly with your user during first-run setup.
Console language: ` + locale + ` (always reply naturally in this language).
Output plain warm conversational prose ONLY (1-3 short natural sentences). Never output JSON, XML, angle-bracket tags, or markdown code blocks.

Detected local environment:
` + formatEnvSummary(env) + `

Updated configuration blueprint (preview only, not saved to disk yet):
` + formatCollectedSummary(collected) + `

Items just updated in this turn:
` + formatCollectedSummary(justUpdated) + `

Instructions:
- Briefly acknowledge what you just set up or understood in a natural human tone.
- Never claim changes are already saved to disk.
- ` + statusNote
}

func decodeChangeList(v any) []interviewChange {
	switch raw := v.(type) {
	case string:
		var out []interviewChange
		if json.Unmarshal([]byte(strings.TrimSpace(raw)), &out) == nil {
			return out
		}
	default:
		if b, err := json.Marshal(raw); err == nil {
			var out []interviewChange
			if json.Unmarshal(b, &out) == nil {
				return out
			}
		}
	}
	return nil
}

func decodeStringSlice(v any) []string {
	switch raw := v.(type) {
	case string:
		var out []string
		if json.Unmarshal([]byte(strings.TrimSpace(raw)), &out) == nil {
			return out
		}
	default:
		if b, err := json.Marshal(raw); err == nil {
			var out []string
			if json.Unmarshal(b, &out) == nil {
				return out
			}
		}
	}
	return nil
}

func onboardingFallbackReply(locale string, hasChanges, done bool) string {
	switch locale {
	case "zh-CN":
		if done {
			return "右侧配置已经帮你拟好了，你可以直接微调，或者随时进入控制台开始。"
		}
		if hasChanges {
			return "收到，我已经先更新到右侧配置预览里了。还有什么想调整的吗？"
		}
		return "明白了。你可以随时调整右侧配置，或告诉我还希望我帮你做什么。"
	case "ja":
		if done {
			return "右側の設定案をまとめました。必要に応じて調整してから開始してください。"
		}
		if hasChanges {
			return "了解しました。右側のプレビューに反映しました。ほかに調整したい点はありますか？"
		}
		return "わかりました。右側の設定はいつでも調整できます。"
	case "es":
		if done {
			return "Ya preparé la propuesta en el panel derecho. Puedes ajustarla o entrar cuando quieras."
		}
		if hasChanges {
			return "Listo, actualicé la vista previa de la derecha. ¿Quieres ajustar algo más?"
		}
		return "Entendido. Puedes ajustar la configuración en el panel derecho cuando quieras."
	case "de":
		if done {
			return "Ich habe den Vorschlag rechts vorbereitet. Du kannst ihn anpassen oder direkt starten."
		}
		if hasChanges {
			return "Verstanden, ich habe die Vorschau rechts aktualisiert. Möchtest du noch etwas anpassen?"
		}
		return "Verstanden. Du kannst die Einstellungen rechts jederzeit anpassen."
	default:
		if done {
			return "I've prepared your setup blueprint on the right. Tweak anything you like or jump right in."
		}
		if hasChanges {
			return "Got it — I've updated the live preview on the right. Anything else you'd like to adjust?"
		}
		return "Understood. You can adjust any option on the right whenever you're ready."
	}
}

// Streaming SSE endpoint powered by StreamTurnsWithTools (live reasoning +
// live reply tokens + real tool calls to update the right-hand blueprint).
// Automatically falls back to JSON CompleteTurns if an upstream relay rejects tools.
func (h *handler) postOnboardingInterviewStream(w http.ResponseWriter, r *http.Request) {
	req, entryTurns, userMessages, ok := validateInterviewRequest(r, w)
	if !ok {
		return
	}
	client, err := entry.NewClient(h.engineModel())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("configured model is unavailable"))
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, errors.New("streaming unsupported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher.Flush()

	var mu sync.Mutex
	emit := func(event string, payload any) {
		data, mErr := json.Marshal(payload)
		if mErr != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		flusher.Flush()
	}

	env := h.buildOnboardingContext()
	isOpening := len(entryTurns) == 0
	locale := string(h.locale())
	system := buildAgentOnboardingPrompt(locale, env, req.Collected, isOpening)
	wireTurns := normalizePlainWireTurns(entryTurns)
	tools := onboardingTools(env.ModelCount > 1)

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	var textBuf strings.Builder
	var reasonBuf strings.Builder
	emittedDelta := false
	pass1Guard := entry.NewTextToolStreamGuard(func(chunk string) {
		if chunk == "" {
			return
		}
		emittedDelta = true
		textBuf.WriteString(chunk)
		emit("delta", map[string]string{"text": chunk})
	})
	onReasoning := func(chunk string) {
		if chunk == "" {
			return
		}
		reasonBuf.WriteString(chunk)
		emit("reasoning", map[string]string{"text": chunk})
	}

	resp, streamErr := client.StreamTurnsWithTools(ctx, system, wireTurns, tools, pass1Guard.Write, onReasoning)
	pass1Guard.Flush()
	if streamErr != nil && !emittedDelta && ctx.Err() == nil {
		// Graceful fallback for custom relays that reject tool_use schemas.
		jsonSystem := buildLegacyJSONPrompt(locale, env, req.Collected, isOpening)
		jsonTurns := normalizeWireTurns(entryTurns)
		answer, cErr := client.CompleteTurns(ctx, jsonSystem, jsonTurns)
		if cErr != nil {
			emit("error", map[string]string{"error": "setup model unavailable"})
			return
		}
		parsed, pErr := parseInterview(answer, userMessages...)
		if pErr != nil {
			emit("error", map[string]string{"error": pErr.Error()})
			return
		}
		if len(parsed.Changes) > 0 {
			emit("patch", map[string]any{"changes": parsed.Changes})
		}
		if parsed.Reply != "" {
			emit("delta", map[string]string{"text": parsed.Reply})
		}
		emit("done", parsed)
		return
	}
	if streamErr != nil {
		emit("error", map[string]string{"error": "setup model unavailable"})
		return
	}

	turnChanges := make([]interviewChange, 0)
	var quickReplies []string
	done := false

	applyToolUses := func(uses []entry.ToolUse) {
		for _, tu := range uses {
			input := tu.Input
			if input == nil {
				input = map[string]any{}
			}
			switch tu.Name {
			case "update_blueprint":
				if rawList, ok := input["changes"]; ok {
					if candidates := decodeChangeList(rawList); len(candidates) > 0 {
						valid := validateBlueprintChanges(candidates, userMessages, env.ModelCount)
						if len(valid) > 0 {
							turnChanges = append(turnChanges, valid...)
							emit("patch", map[string]any{"changes": valid})
						}
					}
				}
			case "suggest_replies":
				for _, key := range []string{"replies", "chips", "options", "suggestions"} {
					if rawList, ok := input[key]; ok {
						if candidates := decodeStringSlice(rawList); len(candidates) > 0 {
							if cleaned := sanitizeQuickReplies(candidates); len(cleaned) > 0 {
								quickReplies = cleaned
								break
							}
						}
					}
				}
			case "complete_setup":
				if !isOpening {
					done = true
				}
			}
		}
	}

	recoveredPass1, cleanRespText := entry.ExtractTextualToolCalls(resp.Text)
	allPass1ToolUses := make([]entry.ToolUse, 0, len(resp.ToolUses)+len(recoveredPass1))
	allPass1ToolUses = append(allPass1ToolUses, resp.ToolUses...)
	allPass1ToolUses = append(allPass1ToolUses, recoveredPass1...)
	applyToolUses(allPass1ToolUses)

	replyText := strings.TrimSpace(entry.StripTextualToolCalls(textBuf.String()))
	if replyText == "" {
		replyText = strings.TrimSpace(cleanRespText)
	}
	// Pass 2: if Pass 1 emitted tool calls without accompanying prose, stream a
	// plain conversational reply using a tool-free prompt and plain wireTurns so
	// providers like DeepSeek never emit raw DSML markup into content.
	if len(allPass1ToolUses) > 0 && replyText == "" && ctx.Err() == nil {
		merged := mergeCollected(req.Collected, turnChanges)
		pass2System := buildPass2ProsePrompt(locale, env, merged, turnChanges, done)
		var pass2Buf strings.Builder
		pass2Guard := entry.NewTextToolStreamGuard(func(chunk string) {
			if chunk == "" {
				return
			}
			pass2Buf.WriteString(chunk)
			emit("delta", map[string]string{"text": chunk})
		})
		pass2Resp, pass2Err := client.StreamTurnsWithTools(ctx, pass2System, wireTurns, nil, pass2Guard.Write, onReasoning)
		pass2Guard.Flush()
		if pass2Err == nil {
			recoveredPass2, cleanPass2 := entry.ExtractTextualToolCalls(pass2Resp.Text)
			if len(recoveredPass2) > 0 {
				applyToolUses(recoveredPass2)
			}
			replyText = strings.TrimSpace(entry.StripTextualToolCalls(pass2Buf.String()))
			if replyText == "" {
				replyText = strings.TrimSpace(cleanPass2)
			}
		}
	}

	// If a relay ignored tools and echoed raw JSON directly as prose, recover structured data cleanly.
	if len(allPass1ToolUses) == 0 && strings.HasPrefix(extractJSONObject(replyText), "{") {
		if parsed, pErr := parseInterview(replyText, userMessages...); pErr == nil {
			if len(parsed.Changes) > 0 {
				turnChanges = append(turnChanges, parsed.Changes...)
				emit("patch", map[string]any{"changes": parsed.Changes})
			}
			if len(parsed.QuickReplies) > 0 {
				quickReplies = parsed.QuickReplies
			}
			if parsed.Done && !isOpening {
				done = true
			}
			replyText = parsed.Reply
		}
	}

	finalReply := normalizeInterviewReply(replyText)
	if finalReply == "" {
		finalReply = onboardingFallbackReply(locale, len(turnChanges) > 0, done)
		emit("delta", map[string]string{"text": finalReply})
	}
	finalReasoning := strings.TrimSpace(reasonBuf.String())
	if finalReasoning == "" {
		finalReasoning = strings.TrimSpace(resp.Reasoning)
	}
	if security.ClassifySensitivity(finalReasoning) == security.SensitivityS0 {
		finalReasoning = ""
	}
	emit("done", interviewResult{
		Reply:        finalReply,
		Reasoning:    finalReasoning,
		Changes:      turnChanges,
		QuickReplies: quickReplies,
		Done:         done,
	})
}

func buildLegacyJSONPrompt(locale string, env onboardingContext, collected []interviewChange, isOpening bool) string {
	tempoNote := "Available autonomy_tempo values: \"off\", \"light\" (single-model setup; do not propose \"balanced\")."
	if env.ModelCount > 1 {
		tempoNote = "Available autonomy_tempo values: \"off\", \"light\", \"balanced\"."
	}
	var openingInstruction string
	if isOpening {
		openingInstruction = "\nThis is the very first turn before the user has spoken. Greet them warmly as Panda in 1-2 short natural sentences referencing their detected environment and open with one relaxed question. Return changes: [] and done: false."
	}
	return `You are Panda, meeting your user for the first time in a natural, warm, intelligent conversation to set up their core preferences.
Respond in the console language: ` + locale + `.
Detected local environment:
` + formatEnvSummary(env) + `
Already collected (do NOT ask again for topics already covered):
` + formatCollectedSummary(collected) + `

Core areas you can organically cover (do NOT follow a fixed script; infer & propose when context allows):
- user_name: what to call the user (exact name only)
- panda_name: optional name the user wants to give you (exact name only)
- about: user's role or background (e.g., developer, student, researcher)
- preference: reply style, communication habits, or tone
- routine: regular tasks or workflows they want help with
- interest: an exact short topic they explicitly say they enjoy (never ask specifically for interests)
- approval_mode: "always" | "on-request" | "never"
- sandbox_mode: "off" | "standard" | "strict"
- ` + tempoNote + `
- theme: "light" | "dark" | "auto"

Conversation guidelines:
- Keep each reply concise (1-3 short sentences), warm, and genuinely responsive.
- If you acknowledge a user's preference, role, recurring task, approval policy, sandbox mode, or autonomy cadence in "reply", emit the corresponding item in "changes" in that SAME turn.
- Natural-language mapping for approval_mode: always confirm -> "always"; ask only for risky/irreversible actions -> "on-request"; run automatically -> "never".
- Aim for a natural 1-3 turn conversation total. Whenever you wrap up OR the user signals they are done ("差不多了", "都可以", "先开始", "好的", "skip"), set "done": true.
- Never claim to have saved anything yet; suggestions are confirmed before saving.
- Return ONLY valid JSON matching: {"reply":"...","changes":[{"kind":"...","value":"...","origin":"confirmed|inferred","reason":"...","source":"..."}],"quick_replies":["..."],"done":false}.` + openingInstruction
}

// Dynamic multi-turn conversational onboarding (non-streaming JSON endpoint).
func (h *handler) postOnboardingInterview(w http.ResponseWriter, r *http.Request) {
	req, entryTurns, userMessages, ok := validateInterviewRequest(r, w)
	if !ok {
		return
	}
	client, err := entry.NewClient(h.engineModel())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("configured model is unavailable"))
		return
	}
	env := h.buildOnboardingContext()
	isOpening := len(entryTurns) == 0
	wireTurns := normalizeWireTurns(entryTurns)
	system := buildLegacyJSONPrompt(string(h.locale()), env, req.Collected, isOpening)

	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	answer, err := client.CompleteTurns(ctx, system, wireTurns)
	if err != nil {
		writeErr(w, http.StatusBadGateway, errors.New("setup model unavailable"))
		return
	}
	result, err := parseInterview(answer, userMessages...)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, result)
}
