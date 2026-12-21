// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// WorkObservation is one thing the assistant noticed or did while working. It
// is episodic: it lands in the immutable event log with its provenance and
// waits for the consolidator; nothing here touches the curated tier.
type WorkObservation struct {
	Project string
	Text    string
	Kind    string
	Origin  OriginClass
	Session SessionKind
	// Explicit marks a durable statement the owner made in a clean turn
	// (preference, correction, milestone, belief, taste). Such a candidate
	// does not wait for three sightings across three days to reach the
	// consolidation model; the structural gates still apply.
	Explicit bool
}

// provenanceTierFor maps an origin class onto the legacy provenance_tier
// column so older readers keep a sensible value.
func provenanceTierFor(o OriginClass) string {
	switch o {
	case OriginOwner:
		return "user_direct"
	case OriginUntrusted:
		return "external"
	case OriginSystem:
		return "system"
	default:
		return "agent_observed"
	}
}

// AppendWorkObservation records one episodic observation. An empty text is a
// no-op. The subject is always self: the observation is about what the
// assistant did, never about who the user is.
func (s *LongTermStore) AppendWorkObservation(ctx context.Context, obs WorkObservation) (MemoryEvent, error) {
	text := strings.TrimSpace(obs.Text)
	if text == "" {
		return MemoryEvent{}, nil
	}
	kind := strings.TrimSpace(obs.Kind)
	if kind == "" {
		kind = "work.observation"
	}
	scope := "user"
	if p := strings.TrimSpace(obs.Project); p != "" {
		scope = "project:" + p
	}
	origin := obs.Origin
	if origin == "" {
		origin = OriginAgent
	}
	session := obs.Session
	if session == "" {
		session = SessionInteractive
	}
	payload := map[string]any{"text": text}
	if obs.Explicit {
		payload["explicit"] = true
	}
	return s.AppendEventWithOrigin(ctx, EventInput{
		Kind:           kind,
		Scope:          scope,
		Subject:        "self",
		ProvenanceTier: provenanceTierFor(origin),
		Origin:         origin,
		Session:        session,
		Payload:        payload,
	})
}

// RenderDailyNote writes <vault>/episodes/daily/YYYY-MM-DD.md from the day's
// events. The note is a readable rendering of the event log, never a second
// source of truth, so re-rendering the same day is idempotent.
func (s *LongTermStore) RenderDailyNote(ctx context.Context, v *Vault, day time.Time) (string, error) {
	if v == nil {
		return "", errors.New("memory: nil vault")
	}
	key := day.Format("2006-01-02")
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, day.Location()).Unix()
	end := start + 24*60*60

	rows, err := s.db.QueryContext(ctx,
		`SELECT origin_class, payload_json FROM memory_events
		 WHERE created_at >= ? AND created_at < ? AND deleted_at = 0 ORDER BY seq ASC`, start, end)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var b strings.Builder
	b.WriteString("# " + key + "\n\n")
	for rows.Next() {
		var origin, payload string
		if err := rows.Scan(&origin, &payload); err != nil {
			return "", err
		}
		if origin == "" {
			origin = string(OriginAgent)
		}
		b.WriteString("- [" + origin + "] " + observationText(payload) + "\n")
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	path := filepath.Join(v.Root(), "episodes", "daily", key+".md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return path, nil
}

// observationText pulls the human-readable line out of an event payload:
// the observation text, a conversation turn's prompt and reply preview, or a
// bounded slice of the raw JSON for anything else.
func observationText(payload string) string {
	var fields map[string]any
	if err := json.Unmarshal([]byte(payload), &fields); err != nil {
		return truncateRunes(payload, 200)
	}
	if text, ok := fields["text"].(string); ok && strings.TrimSpace(text) != "" {
		return strings.TrimSpace(text)
	}
	prompt, _ := fields["prompt"].(string)
	reply, _ := fields["reply_preview"].(string)
	switch {
	case prompt != "" && reply != "":
		return truncateRunes(strings.TrimSpace(prompt), 120) + " → " + truncateRunes(strings.TrimSpace(reply), 120)
	case prompt != "":
		return truncateRunes(strings.TrimSpace(prompt), 200)
	}
	return truncateRunes(payload, 200)
}
