// SPDX-License-Identifier: AGPL-3.0-or-later

package entry

import "strings"

// recallIntentCues are the deterministic fallback for lane-two deep recall.
// The classifier can still flag recall_intent on a JSON directive, but plain
// prose answers carry no flag, so the engine also recognises the common time
// references and "what did we decide" phrasings directly. A false positive only
// spends one bounded deep recall when lane one is weak.
var recallIntentCues = []string{
	"上周", "上个月", "上月", "去年", "前年", "之前", "以前", "先前",
	"上次", "那次", "那天", "当时", "前几天", "前阵子", "早些时候", "曾经",
	"还记得", "记得吗", "回忆一下", "我记得", "我们说过", "你说过", "我提过",
	"我们提过", "我们聊过", "我们定", "我们决定", "决定了什么", "定了什么",
	"什么时候说", "哪天说", "哪次",
	"last week", "last month", "last year", "last time", "earlier",
	"previously", "before we", "we discussed", "we decided", "we agreed",
	"you said", "i said", "i mentioned", "that time", "the other day",
	"remember when", "do you remember", "recall when", "back then",
}

// RecallIntentLikely reports whether the message looks like a question about
// something said or decided in the past.
func RecallIntentLikely(prompt string) bool {
	low := strings.ToLower(strings.TrimSpace(prompt))
	if low == "" {
		return false
	}
	for _, cue := range recallIntentCues {
		if strings.Contains(low, cue) {
			return true
		}
	}
	return false
}
