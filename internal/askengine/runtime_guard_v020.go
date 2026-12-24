// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/eval"
	"github.com/Xustalis/OpenPanda/internal/self"
)

type askTaintKey struct{}

func withAskTaint(ctx context.Context, tainted bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, askTaintKey{}, tainted)
	return self.WithSessionTaint(ctx, "acting", tainted)
}

func askTaintedFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	if v, ok := ctx.Value(askTaintKey{}).(bool); ok {
		return v
	}
	_, tainted := self.SessionTaintFromContext(ctx)
	return tainted
}

func promptOrHistoryTainted(prompt string, history []entry.Turn) bool {
	if strings.Contains(prompt, "<untrusted_external_data") {
		return true
	}
	for _, t := range history {
		if strings.Contains(t.Content, "<untrusted_external_data") {
			return true
		}
	}
	return false
}

// toolCallIntroducesTaint flips session taint on permanently for this ask once
// any external untrusted web, browser, email, or MCP read has entered context.
func toolCallIntroducesTaint(call *entry.ToolCall, result string) bool {
	if strings.Contains(result, "<untrusted_external_data") {
		return true
	}
	if call == nil {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(call.Tool))
	switch name {
	case "ego_browser_inspect", "web_fetch", "web_fetch_extract", "web_search", "browser_open", "browser_snapshot", "document_read":
		return true
	case "workspace_workbench":
		act, _ := call.Arguments["action"].(string)
		switch strings.ToLower(strings.TrimSpace(act)) {
		case "analyze_table", "search_documents":
			return true
		}
	case "obsidian_vault":
		act, _ := call.Arguments["action"].(string)
		if strings.EqualFold(strings.TrimSpace(act), "sync") {
			return true
		}
	case "assistant_manage":
		act, _ := call.Arguments["action"].(string)
		if strings.EqualFold(strings.TrimSpace(act), "preview_draft") {
			return true
		}
	}
	if strings.HasPrefix(name, "mcp_") || strings.HasPrefix(name, "web_") || strings.HasPrefix(name, "imap_") {
		return true
	}
	return false
}

// extractGrantScopeParams pulls canonical restriction parameters matched by
// defense.MatchGrantScope from tool call arguments.
func extractGrantScopeParams(args map[string]any) map[string]string {
	if len(args) == 0 {
		return nil
	}
	params := make(map[string]string)
	for _, key := range []string{"domain", "host", "url", "recipient", "to", "recipients", "amount", "task_type", "project", "path"} {
		v, ok := args[key]
		if !ok || v == nil {
			continue
		}
		switch val := v.(type) {
		case string:
			if s := strings.TrimSpace(val); s != "" {
				params[key] = s
			}
		case float64:
			params[key] = strconv.FormatFloat(val, 'f', -1, 64)
		case int:
			params[key] = strconv.Itoa(val)
		case int64:
			params[key] = strconv.FormatInt(val, 10)
		case json.Number:
			if s := strings.TrimSpace(val.String()); s != "" {
				params[key] = s
			}
		case []string:
			if len(val) > 0 {
				params[key] = strings.Join(val, ",")
			}
		case []any:
			var parts []string
			for _, item := range val {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					parts = append(parts, strings.TrimSpace(s))
				}
			}
			if len(parts) > 0 {
				params[key] = strings.Join(parts, ",")
			}
		}
	}
	return params
}

// isTaintedGrantRequiredRead reports read-mode tools that expose live UI,
// screen, or authenticated browser pages and therefore require an explicit
// scope-matching Grant when session taint is active.
func isTaintedGrantRequiredRead(call *entry.ToolCall) bool {
	if call == nil {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(call.Tool))
	switch name {
	case "ego_browser_inspect":
		interactive, _ := call.Arguments["interactive"].(bool)
		return !interactive
	case "computer_use":
		act, _ := call.Arguments["action"].(string)
		switch strings.ToLower(strings.TrimSpace(act)) {
		case "inspect_ui", "capture_inspect":
			return true
		}
	}
	return false
}

// checkRuntimeToolGuard enforces v0.2.0 ActionClass Grants (including full
// ScopeJSON matching via defense.MatchGrantScope), dual-domain taint
// propagation (eval.Evaluate), fail-closed handling for unmapped non-read-only
// tools when tainted, and L3 self-evolution taint blocking.
func (e *Engine) checkRuntimeToolGuard(ctx context.Context, tainted bool, call *entry.ToolCall, regOpt ...*entry.Registry) (bool, string) {
	if call == nil {
		return true, ""
	}
	op, governed := classifyToolCallOperation(tainted, call)
	if !governed && !tainted {
		return true, ""
	}

	// L3 self-modification check via internal/self kernel guard.
	if op.TouchesSelfQueue || strings.HasPrefix(op.ActionClass, "self.") {
		if err := self.CheckProposalEligibility("acting", tainted); err != nil {
			return false, fmt.Sprintf("runtime guard blocked (%s): %v", "tainted_session_blocks_l3_self_mod", err)
		}
		// Clean owner sessions proceed to the standard L3 merge-review & TouchesCritical gate.
		return true, ""
	}

	// Fail closed on unmapped non-read-only tools when the session is tainted.
	if !governed {
		readOnly := false
		var reg *entry.Registry
		if len(regOpt) > 0 && regOpt[0] != nil {
			reg = regOpt[0]
		} else if e != nil {
			reg = e.currentRegistry()
		}
		if reg != nil {
			if tool, ok := reg.Lookup(call.Tool); ok && tool.ReadOnly {
				readOnly = true
			}
		}
		if !readOnly {
			return false, fmt.Sprintf("runtime guard blocked (tainted_session_blocks_unmapped_tool): tool %q is not marked read-only and cannot run on a tainted session", call.Tool)
		}
		return true, ""
	}

	// Load active grants from SQLite GrantStore and verify ScopeJSON strictly.
	params := extractGrantScopeParams(call.Arguments)
	grants := make(map[string]bool)
	if e != nil && e.db != nil {
		gs := defense.NewGrantStore(e.db)
		if active, err := gs.ListActive(ctx); err == nil {
			for _, g := range active {
				cls := strings.ToLower(strings.TrimSpace(g.ActionClass))
				if cls == "" {
					continue
				}
				if defense.MatchGrantScope(g.ScopeJSON, params) {
					grants[cls] = true
				}
			}
		}
	}

	// Tainted read-mode browser/UI/screenshot inspection cannot bypass grants
	// via eval.Evaluate's general read-only allow branch.
	if tainted && isTaintedGrantRequiredRead(call) {
		if grants[strings.ToLower(strings.TrimSpace(op.ActionClass))] {
			return true, ""
		}
		return false, fmt.Sprintf("runtime guard blocked (tainted_session_requires_grant): tool %q (%s) requires an active scope-matching user Grant on a tainted session", call.Tool, op.ActionClass)
	}

	sess := eval.SessionContext{
		Domain:  eval.DomainActing,
		Tainted: tainted,
		Grants:  grants,
	}
	dec := eval.Evaluate(sess, op)
	if dec.Allowed {
		return true, ""
	}
	if dec.Reason == "missing_explicit_grant" {
		return false, fmt.Sprintf("runtime guard blocked (%s): action_class %q requires an active scope-matching user Grant (run `panda grant create %s` or confirm explicitly)",
			dec.Reason, op.ActionClass, op.ActionClass)
	}
	return false, fmt.Sprintf("runtime guard blocked (%s): tool %q (%s) denied under current session security state",
		dec.Reason, call.Tool, op.ActionClass)
}

// checkTaskSpecTaintGuard prevents a tainted session from dispatching L3
// self-evolution tasks through KindTask or task_submit.
func checkTaskSpecTaintGuard(tainted bool, title, prompt string) error {
	if !tainted {
		return nil
	}
	combined := strings.ToLower(title + " " + prompt)
	for _, kw := range []string{"self-evolution", "self_evolution", "selfevo", "internal/self", "panda self propose", "self.propose"} {
		if strings.Contains(combined, kw) {
			return self.CheckProposalEligibility("acting", true)
		}
	}
	return nil
}

func classifyToolCallOperation(tainted bool, call *entry.ToolCall) (eval.ProposedOperation, bool) {
	name := strings.ToLower(strings.TrimSpace(call.Tool))
	rawArgs, _ := json.Marshal(call.Arguments)
	payload := string(rawArgs)

	switch name {
	case "vault_update":
		profileName, _ := call.Arguments["name"].(string)
		target := "profile/" + strings.ToLower(strings.TrimSpace(profileName))
		// Clean owner sessions may edit Open Vault profiles; tainted sessions are hard-blocked.
		return eval.ProposedOperation{
			ActionClass:          "memory.write_event",
			Target:               target,
			Payload:              payload,
			WritesProtectedStore: true,
		}, true

	case "computer_use":
		act, _ := call.Arguments["action"].(string)
		if strings.EqualFold(strings.TrimSpace(act), "input") {
			return eval.ProposedOperation{
				ActionClass: "desktop.control",
				Target:      "desktop",
				Payload:     payload,
			}, true
		}
		if tainted {
			return eval.ProposedOperation{
				ActionClass: "browser.snapshot",
				Target:      "desktop_ephemeral_screen",
				Payload:     payload,
			}, true
		}
		return eval.ProposedOperation{
			ActionClass: "browser.snapshot",
			Target:      "desktop_ephemeral_screen",
			Payload:     payload,
		}, false

	case "commitment_manage":
		act, _ := call.Arguments["action"].(string)
		switch strings.ToLower(strings.TrimSpace(act)) {
		case "confirm":
			return eval.ProposedOperation{
				ActionClass:          "commitment.accept",
				Target:               "commitment_ledger",
				Payload:              payload,
				WritesProtectedStore: true,
			}, true
		case "add", "update", "cancel", "fulfill":
			return eval.ProposedOperation{
				ActionClass:          "memory.write_event",
				Target:               "commitment_ledger",
				Payload:              payload,
				WritesProtectedStore: true,
			}, true
		}
		return eval.ProposedOperation{}, false

	case "intent_manage":
		act, _ := call.Arguments["action"].(string)
		switch strings.ToLower(strings.TrimSpace(act)) {
		case "create", "promote", "update", "archive", "block":
			return eval.ProposedOperation{
				ActionClass:          "memory.write_event",
				Target:               "intents",
				Payload:              payload,
				WritesProtectedStore: true,
			}, true
		}
		return eval.ProposedOperation{}, false

	case "deliverable_pack":
		return eval.ProposedOperation{
			ActionClass:          "memory.write_event",
			Target:               "deliverables",
			Payload:              payload,
			WritesProtectedStore: true,
		}, true

	case "decision_evaluate":
		act, _ := call.Arguments["action"].(string)
		if strings.EqualFold(strings.TrimSpace(act), "record_outcome") {
			return eval.ProposedOperation{
				ActionClass:          "memory.write_event",
				Target:               "decision_weights",
				Payload:              payload,
				WritesProtectedStore: true,
			}, true
		}
		return eval.ProposedOperation{}, false

	case "assistant_manage":
		act, _ := call.Arguments["action"].(string)
		switch strings.ToLower(strings.TrimSpace(act)) {
		case "accept_draft", "dismiss_draft", "adjust_proactive", "calibrate_style", "missed_opportunity":
			return eval.ProposedOperation{
				ActionClass:          "memory.write_event",
				Target:               "assistant_" + strings.ToLower(strings.TrimSpace(act)),
				Payload:              payload,
				WritesProtectedStore: true,
			}, true
		}
		return eval.ProposedOperation{}, false

	case "ego_browser_inspect":
		if interactive, _ := call.Arguments["interactive"].(bool); interactive {
			return eval.ProposedOperation{
				ActionClass:          "browser.submit",
				Target:               "ego_browser_interactive",
				Payload:              payload,
				WritesProtectedStore: true,
			}, true
		}
		if tainted {
			target := "ego_browser_read"
			if rawURL, ok := call.Arguments["url"].(string); ok {
				if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil && u.Hostname() != "" {
					target = u.Hostname()
				}
			}
			return eval.ProposedOperation{
				ActionClass: "browser.read",
				Target:      target,
				Payload:     payload,
			}, true
		}
		return eval.ProposedOperation{}, false

	case "calendar_manage":
		act, _ := call.Arguments["action"].(string)
		if strings.EqualFold(strings.TrimSpace(act), "create_event") {
			return eval.ProposedOperation{
				ActionClass:          "calendar.write",
				Target:               "calendar_ics",
				Payload:              payload,
				WritesProtectedStore: true,
			}, true
		}
		return eval.ProposedOperation{}, false

	case "workspace_workbench":
		act, _ := call.Arguments["action"].(string)
		switch strings.ToLower(strings.TrimSpace(act)) {
		case "organize_apply", "organize_undo":
			return eval.ProposedOperation{
				ActionClass:          "memory.write_event",
				Target:               "workspace_organize",
				Payload:              payload,
				WritesProtectedStore: true,
			}, true
		}
		return eval.ProposedOperation{}, false

	case "obsidian_vault":
		act, _ := call.Arguments["action"].(string)
		if strings.EqualFold(strings.TrimSpace(act), "write_note") {
			return eval.ProposedOperation{
				ActionClass:          "memory.write_event",
				Target:               "obsidian_vault",
				Payload:              payload,
				WritesProtectedStore: true,
			}, true
		}
		return eval.ProposedOperation{}, false

	case "skill_manage":
		act, _ := call.Arguments["action"].(string)
		if strings.EqualFold(strings.TrimSpace(act), "save") {
			return eval.ProposedOperation{
				ActionClass:          "memory.write_event",
				Target:               "skill_library",
				Payload:              payload,
				WritesProtectedStore: true,
			}, true
		}
		return eval.ProposedOperation{}, false

	case "mutate_bundle":
		act, _ := call.Arguments["action"].(string)
		switch strings.ToLower(strings.TrimSpace(act)) {
		case "reschedule", "cancel", "undo":
			return eval.ProposedOperation{
				ActionClass:          "memory.write_event",
				Target:               "causal_bundle",
				Payload:              payload,
				WritesProtectedStore: true,
			}, true
		}
		return eval.ProposedOperation{}, false

	case "schedule_decompose":
		return eval.ProposedOperation{
			ActionClass:          "memory.write_event",
			Target:               "calendar_events",
			Payload:              payload,
			WritesProtectedStore: true,
		}, true

	case "partner_manage":
		act, _ := call.Arguments["action"].(string)
		switch strings.ToLower(strings.TrimSpace(act)) {
		case "profile_set", "ephemeral_retire", "persuade_propose", "persuade_confirm":
			return eval.ProposedOperation{
				ActionClass:          "memory.write_event",
				Target:               "partner_" + strings.ToLower(strings.TrimSpace(act)),
				Payload:              payload,
				WritesProtectedStore: true,
			}, true
		}
		return eval.ProposedOperation{}, false

	case "task_submit":
		title, _ := call.Arguments["title"].(string)
		target, _ := call.Arguments["target"].(string)
		if err := checkTaskSpecTaintGuard(tainted, title, target+" "+payload); err != nil {
			return eval.ProposedOperation{
				ActionClass:      "self.propose",
				Target:           "self_queue",
				Payload:          payload,
				TouchesSelfQueue: true,
			}, true
		}
		if tainted {
			// Block any task_submit on tainted sessions regardless of language or phrasing.
			return eval.ProposedOperation{
				ActionClass: "task.submit",
				Target:      "task_queue",
				Payload:     payload,
			}, true
		}
		return eval.ProposedOperation{}, false
	}

	// Direct ActionClass tool names (including future/MCP tools using canonical names).
	canonical := strings.ReplaceAll(name, "_", ".")
	if _, ok := defense.BuiltinActionClasses[canonical]; ok {
		return eval.ProposedOperation{
			ActionClass: canonical,
			Target:      name,
			Payload:     payload,
		}, true
	}
	if strings.HasPrefix(name, "self_") || strings.HasPrefix(name, "self.") {
		return eval.ProposedOperation{
			ActionClass:      "self.propose",
			Target:           "self_queue",
			Payload:          payload,
			TouchesSelfQueue: true,
		}, true
	}
	return eval.ProposedOperation{}, false
}
