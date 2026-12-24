// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// The four sources of the unresolved list (memory-and-autonomy-redesign.md,
// "审计缺陷修复清单", defect 7): failed tasks, corrections from the owner,
// contradictions between curated values, and themes that keep coming back.
// Together they are the gravity field the post-dream collision window reads;
// before they existed the list was always empty and the collider never ran.
const (
	UnresolvedSourceFailedTask    = "failed_task"
	UnresolvedSourceCorrection    = "correction"
	UnresolvedSourceContradiction = "contradiction"
	UnresolvedSourceDreamTheme    = "dream_theme"
)

const (
	// unresolvedDedupeWindow is how long one question from one source stays
	// as it is: a repeated signal within a week does not rewrite the item.
	unresolvedDedupeWindow = 7 * 24 * time.Hour
	// recurringThemeMinCount is the number of candidates one theme needs in
	// a sweep before it counts as recurring.
	recurringThemeMinCount = 3
)

// AddFromFailedTask opens the question a failed task leaves behind: what
// made it fail. An empty title or failure writes nothing.
func AddFromFailedTask(ctx context.Context, s *UnresolvedStore, title, failure string) error {
	question := truncateRunes(strings.TrimSpace(title), 120)
	if detail := truncateRunes(strings.TrimSpace(failure), 240); detail != "" {
		if question == "" {
			question = detail
		} else {
			question += "：" + detail
		}
	}
	return addUnresolved(ctx, s, UnresolvedSourceFailedTask, question)
}

// AddFromUserCorrection opens the question behind something the owner told
// the assistant to do differently.
func AddFromUserCorrection(ctx context.Context, s *UnresolvedStore, correction string) error {
	return addUnresolved(ctx, s, UnresolvedSourceCorrection, truncateRunes(strings.TrimSpace(correction), 240))
}

// AddFromContradiction opens the question two disagreeing values pose. The
// consolidator never picks one on its own.
func AddFromContradiction(ctx context.Context, s *UnresolvedStore, a, b string) error {
	a, b = truncateRunes(strings.TrimSpace(a), 160), truncateRunes(strings.TrimSpace(b), 160)
	if a == "" || b == "" {
		return nil
	}
	return addUnresolved(ctx, s, UnresolvedSourceContradiction, a+" 与 "+b)
}

// AddFromRecurringTheme opens the question a theme that keeps coming back
// poses. Fewer than three sightings in the sweep is not a recurrence.
func AddFromRecurringTheme(ctx context.Context, s *UnresolvedStore, theme string, count int) error {
	if count < recurringThemeMinCount {
		return nil
	}
	return addUnresolved(ctx, s, UnresolvedSourceDreamTheme, truncateRunes(strings.TrimSpace(theme), 120))
}

// addUnresolved records one question, unless the same question from the same
// source is already active and was written less than a week ago. The text is
// redacted first; what is still classified S0 after redaction is dropped
// rather than stored. A nil store means the list is not configured.
func addUnresolved(ctx context.Context, s *UnresolvedStore, source, question string) error {
	if s == nil {
		return nil
	}
	question = strings.TrimSpace(security.Redact(question))
	if question == "" || security.ClassifySensitivity(question) == security.SensitivityS0 {
		return nil
	}
	key := unresolvedKey(question)
	items, err := s.ListActive(0)
	if err != nil {
		return err
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	for _, it := range items {
		if it.Source != source || unresolvedKey(it.Question) != key {
			continue
		}
		if now.Sub(time.Unix(it.LastHit, 0)) < unresolvedDedupeWindow {
			return nil
		}
	}
	_, err = s.Add(question, source)
	return err
}

// unresolvedKey is the dedupe key of a question: the first 16 hex digits of
// the SHA-256 of its normalized text (lowercased, whitespace collapsed).
func unresolvedKey(question string) string {
	normalized := strings.ToLower(strings.Join(strings.Fields(question), " "))
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])[:16]
}
