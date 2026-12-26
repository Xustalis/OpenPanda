// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/i18n"
)

// Sub-agent task budget: how many tasks one ask may dispatch.
//
// The number cannot be a constant. "Test the agents I picked" is an instruction
// whose width the user already stated — the roster — and a fixed ceiling of 3
// silently dropped the fourth pick: three tasks went out, opencode was never
// submitted, and no surface said so. An unbounded fan-out is just as wrong: a
// model looping on task_submit would spawn work until the round budget ran out.
//
// So the budget is derived, and every source can only raise it:
//
//   - defaultTaskBudget — the floor when nothing else applies (a plain ask with
//     no roster and no declared plan).
//   - the roster — one task per agent the user explicitly picked. This is the
//     only *deterministic* statement of width available: it is already
//     validated (panel.cleanTeam) and already enforced at routing, so it needs
//     no reading of the prompt. Parsing "test these 4" out of prose would mean
//     guessing across five locales, and a wrong guess either truncates work or
//     raises a safety limit on a hunch.
//   - task_budget — the model declares how many tasks the round needs, bounded
//     by taskCeiling. That covers the no-roster fan-out ("check these five
//     modules") without the engine trying to read numbers out of a sentence.
//
// Whatever the source, a refusal is never silent: the model gets a tool result
// naming what was dropped and how to raise the limit, and the user gets the
// same fact on Result.Warning.
const (
	// defaultTaskBudget is the floor for an ask that named no hands.
	defaultTaskBudget = 3
	// taskCeiling bounds what the model may declare for itself. A roster is
	// not held to it: sixteen picked agents are sixteen picks, and the panel
	// already caps a roster at maxTeam.
	taskCeiling = 8
)

// taskBudget counts one ask's dispatches. Not safe for concurrent use: a single
// AskTurnsScoped owns it and the tool loop is sequential.
type taskBudget struct {
	limit int
	used  int
	// refused holds titles dropped for lack of budget, keyed by title so a
	// later round that dispatches the same task clears its own advisory.
	refused map[string]bool
}

func newTaskBudget(roster int) *taskBudget {
	limit := defaultTaskBudget
	if roster > limit {
		limit = roster
	}
	return &taskBudget{limit: limit, refused: make(map[string]bool)}
}

// remaining is how many more tasks this ask may dispatch.
func (b *taskBudget) remaining() int {
	if b.limit <= b.used {
		return 0
	}
	return b.limit - b.used
}

// exhausted reports whether the next dispatch must be refused.
func (b *taskBudget) exhausted() bool { return b.remaining() == 0 }

// spend books one dispatched task.
func (b *taskBudget) spend() { b.used++ }

// request raises the limit to want — never lowers it, and never past the
// ceiling unless the roster already justified more. It returns the limit in
// force afterwards.
func (b *taskBudget) request(want int) int {
	if want < 0 {
		want = 0
	}
	ceiling := taskCeiling
	if b.limit > ceiling {
		ceiling = b.limit
	}
	if want > ceiling {
		want = ceiling
	}
	if want > b.limit {
		b.limit = want
	}
	return b.limit
}

// refuse records a task the budget turned away.
func (b *taskBudget) refuse(title string) {
	title = strings.TrimSpace(title)
	if title == "" {
		title = "?"
	}
	b.refused[title] = true
}

// settled drops title from the refusal list: a later round dispatched it after
// raising the limit, so it is no longer missing.
func (b *taskBudget) settled(title string) {
	delete(b.refused, strings.TrimSpace(title))
}

// dropped lists the titles still missing, in a stable order.
func (b *taskBudget) dropped() []string {
	out := make([]string, 0, len(b.refused))
	for title := range b.refused {
		out = append(out, title)
	}
	sort.Strings(out)
	return out
}

// Separating responsibilities is not a request to duplicate the output.
// Look for affirmative delivery instructions within a clause, not bare
// punctuation or words like "independently" in a research brief.
var deliveryClauses = regexp.MustCompile(`[，,。；;！!？?\n]+`)
var perMemberDelivery = regexp.MustCompile(`(?:各自?|分别|每人|每个员工)\s*(?:都|独立)?(?:做|画|写|出|生成|制作|交付|提交|实现|设计)\s*(?:一|1)|(?:each(?: agent)?|independently) (?:make|create|produce|build|deliver|submit|write) (?:an? |one )|(?:各自|それぞれ).{0,8}(?:一つ|1つ|一枚)|cada uno (?:haga|cree|una? )|jeweils ein`)

func separateDeliveries(s string) bool {
	for _, clause := range deliveryClauses.Split(s, -1) {
		if hasAnyPhrase(clause, "不要", "不用", "无需", "禁止", "避免", "别做", "不需要", "do not", "don't", "not two", "avoid", "nicht ", "keine ", "no hag", "不要です") {
			continue
		}
		if perMemberDelivery.MatchString(clause) || hasAnyPhrase(clause, "测试我选", "测试所有", "多个版本", "两个版本", "两份", "两项任务", "一人一份", "一人一版", "各一版", "one each", "one per agent", "test the agents", "test all agents", "two versions", "separate versions", "two variants", "dos versiones", "zwei versionen", "2つのバージョン", "二つのバージョン") {
			return true
		}
	}
	return false
}

// A team is a candidate pool unless the user requests separate work.
// Explicitly assigned clauses and independent deliveries retain their own keys.
func sharedTeamGoal(prompt string, roster []string) bool {
	if len(roster) < 2 {
		return false
	}
	s := strings.ToLower(prompt)
	if separateDeliveries(s) {
		return false
	}
	// Adjacent @mentions select a pool. Words between the names may
	// assign independent deliverables, e.g. @a edit X, @b edit Y.
	first := -1
	for _, name := range roster {
		if i := strings.Index(s, "@"+strings.ToLower(name)); i >= 0 && (first < 0 || i < first) {
			first = i
		}
	}
	if first >= 0 {
		for _, name := range roster {
			s = strings.ReplaceAll(s, "@"+strings.ToLower(name), "\x00")
		}
		parts := strings.Split(s, "\x00")
		for i := 1; i < len(parts)-1; i++ {
			gap := strings.Trim(strings.TrimSpace(parts[i]), ",，、&+ ")
			if gap != "" && gap != "and" && gap != "和" && gap != "与" {
				return false
			}
		}
	}
	if hasAnyPhrase(s, "另做", "以及一个", "再做一个", "再写一个", "并另", "also create", "also make", "and another", "separate tasks") {
		return false
	}
	return true
}

// dispatchKey identifies one task_submit call by what it asks for.
func dispatchKey(args map[string]any) string {
	title, _ := args["title"].(string)
	target, _ := args["target"].(string)
	abilities := toStringSlice(args["abilities"])
	paths := toStringSlice(args["paths"])
	node, _ := args["node"].(string)
	scope, _ := args["scope"].(string)
	kind, _ := args["task_kind"].(string)
	return strings.Join([]string{
		strings.TrimSpace(title),
		strings.TrimSpace(target),
		strings.Join(abilities, ","),
		strings.Join(paths, "\x00"),
		strings.TrimSpace(node),
		strings.TrimSpace(scope),
		strings.TrimSpace(kind),
	}, "\x00")
}

// taskSpecDispatchKey uses the same fields as a task_submit call so a task
// that crosses the tools and structured JSON paths inside one ask can be
// recognized as the same dispatch.
func taskSpecDispatchKey(spec *entry.TaskSpec) string {
	if spec == nil {
		return ""
	}
	return dispatchKey(map[string]any{
		"title": spec.Title, "target": spec.Spec.Target,
		"abilities": spec.Requires.Abilities, "paths": spec.Spec.Paths,
		"node": spec.Spec.Node, "scope": spec.Spec.Scope,
		"task_kind": string(spec.Spec.Kind),
	})
}

// alreadyDispatchedNote is the tool result for a task_submit this ask already
// ran. It carries the original id so the model can report on it instead of
// believing the dispatch failed.
func alreadyDispatchedNote(taskID string, loc ...i18n.Locale) string {
	targetLoc := i18n.Detect()
	if len(loc) > 0 && loc[0] != "" {
		targetLoc = loc[0]
	}
	return i18n.Tf(targetLoc, "prompt.subagent.already_dispatched", "id", taskID)
}

// budgetRefusalNote is what the model reads when a dispatch is turned away. It
// names the task, states the limit in force, and points at the one way to
// change it — a refusal the model cannot act on is a dropped agent with extra
// words.
func budgetRefusalNote(b *taskBudget, title string, loc ...i18n.Locale) string {
	targetLoc := i18n.Detect()
	if len(loc) > 0 && loc[0] != "" {
		targetLoc = loc[0]
	}
	return i18n.Tf(targetLoc, "prompt.subagent.budget_refusal",
		"title", title,
		"n", strconv.Itoa(b.limit),
		"used", strconv.Itoa(b.used),
		"ceiling", strconv.Itoa(taskCeiling))
}

// budgetWarning is the user-facing advisory carried on Result.Warning when the
// round ended with dispatches still owed. Empty when nothing was dropped.
func budgetWarning(b *taskBudget, loc ...i18n.Locale) string {
	dropped := b.dropped()
	if len(dropped) == 0 {
		return ""
	}
	targetLoc := i18n.Detect()
	if len(loc) > 0 && loc[0] != "" {
		targetLoc = loc[0]
	}
	sep := ", "
	if targetLoc == i18n.ChineseSimp || targetLoc == i18n.Japanese {
		sep = "、"
	}
	return i18n.Tf(targetLoc, "ask.budget.truncated",
		"n", strconv.Itoa(b.limit),
		"k", strconv.Itoa(len(dropped)),
		"titles", strings.Join(dropped, sep))
}
