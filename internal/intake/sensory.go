// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"
)

// Source kinds for the read-only calendar bridges. Both the CalDAV client and
// the macOS EventKit bridge emit SourceCalendarICS today, because the
// sanitized-summary gate in sanitized_summary.go only admits the kinds in its
// validSourceKinds set and downgrades anything else to workspace_watch.
//
// SourceCalDAV and SourceEventKit are the intended dedicated kinds: using them
// requires adding a row to that set first, which is a registration change
// outside this package's read-only bridges.
const (
	SourceCalendarICS = "calendar_ics"
	SourceCalDAV      = "caldav"
	SourceEventKit    = "eventkit"
)

// SensorySignal is one normalized passive observation from an external or local
// sensory source. External signals are ALWAYS marked Tainted=true so they enter
// the Sensing domain strictly read-only.
type SensorySignal struct {
	// Contributors is local provenance for rechecking a merged signal.
	Contributors []string  `json:"-"`
	ID           string    `json:"id"`
	Source       string    `json:"source"`         // "calendar_ics" | "imap_readonly" | "workspace_watch" | "web_watch" | "github"
	Kind         string    `json:"kind,omitempty"` // typed signal kind, e.g. task_due_soon / task_overdue
	Title        string    `json:"title"`
	Snippet      string    `json:"snippet"`
	URL          string    `json:"url,omitempty"`
	DueAt        int64     `json:"due_at,omitempty"`
	Hash         string    `json:"hash"`
	Confidence   float64   `json:"confidence,omitempty"`
	TTL          int64     `json:"ttl,omitempty"`
	Tainted      bool      `json:"tainted"`
	ObservedAt   time.Time `json:"observed_at"`
}

// NoiseFilter performs 0-token deterministic filtering (keyword/intent match
// plus hash deduplication) before any signal reaches the Sensing LLM.
type NoiseFilter struct {
	Keywords []string

	mu   sync.Mutex
	seen map[string]struct{}
}

func NewNoiseFilter(keywords []string) *NoiseFilter {
	norm := make([]string, 0, len(keywords))
	for _, k := range keywords {
		if s := strings.ToLower(strings.TrimSpace(k)); s != "" {
			norm = append(norm, s)
		}
	}
	return &NoiseFilter{Keywords: norm, seen: make(map[string]struct{})}
}

// Admit returns true if sig passes keyword relevance (empty keywords admits all)
// and has not already been seen by content hash.
func (f *NoiseFilter) Admit(sig SensorySignal) bool {
	h := sig.Hash
	if h == "" {
		sum := sha256.Sum256([]byte(sig.Source + "|" + sig.Title + "|" + sig.Snippet))
		h = hex.EncodeToString(sum[:])
	}
	f.mu.Lock()
	if _, dup := f.seen[h]; dup {
		f.mu.Unlock()
		return false
	}
	f.seen[h] = struct{}{}
	f.mu.Unlock()

	if len(f.Keywords) == 0 {
		return true
	}
	hay := strings.ToLower(sig.Title + " " + sig.Snippet)
	for _, kw := range f.Keywords {
		if strings.Contains(hay, kw) {
			return true
		}
	}
	return false
}

// truncateUTF8Runes safely truncates UTF-8 text by rune count so multi-byte
// CJK characters are never sliced mid-codepoint.
func truncateUTF8Runes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}
