// SPDX-License-Identifier: AGPL-3.0-or-later

package decision

import "strings"

// breachCues are the words that, attached to a named counterparty, mark a
// candidate as breaking a standing commitment. This is a safety gate, not a
// memory matcher: it can only add a veto, never remove one, and it never
// decides what the user meant. It exists so that cancelling a known promise
// cannot slip through as an ordinary option.
var breachCues = []string{"取消", "放鸽子", "爽约", "推掉", "拒绝出席", "cancel", "skip", "bail on"}

// FlagsCommitmentBreach reports whether a candidate title both carries a breach
// cue and names one of the open counterparties.
func FlagsCommitmentBreach(title string, counterparties []string) bool {
	lower := strings.ToLower(title)
	cue := false
	for _, c := range breachCues {
		if strings.Contains(lower, c) {
			cue = true
			break
		}
	}
	if !cue {
		return false
	}
	for _, cp := range counterparties {
		cp = strings.ToLower(strings.TrimSpace(cp))
		if cp != "" && strings.Contains(lower, cp) {
			return true
		}
	}
	return false
}
