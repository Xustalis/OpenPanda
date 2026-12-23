// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// ErrInvalidSanitizedSummary is returned when a Sensing->Acting handoff fails
// deterministic Schema-only validation.
var ErrInvalidSanitizedSummary = errors.New("intake/sanitized: summary failed deterministic schema validation")

var (
	validSourceKinds = map[string]bool{
		"calendar_ics":     true,
		"caldav":           true,
		"eventkit":         true,
		"imap_readonly":    true,
		"workspace_watch":  true,
		"web_watch":        true,
		"rss_macro":        true,
		"obsidian_vault":   true,
		"github":           true,
		"tsync":            true,
		"presence":         true,
		"activity_context": true,
		"location":         true,
		"clipboard":        true,
		"screenshot":       true,
		"browser_history":  true,
		"voice_memo":       true,
		"contacts":         true,
		"notifications":    true,
		"device_state":     true,
		"peer_node":        true,
		"weather":          true,
	}
	validEventKinds = map[string]bool{
		"deadline_notice":   true,
		"document_update":   true,
		"schedule_event":    true,
		"macro_shift":       true,
		"opportunity_match": true,
	}
	safeTokenIDRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,80}$`)
)

// SanitizedActionSummary is the ONLY permitted cross-domain envelope flowing
// from the read-only Sensing domain into the Acting domain.
//
// Security invariant:
//   - Acting-domain prompts may ONLY consume the deterministic typed fields
//     (SignalID, SourceKind, EventKind, DueAtUnix, MatchedIntentID, EntityIDs).
//   - DisplayQuote is strictly bounded and reserved ONLY for human-facing UI
//     quote blocks; RenderActingPromptFields() NEVER includes DisplayQuote.
type SanitizedActionSummary struct {
	SignalID        string   `json:"signal_id"`
	SourceKind      string   `json:"source_kind"`
	EventKind       string   `json:"event_kind"`
	DueAtUnix       int64    `json:"due_at_unix,omitempty"`
	MatchedIntentID string   `json:"matched_intent_id,omitempty"`
	EntityIDs       []string `json:"entity_ids,omitempty"`
	DisplayQuote    string   `json:"display_quote,omitempty"` // UI quote-block ONLY; never injected into Acting instructions
}

// BuildSanitizedActionSummary constructs and validates a schema-strict summary
// from an untrusted SensorySignal.
func BuildSanitizedActionSummary(sig SensorySignal, eventKind, matchedIntentID string, entityIDs []string) (SanitizedActionSummary, error) {
	if security.ClassifySensitivity(sig.Title+" "+sig.Snippet) == security.SensitivityS0 {
		return SanitizedActionSummary{}, security.ErrS0Blocked
	}
	src := strings.ToLower(strings.TrimSpace(sig.Source))
	if !validSourceKinds[src] {
		src = "workspace_watch"
	}
	evKind := strings.ToLower(strings.TrimSpace(eventKind))
	if !validEventKinds[evKind] {
		evKind = "opportunity_match"
	}
	cleanEntities := make([]string, 0, len(entityIDs))
	for _, eid := range entityIDs {
		t := strings.TrimSpace(eid)
		if safeTokenIDRe.MatchString(t) && len(cleanEntities) < 12 {
			cleanEntities = append(cleanEntities, t)
		}
	}
	sigID := strings.TrimSpace(sig.ID)
	if !safeTokenIDRe.MatchString(sigID) {
		sigID = "sig-sanitized"
	}
	intentID := strings.TrimSpace(matchedIntentID)
	if intentID != "" && !safeTokenIDRe.MatchString(intentID) {
		intentID = ""
	}
	quote := sanitizeDisplayQuote(sig.Title+": "+sig.Snippet, 200)
	out := SanitizedActionSummary{
		SignalID:        sigID,
		SourceKind:      src,
		EventKind:       evKind,
		DueAtUnix:       sig.DueAt,
		MatchedIntentID: intentID,
		EntityIDs:       cleanEntities,
		DisplayQuote:    quote,
	}
	if err := ValidateSanitizedSummary(out); err != nil {
		return SanitizedActionSummary{}, err
	}
	return out, nil
}

// ValidateSanitizedSummary deterministically verifies that every field strictly
// conforms to the schema contract (no arbitrary enum values, no S0 secrets,
// no oversized quotes, no malformed entity IDs).
func ValidateSanitizedSummary(s SanitizedActionSummary) error {
	if !safeTokenIDRe.MatchString(s.SignalID) {
		return fmt.Errorf("%w: invalid signal_id %q", ErrInvalidSanitizedSummary, s.SignalID)
	}
	if !validSourceKinds[s.SourceKind] {
		return fmt.Errorf("%w: disallowed source_kind %q", ErrInvalidSanitizedSummary, s.SourceKind)
	}
	if !validEventKinds[s.EventKind] {
		return fmt.Errorf("%w: disallowed event_kind %q", ErrInvalidSanitizedSummary, s.EventKind)
	}
	if s.MatchedIntentID != "" && !safeTokenIDRe.MatchString(s.MatchedIntentID) {
		return fmt.Errorf("%w: invalid matched_intent_id %q", ErrInvalidSanitizedSummary, s.MatchedIntentID)
	}
	for _, eid := range s.EntityIDs {
		if !safeTokenIDRe.MatchString(eid) {
			return fmt.Errorf("%w: invalid entity_id %q", ErrInvalidSanitizedSummary, eid)
		}
	}
	if len([]rune(s.DisplayQuote)) > 204 {
		return fmt.Errorf("%w: display_quote exceeds 200-rune limit", ErrInvalidSanitizedSummary)
	}
	if security.ClassifySensitivity(s.DisplayQuote) == security.SensitivityS0 {
		return security.ErrS0Blocked
	}
	return nil
}

// RenderActingPromptFields serializes ONLY the deterministic typed enum/date/entity
// fields for Acting-domain consumption — strictly omitting DisplayQuote so free
// text from untrusted sources can NEVER reach Acting-domain instruction slots.
func (s SanitizedActionSummary) RenderActingPromptFields() (string, error) {
	if err := ValidateSanitizedSummary(s); err != nil {
		return "", err
	}
	typedOnly := struct {
		SignalID        string   `json:"signal_id"`
		SourceKind      string   `json:"source_kind"`
		EventKind       string   `json:"event_kind"`
		DueAtUnix       int64    `json:"due_at_unix,omitempty"`
		MatchedIntentID string   `json:"matched_intent_id,omitempty"`
		EntityIDs       []string `json:"entity_ids,omitempty"`
	}{
		SignalID:        s.SignalID,
		SourceKind:      s.SourceKind,
		EventKind:       s.EventKind,
		DueAtUnix:       s.DueAtUnix,
		MatchedIntentID: s.MatchedIntentID,
		EntityIDs:       s.EntityIDs,
	}
	b, err := json.Marshal(typedOnly)
	return string(b), err
}

func sanitizeDisplayQuote(raw string, maxRunes int) string {
	// Strip XML/angle tags and collapse whitespace so quote blocks cannot spoof tags.
	s := strings.NewReplacer("<", "‹", ">", "›", "\r", " ", "\n", " ").Replace(raw)
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	return truncateUTF8Runes(s, maxRunes)
}
