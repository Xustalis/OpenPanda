// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/cognition"
	"github.com/Xustalis/OpenPanda/internal/innerlife"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/security"
)

func (h *handler) vaultRoot() string {
	h.cfgMu.RLock()
	defer h.cfgMu.RUnlock()
	if h.cfg != nil && strings.TrimSpace(h.cfg.Storage.MemoryPath) != "" {
		return filepath.Join(filepath.Dir(h.cfg.Storage.MemoryPath), "vault")
	}
	return filepath.Join(".", "vault")
}

// assistantPulse serves GET /api/assistant/pulse — the unified Today's Pulse
// snapshot embedded natively into the Assistant-First primary view.
func (h *handler) assistantPulse(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	ctx := r.Context()
	loop := proactive.NewLoopStore(h.db)
	paused, _ := loop.IsGlobalPaused(ctx)
	cards, _ := loop.ListPendingCards(ctx, 12)
	if cards == nil {
		cards = []proactive.ProactiveCard{}
	}

	twin := cognition.NewTwinStore(h.db)
	rhythm, _ := twin.GetEnergyRhythm(ctx)
	schedule := proactive.BuildDailySchedule(time.Now(), nil, rhythm, nil)
	if schedule == nil {
		schedule = []proactive.ScheduleBlock{}
	}

	lt := memory.NewLongTermStore(h.db)
	captures, _ := lt.RecentEpisodes(ctx, 8)
	if captures == nil {
		captures = []memory.Episode{}
	}

	bm := proactive.NewBudgetManager(h.db)
	orgSt, _ := bm.Status(ctx, proactive.BucketOrganize)
	workSt, _ := bm.Status(ctx, proactive.BucketWork)

	egress, _ := security.NewEgressLedger(h.db).SummaryLastDays(ctx, 30)
	if egress == nil {
		egress = []security.EgressProviderSummary{}
	}

	emotions, _ := innerlife.NewStore(h.db).Snapshot(ctx)
	if emotions == nil {
		emotions = []innerlife.EmotionLevel{}
	}

	writeJSON(w, map[string]any{
		"paused":          paused,
		"cards":           cards,
		"schedule":        schedule,
		"recent_captures": captures,
		"budgets":         []proactive.BucketStatus{orgSt, workSt},
		"egress_summary":  egress,
		"innerlife":       emotions,
	})
}

// assistantCapture serves POST /api/assistant/capture — 0.5s instant capture
// into immutable memory_events + memory_episodes (S0 secrets blocked).
func (h *handler) assistantCapture(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	text := strings.TrimSpace(body.Text)
	if text == "" {
		writeErr(w, http.StatusBadRequest, errors.New("capture text must not be empty"))
		return
	}

	lt := memory.NewLongTermStore(h.db)
	payloadJSON, _ := json.Marshal(map[string]string{"text": text})
	ev, err := lt.AppendEvent(r.Context(), "quick_capture", "user", "user_direct", string(payloadJSON))
	if err != nil {
		if errors.Is(err, security.ErrS0Blocked) {
			writeErr(w, http.StatusUnprocessableEntity, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	ep, err := lt.RecordEpisode(r.Context(), memory.Episode{
		Granularity:    "capture",
		Summary:        text,
		SourceEventIDs: `["` + ev.EventID + `"]`,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "event_id": ev.EventID, "episode": ep})
}

// assistantSetPaused serves POST /api/assistant/proactive/pause.
func (h *handler) assistantSetPaused(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		Paused bool `json:"paused"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := proactive.NewLoopStore(h.db).SetGlobalPaused(r.Context(), body.Paused); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "paused": body.Paused})
}

// assistantCorrect serves POST /api/assistant/proactive/correct (1-line NL correction).
func (h *handler) assistantCorrect(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	msg, err := proactive.NewLoopStore(h.db).ApplyNLCorrection(r.Context(), body.Text)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "message": msg})
}

// assistantResolveCard serves POST /api/assistant/cards/{id}/accept|dismiss.
func (h *handler) assistantResolveCard(status string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.db == nil {
			writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
			return
		}
		id := strings.TrimSpace(r.PathValue("id"))
		if err := proactive.NewLoopStore(h.db).ResolveCard(r.Context(), id, status); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "card_id": id, "status": status})
	}
}

// assistantVault serves GET /api/assistant/vault (lists the 5 open Vault profiles).
func (h *handler) assistantVault(w http.ResponseWriter, r *http.Request) {
	v := memory.NewVault(h.vaultRoot())
	profiles, err := v.ListProfiles()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"root": v.Root(), "profiles": profiles})
}
