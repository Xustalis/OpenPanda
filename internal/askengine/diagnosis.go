// SPDX-License-Identifier: AGPL-3.0-or-later
package askengine

import (
	"context"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/agents"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/i18n"
)

func diagnosisAgent(prompt string) string {
	s := strings.ToLower(prompt)
	if refersToRepository(s) || hasAnyPhrase(s, ".go", ".py", "修复", "修改", "and fix", "implement") || (!hasAnyPhrase(s, "无法启动", "启动失败", "用不了", "无法运行", "诊断", "won't start", "not working", "cannot start", "failed to start", "diagnose", "不起来", "no_adapter", "起動でき", "no arranca", "startet nicht") && !(strings.Contains(s, "won't") && strings.Contains(s, "start"))) {
		return ""
	}
	for _, a := range agents.Registry() {
		if strings.Contains(s, a.Name) || strings.Contains(s, strings.ToLower(a.DisplayName)) || (a.Name == "deepseek_harness" && hasAnyPhrase(s, "deepseek harness", "dsh")) {
			return a.Name
		}
	}
	return ""
}

var refusedProvider = regexp.MustCompile("(?im)^dsh: NO_ADAPTER: no adapter registered for provider \"([a-zA-Z0-9_.-]{1,64})\"")

// Avoid disclosing another task's prompt, raw logs, credential paths or output.
func (e *Engine) diagnoseAgent(ctx context.Context, name string, loc i18n.Locale) string {
	a, ok := agents.ByName(name)
	if !ok {
		return i18n.T(loc, "diagnose.unknown")
	}
	found := false
	for _, bin := range a.Binaries {
		if _, err := exec.LookPath(bin); err == nil {
			found = true
			break
		}
	}
	if !found {
		return a.DisplayName + " · " + i18n.T(loc, "diagnose.missing")
	}
	answer := a.DisplayName + " · " + i18n.T(loc, "diagnose.installed")
	if e.db == nil || e.cfg == nil {
		return answer
	}
	var reason string
	var ts int64
	var success bool
	err := e.db.QueryRowContext(ctx, "SELECT ts,coalesce(json_extract(data_json,'$.ok'),0),coalesce(json_extract(data_json,'$.reason'),'') FROM task_events WHERE type='harness_attempt_result' AND json_valid(data_json) AND json_extract(data_json,'$.agent')=? AND json_extract(data_json,'$.executor_id')=? ORDER BY id DESC LIMIT 1", name, e.stableNodeID()).Scan(&ts, &success, &reason)
	if err != nil {
		return answer
	}
	answer += "\n" + time.Unix(ts, 0).Local().Format("2006-01-02 15:04") + " · "
	switch {
	case success:
		return answer + i18n.T(loc, "diagnose.success")
	case refusedProvider.MatchString(reason):
		return answer + "NO_ADAPTER (" + refusedProvider.FindStringSubmatch(reason)[1] + ") · " + i18n.T(loc, "diagnose.adapter")
	default:
		return answer + i18n.T(loc, "diagnose.failed")
	}
}

func (e *Engine) registerDiagnosis(reg *entry.Registry, loc i18n.Locale) {
	reg.Register(entry.Tool{Name: "harness_diagnose", Description: "Check local CLI installation and latest recorded execution outcome by registry name. Read only.", ReadOnly: true, Tier: defense.TierReversible,
		Schema: map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}, "required": []string{"name"}},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			name, _ := args["name"].(string)
			return e.diagnoseAgent(ctx, name, loc), nil
		}})
}
