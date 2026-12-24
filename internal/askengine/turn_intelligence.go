// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"strings"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/sessions"
)

const (
	maxTurnRecalledRefs = 8
	maxTurnRefTitleRune = 80
	maxTurnCollisionLen = 200
)

func newTurnIntelligence() *sessions.TurnIntelligence {
	return &sessions.TurnIntelligence{}
}

func appendRecalledRef(intel *sessions.TurnIntelligence, ref sessions.RecalledRef) {
	if intel == nil || len(intel.RecalledMemories) >= maxTurnRecalledRefs {
		return
	}
	title := strings.TrimSpace(ref.Title)
	if title == "" {
		return
	}
	if security.ClassifySensitivity(title) == security.SensitivityS0 {
		return
	}
	title = strings.Join(strings.Fields(security.Redact(title)), " ")
	if r := []rune(title); len(r) > maxTurnRefTitleRune {
		title = string(r[:maxTurnRefTitleRune]) + "…"
	}
	ref.Title = title
	for _, existing := range intel.RecalledMemories {
		if existing.ID != "" && existing.ID == ref.ID {
			return
		}
		if existing.Title == ref.Title && existing.Subject == ref.Subject {
			return
		}
	}
	intel.RecalledMemories = append(intel.RecalledMemories, ref)
}

func normalizeTurnIntelligence(intel *sessions.TurnIntelligence) *sessions.TurnIntelligence {
	if intel == nil {
		return nil
	}
	if len(intel.RecalledMemories) > maxTurnRecalledRefs {
		intel.RecalledMemories = intel.RecalledMemories[:maxTurnRecalledRefs]
	}
	if intel.CollisionNote != nil {
		txt := strings.TrimSpace(intel.CollisionNote.Text)
		if security.ClassifySensitivity(txt) == security.SensitivityS0 {
			intel.CollisionNote = nil
		} else if r := []rune(txt); len(r) > maxTurnCollisionLen {
			intel.CollisionNote.Text = string(r[:maxTurnCollisionLen]) + "…"
		}
	}
	emptyCtx := intel.ActiveContext == (sessions.ContextCounts{})
	emptyRoute := intel.RouteRationale == (sessions.RouteSummary{})
	if len(intel.RecalledMemories) == 0 && emptyCtx && emptyRoute &&
		len(intel.SkillsLoaded) == 0 && !intel.DeepRecallUsed &&
		intel.MemoryTokens == 0 && intel.CollisionNote == nil {
		return nil
	}
	return intel
}
