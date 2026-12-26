// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/commander"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/trust"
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
	core.SyncSoulName(h.vaultRoot(), name)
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
// When a model is already configured and the thread has zero turns, it seeds a
// one-time, zero-token, zero-questionnaire icebreaker turn (idempotent via
// IdempotencyKey "partner:icebreaker") so first entry feels alive immediately.
func (h *handler) sessionPartner(w http.ResponseWriter, r *http.Request) {
	if h.sessions == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("sessions store not configured"))
		return
	}
	title := core.DefaultDisplayName
	bio := ""
	if h.db != nil {
		var name, b string
		if err := h.db.QueryRowContext(r.Context(),
			`SELECT display_name, bio FROM node_profile WHERE node_id = ?`, h.localNodeID(),
		).Scan(&name, &b); err == nil {
			if strings.TrimSpace(name) != "" {
				title = strings.TrimSpace(name)
			}
			bio = strings.TrimSpace(b)
		}
	}
	sess, err := h.sessions.EnsurePrimaryPartner(title)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if h.partnerModelConfigured() {
		if len(sess.Turns) == 0 && len(sess.CompactedTurnKeys) == 0 {
			opening := h.composePartnerOpening(title, bio)
			if seeded, serr := h.sessions.AppendProactiveTurn(sess.ID, sessions.Turn{
				Role:           "assistant",
				Text:           opening,
				Kind:           "answer",
				IdempotencyKey: "partner:icebreaker",
				TS:             time.Now().Unix(),
			}); serr == nil && seeded != nil {
				sess = seeded
			}
		} else if len(sess.Turns) == 1 && sess.Turns[0].IdempotencyKey == "partner:icebreaker" && strings.Contains(sess.Turns[0].Text, "不用填问卷") {
			// Seamlessly upgrade an unanswered legacy boilerplate icebreaker.
			opening := h.composePartnerOpening(title, bio)
			if updated, uerr := h.sessions.Update(sess.ID, func(s *sessions.Session) error {
				if len(s.Turns) == 1 && s.Turns[0].IdempotencyKey == "partner:icebreaker" {
					s.Turns[0].Text = opening
					s.Turns[0].TS = time.Now().Unix()
				}
				return nil
			}); uerr == nil && updated != nil {
				sess = updated
			}
		}
	}
	writeJSON(w, sess)
}

// sessionSnoozePartner serves POST /api/assistant/partner/snooze — postpones
// a single unread proactive turn without dropping it or resetting unread count.
func (h *handler) sessionSnoozePartner(w http.ResponseWriter, r *http.Request) {
	if h.sessions == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("sessions store not configured"))
		return
	}
	var req struct {
		SessionID string `json:"session_id"`
		TurnKey   string `json:"turn_key"`
		Minutes   int    `json:"minutes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	sid := strings.TrimSpace(req.SessionID)
	key := strings.TrimSpace(req.TurnKey)
	if sid == "" || key == "" {
		writeErr(w, http.StatusBadRequest, errors.New("session_id and turn_key are required"))
		return
	}
	minutes := req.Minutes
	if minutes == 0 {
		minutes = 30
	}
	if minutes < 0 {
		minutes = 0
	} else if minutes < 5 {
		minutes = 5
	} else if minutes > 10080 {
		minutes = 10080
	}
	var until int64
	if minutes > 0 {
		until = time.Now().Add(time.Duration(minutes) * time.Minute).Unix()
	}
	updated, err := h.sessions.SnoozeProactiveTurn(sid, key, until)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "snoozed_until": until, "session": updated})
}

func (h *handler) partnerModelConfigured() bool {
	configured := false
	h.readCfg(func(c *config.Config) {
		if c != nil && (strings.TrimSpace(c.Model.Model) != "" || len(c.Models) > 0) {
			configured = true
		}
	})
	return configured
}

// This endpoint also runs during sidebar refresh. Never use a model or
// surface calendar titles, project names or private history on first open.
func (h *handler) composePartnerOpening(name, bio string) string {
	greeting := i18n.Tf(h.locale(), "partner.welcome", "name", name)
	if bio = strings.TrimSpace(bio); bio != "" {
		greeting += " " + bio
	}
	return greeting + " " + i18n.T(h.locale(), "partner.firstQuestion")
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
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
	}
	sess, err := h.sessions.Get(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	// Resolve the boundary from the displayed snapshot. Never reload the
	// transcript and acknowledge messages appended while this request ran.
	key := strings.TrimSpace(req.TurnID)
	var keys []string
	for _, t := range sess.Turns {
		if t.Role != "assistant" || !(strings.HasPrefix(t.IdempotencyKey, "proactive:") || t.IdempotencyKey == "partner:icebreaker") {
			continue
		}
		keys = append(keys, t.IdempotencyKey)
		if t.IdempotencyKey == key {
			break
		}
	}
	if key != "" && (len(keys) == 0 || keys[len(keys)-1] != key) {
		writeErr(w, http.StatusConflict, errors.New("unknown read boundary"))
		return
	}
	if len(keys) > 0 {
		key = keys[len(keys)-1]
		if h.db != nil && sess.Kind == sessions.SessionKindPrimaryPartner {
			if err := core.NewPresenceRouter(h.db, h.localNodeID()).AckTurns(r.Context(), keys); err != nil {
				writeErr(w, http.StatusInternalServerError, err)
				return
			}
		}
	}
	if err := h.sessions.MarkRead(r.Context(), id, key); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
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
		writeJSON(w, map[string]any{"ok": true, "events": []proactive.CalendarEvent{}, "undo_tokens": []proactive.BundleUndoToken{}})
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
	for i := range events {
		events[i].OccurrenceKey = events[i].DeliveryKey()
	}
	undoTokens, err := proactive.NewBundleStore(h.db).ListUndoTokens(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "events": events, "undo_tokens": undoTokens})
}

// assistantParseCalendar serves POST /api/assistant/calendar/parse.
func (h *handler) assistantParseCalendar(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database unavailable"))
		return
	}
	var req struct {
		Text        string `json:"text"`
		BundleID    string `json:"bundle_id"`
		OwnerPeerID string `json:"owner_peer_id,omitempty"`
		Visibility  string `json:"visibility,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	events, err := proactive.ParseScheduleText(req.Text, time.Now())
	if err != nil && req.Visibility != "private" {
		// Fall back to fast-slot LLM decomposition for free-form natural language
		// schedules (e.g. "明天下午三点去医院复查，提醒我带医保卡") while keeping
		// structured lines 0-token and keeping private schedules local-only.
		var comp memory.PromptCompleter
		h.readCfg(func(c *config.Config) {
			if c == nil {
				return
			}
			mc := c.Model
			if strings.TrimSpace(mc.Model) == "" || (strings.TrimSpace(mc.APIKey) == "" && !mc.NoAuth) {
				for _, m := range c.Models {
					if strings.TrimSpace(m.Model) != "" && (strings.TrimSpace(m.APIKey) != "" || m.NoAuth) {
						mc = m
						break
					}
				}
			}
			if strings.TrimSpace(mc.Model) != "" && (strings.TrimSpace(mc.APIKey) != "" || mc.NoAuth) {
				if cl, cerr := entry.NewClient(mc); cerr == nil {
					if h.db != nil {
						cl.SetEgressHooks(&entry.EgressHooks{
							Ledger:   security.NewEgressLedger(h.db),
							Budgets:  proactive.NewBudgetManager(h.db),
							Bucket:   proactive.BucketForeground,
							Source:   "calendar_parse",
							Purpose:  "schedule_parse",
							RedactS1: true,
						})
					}
					comp = cl
				}
			}
		})
		if comp != nil {
			if llmEvents, lerr := proactive.ParseScheduleTextWithLLM(r.Context(), req.Text, time.Now(), comp); lerr == nil && len(llmEvents) > 0 {
				events, err = llmEvents, nil
			}
		}
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	cs := proactive.NewCalendarStore(h.db).WithOrigin(h.localNodeID())
	owner := strings.TrimSpace(req.OwnerPeerID)
	if owner == "" {
		owner = h.localNodeID()
	}
	switch req.Visibility {
	case "private":
		cs.WithOrigin("")
		owner = h.localNodeID()
	case "", "personal_circle":
	default:
		writeErr(w, http.StatusBadRequest, errors.New("unknown schedule visibility"))
		return
	}
	// One bundle per parse, and never one shared with an unrelated parse: a
	// second-resolution timestamp merges two schedules into one causal bundle,
	// so cancelling one event would cancel the other with it.
	bundleID := strings.TrimSpace(req.BundleID)
	if bundleID == "" {
		bundleID = "bnd-" + uuid.NewString()
	}
	saved, conflicts, err := cs.SaveSchedule(r.Context(), events, bundleID, owner)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	for i := range saved {
		saved[i].OccurrenceKey = saved[i].DeliveryKey()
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
		EventID      string                 `json:"event_id,omitempty"`
		DeliveryKey  string                 `json:"delivery_key,omitempty"`
		Action       proactive.BundleAction `json:"action"`
		DeltaSeconds int64                  `json:"delta_seconds,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	params := map[string]any{"event_id": strings.TrimSpace(req.EventID), "delivery_key": req.DeliveryKey}
	if req.DeltaSeconds != 0 {
		params["delta_seconds"] = req.DeltaSeconds
	}
	bs := proactive.NewBundleStore(h.db).
		WithVault(memory.NewVault(h.vaultRoot())).
		WithRippleCheck(proactive.BuildWeatherRippleChecker(nil, ""))
	rec, err := bs.Mutate(r.Context(), bundleID, req.Action, params)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"ok": len(rec.Conflicts) == 0, "receipt": rec})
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
	bs := proactive.NewBundleStore(h.db).WithVault(memory.NewVault(h.vaultRoot()))
	rec, err := bs.Undo(r.Context(), req.UndoID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"ok": len(rec.Conflicts) == 0, "receipt": rec})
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
	if err := js.RevokePromotionWithVault(r.Context(), memory.NewLongTermStore(h.db), memory.NewVault(h.vaultRoot()), req.EntryID); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// assistantPromoteJournalEntry serves POST /api/assistant/journal/promote —
// promotes an existing curated entry or an explicit user-selected journal
// highlight into active curated memory (Vault + SQLite) with provenance guards.
func (h *handler) assistantPromoteJournalEntry(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database unavailable"))
		return
	}
	if !memory.IsDefaultPrimary() {
		writeErr(w, http.StatusConflict, memory.ErrNotPrimaryBrain)
		return
	}
	var req struct {
		EntryID string `json:"entry_id"`
		Content string `json:"content"`
		Subject string `json:"subject"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	js, _ := h.journalStore()
	lt := memory.NewLongTermStore(h.db)
	entryID := strings.TrimSpace(req.EntryID)
	if entryID == "" {
		content := strings.TrimSpace(req.Content)
		if content == "" {
			writeErr(w, http.StatusBadRequest, errors.New("entry_id or content is required"))
			return
		}
		subject := strings.TrimSpace(req.Subject)
		if !memory.ValidSubject(subject) {
			subject = "user"
		}
		saved, err := lt.AppendEntryToVaultCAS(r.Context(), memory.NewVault(h.vaultRoot()), memory.Entry{
			File:        "USER.md",
			Subject:     subject,
			Category:    "observation",
			Content:     content,
			Confidence:  0.9,
			OriginClass: string(memory.OriginOwner),
			SessionKind: string(memory.SessionInteractive),
			Asserted:    true,
			Visibility:  memory.VisibilityPersonalCircle,
			Lifecycle:   memory.LifecycleDurable,
		}, "")
		if err != nil {
			if errors.Is(err, security.ErrS0Blocked) {
				writeErr(w, http.StatusUnprocessableEntity, err)
				return
			}
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		entryID = saved.EntryID
	}
	if err := js.Promote(r.Context(), lt, entryID); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, memory.ErrExternalOriginPromotion) {
			status = http.StatusForbidden
		}
		writeErr(w, status, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "entry_id": entryID})
}

// assistantGetPeerCircle serves GET /api/assistant/peers/circle — returns
// personalized peer cards, recent single-hop peer_notes, and persistent group
// rosters/messages reconstructed from peer_group_events.
func (h *handler) assistantGetPeerCircle(w http.ResponseWriter, r *http.Request) {
	loc := h.requestLocale(r)
	peers := []peerCardView{}
	notes := []peerNoteView{}
	groups := []peerGroupView{}
	messages := []peerGroupMessageView{}

	if h.db != nil {
		localID := h.localNodeID()
		localName, localBio := h.peerProfile(r.Context(), localID)
		peers = append(peers, peerCardView{
			NodeID: localID, DisplayName: localName, Bio: localBio,
			StatusLine: i18n.T(loc, "partner.status.localOnline"), Online: true, IsSelf: true,
		})

		candidates := []peerCardView{}
		if rows, err := h.db.QueryContext(r.Context(),
			`SELECT e.id, COALESCE(NULLIF(p.display_name, ''), NULLIF(e.name, ''), 'Panda'), COALESCE(p.bio, ''), COALESCE(e.status, '')
			 FROM employee_cache e
			 LEFT JOIN node_profile p ON p.node_id = e.id
			 WHERE e.id != ?
			 ORDER BY e.last_seen DESC LIMIT 50`, localID); err == nil {
			for rows.Next() {
				var peer peerCardView
				var status string
				if rows.Scan(&peer.NodeID, &peer.DisplayName, &peer.Bio, &status) == nil {
					peer.Online = strings.EqualFold(status, "online")
					if peer.Online {
						peer.StatusLine = i18n.T(loc, "partner.status.online")
					} else {
						peer.StatusLine = i18n.T(loc, "partner.status.away")
					}
					candidates = append(candidates, peer)
				}
			}
			_ = rows.Close()
		}
		// Resolve trust only after the directory cursor is closed. An in-memory
		// test database has one connection, so a nested trust query while the
		// outer rows are still live would deadlock.
		hints := h.peerTrustHints()
		for _, peer := range candidates {
			if core.ResolvePeerTrust(r.Context(), h.db, peer.NodeID, hints) == trust.Mesh {
				peers = append(peers, peer)
			}
		}

		if nrows, err := h.db.QueryContext(r.Context(),
			`SELECT note_id, from_peer_id, from_name, summary, importance, received_at
			 FROM peer_notes WHERE ttl=0 OR ttl>? ORDER BY received_at DESC LIMIT 20`, time.Now().Unix()); err == nil {
			for nrows.Next() {
				var note peerNoteView
				if nrows.Scan(&note.NoteID, &note.FromPeerID, &note.FromName, &note.Summary, &note.Importance, &note.ReceivedAt) == nil {
					notes = append(notes, note)
				}
			}
			_ = nrows.Close()
		}

		byID := make(map[string]peerCardView, len(peers))
		for _, peer := range peers {
			byID[peer.NodeID] = peer
		}
		groupByID := map[string]*peerGroupView{}
		// Query newest-first so high-volume histories never hide newly created
		// groups or recent messages, then reverse for chronological display and
		// cap messages per group so one busy group cannot evict another.
		type rawGroupRow struct {
			groupID, kind, messageID, fromID, fromName, title, text string
			memberIDs                                               []string
			sentAt                                                  int64
		}
		var rawRows []rawGroupRow
		if grows, err := h.db.QueryContext(r.Context(), `
			SELECT group_id, kind, message_id, from_peer_id, from_name, title, text, members_json, sent_at
			FROM peer_group_events
			WHERE visibility='shared'
			ORDER BY sent_at DESC, received_at DESC
			LIMIT 2000`); err == nil {
			for grows.Next() {
				var rr rawGroupRow
				var membersJSON string
				if grows.Scan(&rr.groupID, &rr.kind, &rr.messageID, &rr.fromID, &rr.fromName, &rr.title, &rr.text, &membersJSON, &rr.sentAt) != nil {
					continue
				}
				if json.Unmarshal([]byte(membersJSON), &rr.memberIDs) != nil {
					continue
				}
				rawRows = append(rawRows, rr)
			}
			_ = grows.Close()
		}
		const maxMessagesPerGroup = 200
		msgCountByGroup := map[string]int{}
		for i := len(rawRows) - 1; i >= 0; i-- {
			rr := rawRows[i]
			group := groupByID[rr.groupID]
			if group == nil {
				group = &peerGroupView{GroupID: rr.groupID}
				groupByID[rr.groupID] = group
			}
			if rr.title != "" {
				group.Title = rr.title
			}
			if rr.sentAt >= group.LastAt {
				group.LastAt = rr.sentAt
				group.MemberIDs = append([]string(nil), rr.memberIDs...)
			}
			if _, known := byID[rr.fromID]; !known && strings.TrimSpace(rr.fromName) != "" {
				byID[rr.fromID] = peerCardView{NodeID: rr.fromID, DisplayName: rr.fromName, StatusLine: i18n.T(loc, "partner.status.away")}
			}
		}
		// Keep newest maxMessagesPerGroup messages per group while preserving ASC order.
		selected := make([]peerGroupMessageView, 0, len(rawRows))
		for _, rr := range rawRows {
			if rr.kind != bus.PeerGroupKindMessage {
				continue
			}
			if msgCountByGroup[rr.groupID] >= maxMessagesPerGroup {
				continue
			}
			msgCountByGroup[rr.groupID]++
			selected = append(selected, peerGroupMessageView{
				GroupID: rr.groupID, MessageID: rr.messageID, FromPeerID: rr.fromID,
				FromName: rr.fromName, Text: rr.text, SentAt: rr.sentAt,
			})
		}
		for i := len(selected) - 1; i >= 0; i-- {
			messages = append(messages, selected[i])
		}
		for _, group := range groupByID {
			for _, memberID := range group.MemberIDs {
				member, ok := byID[memberID]
				if !ok {
					// The roster is authoritative even while a member is not in
					// the local directory cache. Keep a neutral card instead of
					// silently shrinking the group.
					member = peerCardView{NodeID: memberID, DisplayName: memberID, StatusLine: i18n.T(loc, "partner.status.away")}
				}
				group.Members = append(group.Members, member)
			}
			groups = append(groups, *group)
		}
		sort.Slice(groups, func(i, j int) bool { return groups[i].LastAt > groups[j].LastAt })
	}

	writeJSON(w, map[string]any{
		"ok":             true,
		"peers":          peers,
		"notes":          notes,
		"groups":         groups,
		"group_messages": messages,
	})
}

type peerCardView struct {
	NodeID      string `json:"node_id"`
	DisplayName string `json:"display_name"`
	Bio         string `json:"bio"`
	StatusLine  string `json:"status_line"`
	Online      bool   `json:"online"`
	IsSelf      bool   `json:"is_self,omitempty"`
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

type peerGroupView struct {
	GroupID   string         `json:"group_id"`
	Title     string         `json:"title"`
	MemberIDs []string       `json:"member_ids"`
	Members   []peerCardView `json:"members"`
	LastAt    int64          `json:"last_at"`
}

type peerGroupMessageView struct {
	GroupID    string `json:"group_id"`
	MessageID  string `json:"message_id"`
	FromPeerID string `json:"from_peer_id"`
	FromName   string `json:"from_name"`
	Text       string `json:"text"`
	SentAt     int64  `json:"sent_at"`
}

func (h *handler) peerProfile(ctx context.Context, nodeID string) (string, string) {
	name, bio := core.DefaultDisplayName, ""
	if h.db != nil {
		_ = h.db.QueryRowContext(ctx,
			`SELECT display_name, bio FROM node_profile WHERE node_id = ?`, nodeID,
		).Scan(&name, &bio)
	}
	if strings.TrimSpace(name) == "" {
		name = core.DefaultDisplayName
	}
	return name, bio
}

// assistantSendPeerNote serves POST /api/assistant/peers/note — validates the
// visibility != private hard lock and single-hop rules, records the note in
// peer_notes idempotently, and broadcasts to trust:mesh peers when wired.
func (h *handler) assistantSendPeerNote(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database unavailable"))
		return
	}
	var req struct {
		Summary    string `json:"summary"`
		Visibility string `json:"visibility,omitempty"`
		Importance int    `json:"importance,omitempty"`
		ToPeerID   string `json:"to_peer_id,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	now := time.Now().UTC().Unix()
	localID := h.localNodeID()
	localName := core.DefaultDisplayName
	_ = h.db.QueryRowContext(r.Context(),
		`SELECT display_name FROM node_profile WHERE node_id = ?`, localID,
	).Scan(&localName)
	if strings.TrimSpace(localName) == "" {
		localName = core.DefaultDisplayName
	}
	importance := req.Importance
	if importance <= 0 {
		importance = 2
	}
	note := bus.PeerNote{
		EventHash:  bus.ComputePeerNoteHash(req.Summary),
		FromPeerID: localID,
		FromName:   localName,
		Summary:    strings.TrimSpace(req.Summary),
		Importance: importance,
		Hops:       0,
		TTL:        now + int64((24 * time.Hour).Seconds()),
		Visibility: strings.TrimSpace(req.Visibility),
	}
	if err := bus.ValidatePeerNoteForSend(note, now); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := memory.AssertNoPrivate([]memory.OutboundRow{{
		Kind:       "peer_note",
		ID:         note.EventHash,
		Visibility: memory.Visibility(note.Visibility),
		Content:    note.Summary,
	}}); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	target := strings.TrimSpace(req.ToPeerID)
	if target == "" || target == localID {
		writeErr(w, http.StatusBadRequest, errors.New("a remote recipient is required"))
		return
	}
	sentPeers, err := h.dispatchOutboundPeerNote(r.Context(), note, target)
	queued := errors.Is(err, core.ErrRelayQueued)
	if err != nil && !queued && sentPeers == 0 {
		writeErr(w, http.StatusServiceUnavailable, err)
		return
	}
	noteID := "pn-" + note.EventHash
	if _, err := h.db.ExecContext(r.Context(),
		`INSERT OR IGNORE INTO peer_notes(note_id, event_hash, from_peer_id, from_name, summary, importance, hops, ttl, received_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		noteID, note.EventHash, note.FromPeerID, note.FromName, note.Summary, note.Importance, bus.PeerNoteMaxHops, note.TTL, now,
	); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}

	writeJSON(w, map[string]any{
		"ok":         true,
		"queued":     queued,
		"note_id":    noteID,
		"sent_peers": sentPeers,
		"note": map[string]any{
			"note_id":      noteID,
			"from_peer_id": note.FromPeerID,
			"from_name":    note.FromName,
			"summary":      note.Summary,
			"importance":   note.Importance,
			"received_at":  now,
		},
	})
}

// assistantCreatePeerGroup serves POST /api/assistant/peers/group — creates a
// mesh-wide group id, persists its create event locally, sends that event
// directly to every selected trust:mesh member, and opens the creator's local
// peer_group session. Other members materialize the same group from the event.
func (h *handler) assistantCreatePeerGroup(w http.ResponseWriter, r *http.Request) {
	if h.sessions == nil || h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("sessions or database not configured"))
		return
	}
	var req struct {
		Title   string   `json:"title"`
		PeerIDs []string `json:"peer_ids"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}
	}
	loc := h.requestLocale(r)
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = i18n.T(loc, "partner.group.defaultTitle")
	}
	localID := h.localNodeID()
	remote, err := h.meshGroupMembers(r.Context(), localID, req.PeerIDs)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if len(remote) == 0 {
		writeErr(w, http.StatusBadRequest, errors.New("at least one trust:mesh peer is required"))
		return
	}
	members := append([]string{localID}, remote...)
	groupID := "grp-" + uuid.NewString()
	sess, err := h.sessions.Create(title)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	sess, err = h.sessions.Update(sess.ID, func(s *sessions.Session) error {
		s.Kind = sessions.SessionKindPeerGroup
		s.PeerGroupID = groupID
		return nil
	})
	if err != nil {
		_ = h.sessions.Delete(sess.ID)
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	event, err := h.persistPeerGroupEvent(r.Context(), bus.PeerGroupEvent{
		GroupID: groupID, Kind: bus.PeerGroupKindCreate, MessageID: "create",
		Title: title, Members: members, Visibility: "shared",
	})
	if err != nil {
		_ = h.sessions.Delete(sess.ID)
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	sent, pending := h.fanOutPeerGroupEvent(r.Context(), event)
	localName, _ := h.peerProfile(r.Context(), localID)
	intro := i18n.Tf(loc, "partner.group.intro", "name", localName, "count", strconv.Itoa(len(members)))
	if updated, aerr := h.sessions.AppendTurn(sess.ID, sessions.Turn{
		Role: "assistant", Text: intro, Kind: "answer",
		IdempotencyKey: "peer_group:intro:" + sess.ID, TS: time.Now().Unix(),
	}); aerr == nil && updated != nil {
		sess = updated
	}
	writeJSON(w, map[string]any{
		"ok": true, "group_id": groupID, "session": sess, "members": members,
		"sent_peers": sent, "pending_peers": pending,
	})
}

// assistantSendPeerGroupMessage serves POST /api/assistant/peers/group/message.
// The roster comes from the locally persisted group event, never from the
// request, so a caller cannot add a node to somebody else's group.
func (h *handler) assistantSendPeerGroupMessage(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database unavailable"))
		return
	}
	var req struct {
		GroupID string `json:"group_id"`
		Text    string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	groupID := strings.TrimSpace(req.GroupID)
	text := strings.TrimSpace(req.Text)
	if groupID == "" || text == "" {
		writeErr(w, http.StatusBadRequest, errors.New("group_id and text are required"))
		return
	}
	var title, membersJSON string
	err := h.db.QueryRowContext(r.Context(), `
		SELECT title, members_json FROM peer_group_events
		WHERE group_id=? AND visibility='shared'
		ORDER BY sent_at DESC, received_at DESC LIMIT 1`, groupID,
	).Scan(&title, &membersJSON)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, http.StatusNotFound, errors.New("unknown peer group"))
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	var members []string
	if err := json.Unmarshal([]byte(membersJSON), &members); err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("stored group roster is invalid"))
		return
	}
	localID := h.localNodeID()
	if !containsString(members, localID) {
		writeErr(w, http.StatusForbidden, errors.New("this node is not a group member"))
		return
	}
	event, err := h.persistPeerGroupEvent(r.Context(), bus.PeerGroupEvent{
		GroupID: groupID, Kind: bus.PeerGroupKindMessage, MessageID: "msg-" + uuid.NewString(),
		Title: title, Text: text, Members: members, Visibility: "shared",
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	sent, pending := h.fanOutPeerGroupEvent(r.Context(), event)
	if h.sessions != nil {
		if list, lerr := h.sessions.List(); lerr == nil {
			for _, sess := range list {
				if sess.PeerGroupID != groupID {
					continue
				}
				_, _ = h.sessions.AppendTurn(sess.ID, sessions.Turn{
					Role: "user", Text: text, Kind: "answer",
					IdempotencyKey: "peer_group:message:" + event.MessageID, TS: event.SentAt,
				})
				break
			}
		}
	}
	writeJSON(w, map[string]any{
		"ok": true, "group_id": groupID, "message_id": event.MessageID,
		"sent_peers": sent, "pending_peers": pending,
	})
}

func (h *handler) meshGroupMembers(ctx context.Context, localID string, requested []string) ([]string, error) {
	want := map[string]bool{}
	for _, id := range requested {
		if id = strings.TrimSpace(id); id != "" && id != localID {
			want[id] = true
		}
	}
	rows, err := h.db.QueryContext(ctx, `
		SELECT id FROM employee_cache
		WHERE id != ?
		ORDER BY last_seen DESC LIMIT 50`, localID)
	if err != nil {
		return nil, err
	}
	candidates := []string{}
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil {
			continue
		}
		id = strings.TrimSpace(id)
		if id != "" {
			candidates = append(candidates, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	out := []string{}
	hints := h.peerTrustHints()
	for _, id := range candidates {
		if len(want) > 0 && !want[id] {
			continue
		}
		if core.ResolvePeerTrust(ctx, h.db, id, hints) != trust.Mesh {
			continue
		}
		out = append(out, id)
	}
	return out, nil
}

func (h *handler) peerTrustHints() map[string]string {
	var hints map[string]string
	h.readCfg(func(c *config.Config) {
		if c != nil {
			hints = c.Network.PeerTrustHints()
		}
	})
	return hints
}

func (h *handler) persistPeerGroupEvent(ctx context.Context, event bus.PeerGroupEvent) (bus.PeerGroupEvent, error) {
	localID := h.localNodeID()
	localName, _ := h.peerProfile(ctx, localID)
	event.FromPeerID = localID
	event.FromName = localName
	if event.SentAt <= 0 {
		event.SentAt = time.Now().UTC().Unix()
	}
	event.Visibility = "shared"
	event.EventHash = bus.ComputePeerGroupEventHash(event)
	if err := bus.ValidatePeerGroupEvent(event, time.Now().UTC().Unix()); err != nil {
		return bus.PeerGroupEvent{}, err
	}
	if !containsString(event.Members, localID) {
		return bus.PeerGroupEvent{}, bus.ErrPeerGroupInvalid
	}
	if security.ClassifySensitivity(event.Title) == security.SensitivityS0 ||
		security.ClassifySensitivity(event.Text) == security.SensitivityS0 {
		return bus.PeerGroupEvent{}, security.ErrS0Blocked
	}
	if err := memory.AssertNoPrivate([]memory.OutboundRow{{
		Kind: "peer_group", ID: event.EventHash, Visibility: memory.VisibilityShared,
		Content: event.Title + "\n" + event.Text,
	}}); err != nil {
		return bus.PeerGroupEvent{}, err
	}
	members, _ := json.Marshal(event.Members)
	_, err := h.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO peer_group_events(
			event_hash, group_id, kind, message_id, from_peer_id, from_name,
			title, text, members_json, sent_at, received_at, visibility
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		event.EventHash, event.GroupID, event.Kind, event.MessageID, event.FromPeerID, event.FromName,
		event.Title, event.Text, string(members), event.SentAt, time.Now().UTC().Unix(), event.Visibility,
	)
	return event, err
}

func (h *handler) fanOutPeerGroupEvent(ctx context.Context, event bus.PeerGroupEvent) (sent, pending []string) {
	sent, pending = []string{}, []string{}
	localID := h.localNodeID()
	for _, member := range event.Members {
		member = strings.TrimSpace(member)
		if member == "" || member == localID {
			continue
		}
		if err := proactive.CheckConfirmedPeerGroup(member, event.Title+"\n"+event.Text); err != nil {
			pending = append(pending, member)
			continue
		}
		n, err := h.dispatchOutboundPeerGroupEvent(ctx, event, member)
		if err != nil || n == 0 {
			pending = append(pending, member)
			continue
		}
		sent = append(sent, member)
	}
	return sent, pending
}

func (h *handler) dispatchOutboundPeerGroupEvent(ctx context.Context, event bus.PeerGroupEvent, target string) (int, error) {
	var n int
	var err error
	if h.onPeerGroupSend != nil {
		n, err = h.onPeerGroupSend(ctx, event, target)
	} else if eng := h.currentEngine(); eng != nil {
		n, err = eng.BroadcastPeerGroupEvent(ctx, event, target)
	}
	if err != nil {
		return n, err
	}
	if n == 0 {
		return 0, proactive.ErrPeerUnavailable
	}
	return n, nil
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func (h *handler) dispatchOutboundPeerNote(ctx context.Context, note bus.PeerNote, target string) (int, error) {
	if err := proactive.CheckConfirmedPeerNote(target, note.Summary); err != nil {
		return 0, err
	}
	var n int
	var err error
	if h.onPeerNoteSend != nil {
		n, err = h.onPeerNoteSend(ctx, note, target)
	} else if eng := h.currentEngine(); eng != nil {
		n, err = eng.BroadcastPeerNote(ctx, note, target)
	}
	if err != nil {
		return n, err
	}
	if n == 0 {
		return 0, proactive.ErrPeerUnavailable
	}
	return n, nil
}

// assistantUpdateJournal serves PUT /api/assistant/journal — allows the user to
// edit any daily/monthly/yearly journal entry on the audit panel so biased
// observations are corrected before dream consolidation.
func (h *handler) assistantUpdateJournal(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Granularity string `json:"granularity"`
		PeriodKey   string `json:"period_key"`
		Content     string `json:"content"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	js, _ := h.journalStore()
	if err := js.UpdateEntry(req.Granularity, req.PeriodKey, req.Content); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// assistantDeleteJournal serves DELETE /api/assistant/journal — deletes a
// journal entry from the local audit panel.
func (h *handler) assistantDeleteJournal(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Granularity string `json:"granularity"`
		PeriodKey   string `json:"period_key"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req)
	}
	if req.Granularity == "" {
		req.Granularity = r.URL.Query().Get("granularity")
	}
	if req.PeriodKey == "" {
		req.PeriodKey = r.URL.Query().Get("period_key")
	}
	js, _ := h.journalStore()
	if err := js.DeleteEntry(req.Granularity, req.PeriodKey); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// assistantParseCalendarImage serves POST /api/assistant/calendar/parse-image —
// runs multimodal schedule recognition over a screenshot image (base64 JSON)
// and stores linked human_block/agent_block rows in calendar_events.
func (h *handler) assistantParseCalendarImage(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database unavailable"))
		return
	}
	var req struct {
		ImageBase64 string `json:"image_base64"`
		BundleID    string `json:"bundle_id,omitempty"`
		OwnerPeerID string `json:"owner_peer_id,omitempty"`
		Visibility  string `json:"visibility,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	b64 := strings.TrimSpace(req.ImageBase64)
	if idx := strings.Index(b64, ","); idx >= 0 && strings.HasPrefix(b64, "data:") {
		b64 = b64[idx+1:]
	}
	imgBytes, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(imgBytes) == 0 {
		writeErr(w, http.StatusBadRequest, errors.New("invalid base64 image payload"))
		return
	}
	var autoCfg config.AutonomyConfig
	h.readCfg(func(c *config.Config) {
		if c != nil {
			autoCfg = c.Assistant.Autonomy
			autoCfg.NormalizeForModels(c.Models)
		}
	})
	rec, rerr := h.resolveImageRecognizer()
	if rerr != nil {
		writeErr(w, http.StatusBadRequest, rerr)
		return
	}
	mmRouter := proactive.NewModelRouter(h.db, autoCfg, nil, nil, time.Now)
	if berr := mmRouter.CheckMultimodalBudget(r.Context(), 1500); berr != nil {
		writeErr(w, http.StatusTooManyRequests, berr)
		return
	}
	events, err := proactive.ParseScheduleImage(r.Context(), imgBytes, time.Now(), rec)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	mmRouter.RecordMultimodalUsage(security.WithEgressSourceIfAbsent(r.Context(), security.EgressSource{Kind: "chat", ID: "schedule_image"}), "multimodal", "schedule_image", 1500, security.SensitivityS2, false)
	cs := proactive.NewCalendarStore(h.db).WithOrigin(h.localNodeID())
	owner := strings.TrimSpace(req.OwnerPeerID)
	if owner == "" {
		owner = h.localNodeID()
	}
	switch req.Visibility {
	case "private":
		cs.WithOrigin("")
		owner = h.localNodeID()
	case "", "personal_circle":
	default:
		writeErr(w, http.StatusBadRequest, errors.New("unknown schedule visibility"))
		return
	}
	bundleID := strings.TrimSpace(req.BundleID)
	if bundleID == "" {
		bundleID = "bnd-" + uuid.NewString()
	}
	saved, conflicts, err := cs.SaveSchedule(r.Context(), events, bundleID, owner)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	for i := range saved {
		saved[i].OccurrenceKey = saved[i].DeliveryKey()
	}
	writeJSON(w, map[string]any{"ok": true, "bundle_id": bundleID, "events": saved, "conflicts": conflicts})
}

func (h *handler) resolveImageRecognizer() (proactive.ImageScheduleRecognizer, error) {
	if h.imageRecognizer != nil {
		return h.imageRecognizer, nil
	}
	var chosen config.ModelConfig
	found := false
	h.readCfg(func(c *config.Config) {
		if c == nil {
			return
		}
		if pool, ok := c.Assistant.Autonomy.ModelPools["multimodal"]; ok && len(pool.Members) > 0 {
			avail := make([]string, 0, len(c.Models))
			byName := make(map[string]config.ModelConfig, len(c.Models))
			for _, m := range c.Models {
				n := strings.TrimSpace(m.Name)
				if n == "" {
					n = strings.TrimSpace(m.Model)
				}
				if n != "" {
					avail = append(avail, n)
					byName[n] = m
				}
			}
			if picked, ok := pool.PickWithCapabilities(avail, []string{"vision"}, nil); ok {
				if mc, exists := byName[picked]; exists {
					chosen = mc
					found = true
					return
				}
			}
			if picked, ok := pool.Pick(avail, nil); ok {
				if mc, exists := byName[picked]; exists {
					chosen = mc
					found = true
					return
				}
			}
		}
		if strings.TrimSpace(c.Model.Model) != "" && (strings.TrimSpace(c.Model.APIKey) != "" || c.Model.NoAuth) {
			chosen = c.Model
			found = true
		}
	})
	if !found {
		return nil, errors.New("no multimodal vision model configured")
	}
	return panelVisionRecognizer{cfg: chosen, loc: h.locale()}, nil
}

type panelVisionRecognizer struct {
	cfg config.ModelConfig
	loc i18n.Locale
}

func (v panelVisionRecognizer) RecognizeSchedule(ctx context.Context, img []byte) (string, error) {
	baseURL := strings.TrimRight(commander.EffectiveBaseURL(v.cfg), "/")
	if baseURL == "" {
		return "", errors.New("multimodal recognizer: empty model endpoint")
	}
	mime := "image/png"
	if len(img) >= 3 && img[0] == 0xff && img[1] == 0xd8 && img[2] == 0xff {
		mime = "image/jpeg"
	} else if len(img) >= 12 && string(img[:4]) == "RIFF" && string(img[8:12]) == "WEBP" {
		mime = "image/webp"
	}
	dataURI := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(img)
	payload, err := json.Marshal(map[string]any{
		"model": v.cfg.Model,
		"messages": []map[string]any{{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": i18n.T(v.loc, "partner.vision.schedulePrompt")},
				{"type": "image_url", "image_url": map[string]any{"url": dataURI}},
			},
		}},
	})
	if err != nil {
		return "", err
	}
	endpoint := baseURL
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint += "/chat/completions"
	}
	if err := checkCustomBaseURL(endpoint); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := strings.TrimSpace(v.cfg.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	cl := newGuardedHTTPClient(25 * time.Second)
	resp, err := cl.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("multimodal recognizer HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed.Choices) == 0 {
		return "", errors.New("multimodal recognizer: invalid completion response")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
}

func (h *handler) panelPersuader() *proactive.Persuader {
	h.persuadeMu.Lock()
	defer h.persuadeMu.Unlock()
	if h.persuaderInst == nil {
		h.persuaderInst = proactive.NewPersuader(h.db, func(ctx context.Context, peerID, summary string) error {
			now := time.Now().UTC().Unix()
			localID := h.localNodeID()
			localName := core.DefaultDisplayName
			_ = h.db.QueryRowContext(ctx,
				`SELECT display_name FROM node_profile WHERE node_id = ?`, localID,
			).Scan(&localName)
			if strings.TrimSpace(localName) == "" {
				localName = core.DefaultDisplayName
			}
			note := bus.PeerNote{
				EventHash:  bus.ComputePeerNoteHash(summary),
				FromPeerID: localID,
				FromName:   localName,
				Summary:    strings.TrimSpace(summary),
				Importance: 3,
				Hops:       0,
				TTL:        now + int64((24 * time.Hour).Seconds()),
				Visibility: string(memory.VisibilityPersonalCircle),
			}
			if err := bus.ValidatePeerNoteForSend(note, now); err != nil {
				return err
			}
			if err := memory.AssertNoPrivate([]memory.OutboundRow{{
				Kind:       "persuasion_peer_note",
				ID:         note.EventHash,
				Visibility: memory.VisibilityPersonalCircle,
				Content:    note.Summary,
			}}); err != nil {
				return err
			}
			_, err := h.dispatchOutboundPeerNote(ctx, note, peerID)
			return err
		})
	}
	return h.persuaderInst
}

// assistantPersuadePropose serves POST /api/assistant/persuade/propose — creates
// a deterministically redacted persuasion proposal for a private memory without
// sending anything over the network.
func (h *handler) assistantPersuadePropose(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database unavailable"))
		return
	}
	var req struct {
		EntryID  string `json:"entry_id"`
		PeerID   string `json:"peer_id"`
		PeerName string `json:"peer_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	prop, err := h.panelPersuader().Propose(r.Context(), strings.TrimSpace(req.EntryID), strings.TrimSpace(req.PeerID), strings.TrimSpace(req.PeerName))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "proposal": prop})
}

// assistantPersuadeConfirm serves POST /api/assistant/persuade/confirm — sends
// the redacted copy ONLY after explicit user consent.
func (h *handler) assistantPersuadeConfirm(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database unavailable"))
		return
	}
	var req struct {
		Digest       string `json:"digest"`
		PersuasionID string `json:"persuasion_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	if err := h.panelPersuader().Confirm(r.Context(), strings.TrimSpace(req.PersuasionID), req.Digest); err != nil {
		if errors.Is(err, proactive.ErrPeerUnavailable) {
			writeErr(w, http.StatusServiceUnavailable, err)
			return
		}
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "sent": true})
}

// assistantPersuadeReject serves POST /api/assistant/persuade/reject.
func (h *handler) assistantPersuadeReject(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database unavailable"))
		return
	}
	var req struct {
		PersuasionID string `json:"persuasion_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	if err := h.panelPersuader().Reject(r.Context(), strings.TrimSpace(req.PersuasionID)); err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (h *handler) assistantPendingPreviews(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, 503, errors.New("database unavailable"))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	items, err := h.panelPersuader().Pending(r.Context())
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, items)
}
