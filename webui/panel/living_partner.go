// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/google/uuid"
)

func (h *handler) journalRoot() string {
	var dbPath string
	h.readCfg(func(c *config.Config) {
		if c != nil {
			dbPath = strings.TrimSpace(c.Storage.DBPath)
		}
	})
	if dbPath != "" {
		return filepath.Join(filepath.Dir(dbPath), "journal")
	}
	return filepath.Join("data", "journal")
}

// journalStore builds the local journal store with the configured retention
// policy. WithRetention ignores an unknown value and keeps the default, so a
// typo in config.yaml costs the default policy rather than an error.
func (h *handler) journalStore() (*memory.JournalStore, string) {
	retention := ""
	h.readCfg(func(c *config.Config) {
		if c != nil {
			retention = strings.TrimSpace(c.Journal.Retention)
		}
	})
	js := memory.NewJournalStore(h.journalRoot()).WithRetention(retention)
	return js, js.Retention()
}

// localNodeID is this node's runtime identity — the same derivation the daemon
// uses in cmd/panda, so a profile written from the console is the row Core
// reads when it signs an outbound PeerNote. Node.Name alone is not enough: a
// VM node's runtime id carries an identity suffix.
func (h *handler) localNodeID() string {
	var id string
	h.readCfg(func(c *config.Config) {
		if c != nil {
			id = core.RuntimeNodeID(c.Node.Name, c.Node.Kind, c.Node.EffectiveIdentity())
		}
	})
	id = strings.TrimSpace(id)
	if id == "" {
		return "local"
	}
	return id
}

// nodeGetProfile serves GET /api/node/profile.
func (h *handler) nodeGetProfile(w http.ResponseWriter, r *http.Request) {
	nodeID := h.localNodeID()
	prof := core.NodeProfile{
		NodeID:      nodeID,
		DisplayName: core.DefaultDisplayName,
	}
	if h.db != nil {
		var updated int64
		err := h.db.QueryRowContext(r.Context(),
			`SELECT display_name, bio, updated_at FROM node_profile WHERE node_id = ?`, nodeID,
		).Scan(&prof.DisplayName, &prof.Bio, &updated)
		if err == nil {
			if strings.TrimSpace(prof.DisplayName) == "" {
				prof.DisplayName = core.DefaultDisplayName
			}
			if updated > 0 {
				prof.UpdatedAt = time.Unix(updated, 0).UTC()
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	writeJSON(w, map[string]any{"ok": true, "profile": prof})
}

// nodeSaveProfile serves PUT /api/node/profile.
func (h *handler) nodeSaveProfile(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database unavailable"))
		return
	}
	var req struct {
		DisplayName string `json:"display_name"`
		Bio         string `json:"bio"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	name := strings.TrimSpace(req.DisplayName)
	if name == "" {
		name = core.DefaultDisplayName
	}
	bio := strings.TrimSpace(req.Bio)
	nodeID := h.localNodeID()
	now := time.Now().UTC().Unix()
	if _, err := h.db.ExecContext(r.Context(),
		`INSERT INTO node_profile(node_id, display_name, bio, updated_at)
		 VALUES(?, ?, ?, ?)
		 ON CONFLICT(node_id) DO UPDATE SET display_name=excluded.display_name, bio=excluded.bio, updated_at=excluded.updated_at`,
		nodeID, name, bio, now,
	); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// The console writes node_profile without a Core, so the SOUL.md name line
	// has to be brought along here or a rename from the profile page would
	// leave the personality file naming the old partner.
	var workPath string
	h.readCfg(func(c *config.Config) {
		if c != nil {
			workPath = strings.TrimSpace(c.Storage.WorkPath)
		}
	})
	core.SyncSoulName(workPath, name)
	writeJSON(w, map[string]any{
		"ok": true,
		"profile": core.NodeProfile{
			NodeID:      nodeID,
			DisplayName: name,
			Bio:         bio,
			UpdatedAt:   time.Unix(now, 0).UTC(),
		},
	})
}

// sessionPartner serves POST /api/sessions/partner — returns this node's pinned
// partner thread, creating it on first use. The console calls it on load so the
// quiet-presence viewport has exactly one primary_partner thread to protect.
func (h *handler) sessionPartner(w http.ResponseWriter, r *http.Request) {
	if h.sessions == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("sessions store not configured"))
		return
	}
	title := core.DefaultDisplayName
	if h.db != nil {
		var name string
		if err := h.db.QueryRowContext(r.Context(),
			`SELECT display_name FROM node_profile WHERE node_id = ?`, h.localNodeID(),
		).Scan(&name); err == nil && strings.TrimSpace(name) != "" {
			title = name
		}
	}
	sess, err := h.sessions.EnsurePrimaryPartner(title)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, sess)
}

// sessionMarkRead serves POST /api/sessions/{id}/read — clears the unread count
// the quiet-presence viewport reads, so a message Panda sent on its own
// initiative stops being treated as unread once the user has seen it.
func (h *handler) sessionMarkRead(w http.ResponseWriter, r *http.Request) {
	if h.sessions == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("sessions store not configured"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	var req struct {
		TurnID string `json:"turn_id"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req)
	}
	if err := h.sessions.MarkRead(r.Context(), id, req.TurnID); err != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// nodeGenerateBio serves POST /api/node/profile/generate-bio (zero-token bio generation).
func (h *handler) nodeGenerateBio(w http.ResponseWriter, r *http.Request) {
	var abilities []string
	var adapters []string
	device := h.localNodeName()
	if cp := h.cardPath(); cp != "" {
		if card, err := ledger.LoadCard(cp); err == nil {
			if strings.TrimSpace(card.Device) != "" {
				device = card.Device
			}
			for _, n := range card.Native {
				abilities = append(abilities, n.ID)
			}
			for name := range card.Agents {
				adapters = append(adapters, name)
			}
		}
	}
	bio := core.GenerateBioFromCapabilities(device, abilities, adapters)
	writeJSON(w, map[string]any{"ok": true, "bio": bio})
}

// assistantGetCalendar serves GET /api/assistant/calendar (active events in the next 14 days).
func (h *handler) assistantGetCalendar(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeJSON(w, map[string]any{"ok": true, "events": []proactive.CalendarEvent{}})
		return
	}
	now := time.Now().UTC()
	cs := proactive.NewCalendarStore(h.db)
	events, err := cs.ListRange(r.Context(), now.Add(-24*time.Hour), now.Add(14*24*time.Hour))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if events == nil {
		events = []proactive.CalendarEvent{}
	}
	writeJSON(w, map[string]any{"ok": true, "events": events})
}

// assistantParseCalendar serves POST /api/assistant/calendar/parse.
func (h *handler) assistantParseCalendar(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database unavailable"))
		return
	}
	var req struct {
		Text     string `json:"text"`
		BundleID string `json:"bundle_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	events, err := proactive.ParseScheduleText(req.Text, time.Now())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	cs := proactive.NewCalendarStore(h.db)
	owner := h.localNodeID()
	// One bundle per parse, and never one shared with an unrelated parse: a
	// second-resolution timestamp merges two schedules into one causal bundle,
	// so cancelling one event would cancel the other with it.
	bundleID := strings.TrimSpace(req.BundleID)
	if bundleID == "" {
		bundleID = "bnd-" + uuid.NewString()
	}
	saved := make([]proactive.CalendarEvent, 0, len(events))
	for _, ev := range events {
		ev.BundleID = bundleID
		ev.OwnerPeerID = owner
		up, uerr := cs.Upsert(r.Context(), ev)
		if uerr != nil {
			writeErr(w, http.StatusInternalServerError, uerr)
			return
		}
		saved = append(saved, up)
	}
	// Ripple check on the way in: a new block that lands on top of an existing
	// one outside this bundle is reported so the console can say so at once
	// instead of letting two events silently share a slot.
	conflicts := []proactive.CalendarEvent{}
	seen := make(map[string]bool)
	for _, ev := range saved {
		found, cerr := cs.DetectConflict(r.Context(), ev)
		if cerr != nil {
			continue
		}
		for _, c := range found {
			if c.BundleID == bundleID || seen[c.EventID] {
				continue
			}
			seen[c.EventID] = true
			conflicts = append(conflicts, c)
		}
	}
	writeJSON(w, map[string]any{"ok": true, "bundle_id": bundleID, "events": saved, "conflicts": conflicts})
}

// assistantMutateBundle serves POST /api/assistant/bundles/{id}/mutate.
func (h *handler) assistantMutateBundle(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database unavailable"))
		return
	}
	bundleID := strings.TrimSpace(r.PathValue("id"))
	var req struct {
		Action       proactive.BundleAction `json:"action"`
		DeltaSeconds int64                  `json:"delta_seconds,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	params := map[string]any{}
	if req.DeltaSeconds != 0 {
		params["delta_seconds"] = req.DeltaSeconds
	}
	bs := proactive.NewBundleStore(h.db)
	rec, err := bs.Mutate(r.Context(), bundleID, req.Action, params)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "receipt": rec})
}

// assistantUndoBundle serves POST /api/assistant/bundles/undo.
func (h *handler) assistantUndoBundle(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database unavailable"))
		return
	}
	var req struct {
		UndoID string `json:"undo_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	bs := proactive.NewBundleStore(h.db)
	rec, err := bs.Undo(r.Context(), req.UndoID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "receipt": rec})
}

// assistantGetJournal serves GET /api/assistant/journal — returns daily, monthly,
// and yearly local journals alongside revocable promoted entries.
func (h *handler) assistantGetJournal(w http.ResponseWriter, r *http.Request) {
	js, retention := h.journalStore()
	daily, _ := js.List("daily")
	monthly, _ := js.List("monthly")
	yearly, _ := js.List("yearly")
	if daily == nil {
		daily = []memory.JournalEntry{}
	}
	if monthly == nil {
		monthly = []memory.JournalEntry{}
	}
	if yearly == nil {
		yearly = []memory.JournalEntry{}
	}
	// Only what this journal promoted can be withdrawn from the journal page;
	// listing every active memory would put a revoke button on entries that
	// never came from here.
	promoted := []memory.Entry{}
	if h.db != nil {
		if entries, err := js.PromotedEntries(r.Context(), memory.NewLongTermStore(h.db), 30); err == nil {
			promoted = entries
		}
	}
	writeJSON(w, map[string]any{
		"ok":        true,
		"retention": retention,
		"daily":     daily,
		"monthly":   monthly,
		"yearly":    yearly,
		"promoted":  promoted,
	})
}

// assistantRevokeJournalPromotion serves POST /api/assistant/journal/revoke.
func (h *handler) assistantRevokeJournalPromotion(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database unavailable"))
		return
	}
	var req struct {
		EntryID string `json:"entry_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	js, _ := h.journalStore()
	if err := js.RevokePromotion(r.Context(), memory.NewLongTermStore(h.db), req.EntryID); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// assistantGetPeerCircle serves GET /api/assistant/peers/circle — returns
// personalized peer cards (display_name + bio) and recent single-hop peer_notes.
func (h *handler) assistantGetPeerCircle(w http.ResponseWriter, r *http.Request) {
	type peerCard struct {
		NodeID      string `json:"node_id"`
		DisplayName string `json:"display_name"`
		Bio         string `json:"bio"`
		StatusLine  string `json:"status_line"`
		Online      bool   `json:"online"`
		UnreadCount int    `json:"unread_count"`
	}
	type peerNoteView struct {
		NoteID     string `json:"note_id"`
		FromPeerID string `json:"from_peer_id"`
		FromName   string `json:"from_name"`
		Summary    string `json:"summary"`
		Importance int    `json:"importance"`
		ReceivedAt int64  `json:"received_at"`
	}
	peers := []peerCard{}
	notes := []peerNoteView{}

	if h.db != nil {
		// Local node first.
		localID := h.localNodeID()
		localName := core.DefaultDisplayName
		localBio := ""
		_ = h.db.QueryRowContext(r.Context(),
			`SELECT display_name, bio FROM node_profile WHERE node_id = ?`, localID,
		).Scan(&localName, &localBio)
		if strings.TrimSpace(localName) == "" {
			localName = core.DefaultDisplayName
		}
		peers = append(peers, peerCard{
			NodeID:      localID,
			DisplayName: localName,
			Bio:         localBio,
			StatusLine:  "本机在线",
			Online:      true,
		})

		if rows, err := h.db.QueryContext(r.Context(),
			`SELECT e.id, COALESCE(p.display_name, e.name, 'Panda'), COALESCE(p.bio, ''), COALESCE(e.status, '')
			 FROM employee_cache e
			 LEFT JOIN node_profile p ON p.node_id = e.id
			 WHERE e.id != ?
			 ORDER BY e.last_seen DESC LIMIT 20`, localID); err == nil {
			for rows.Next() {
				var pc peerCard
				var st string
				if rows.Scan(&pc.NodeID, &pc.DisplayName, &pc.Bio, &st) == nil {
					pc.Online = strings.EqualFold(st, "online")
					if pc.Online {
						pc.StatusLine = "在线"
					} else {
						pc.StatusLine = "暂离"
					}
					peers = append(peers, pc)
				}
			}
			_ = rows.Close()
		}

		if nrows, err := h.db.QueryContext(r.Context(),
			`SELECT note_id, from_peer_id, from_name, summary, importance, received_at
			 FROM peer_notes ORDER BY received_at DESC LIMIT 20`); err == nil {
			for nrows.Next() {
				var n peerNoteView
				if nrows.Scan(&n.NoteID, &n.FromPeerID, &n.FromName, &n.Summary, &n.Importance, &n.ReceivedAt) == nil {
					notes = append(notes, n)
				}
			}
			_ = nrows.Close()
		}
	}

	writeJSON(w, map[string]any{
		"ok":    true,
		"peers": peers,
		"notes": notes,
	})
}
