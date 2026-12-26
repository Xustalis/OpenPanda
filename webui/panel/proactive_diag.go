// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/notify"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/webui/push"
	"github.com/google/uuid"
)

// notifyOSAsync is a package hook so tests can assert the test-message path
// without popping real desktop notifications.
var notifyOSAsync = notify.OSAsync

// assistantProactiveDiagnostics serves GET /api/assistant/proactive/diagnostics
// — explains why Panda is or is not reaching out right now, using the same
// gates RunOnce applies, plus the delivery channel state.
func (h *handler) assistantProactiveDiagnostics(w http.ResponseWriter, r *http.Request) {
	if h.db == nil || h.sessions == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database or sessions unavailable"))
		return
	}
	var auto config.AutonomyConfig
	var modelCount int
	var localeStr string
	var pushEnabled bool
	h.readCfg(func(c *config.Config) {
		if c == nil {
			return
		}
		auto = c.Assistant.Autonomy
		auto.NormalizeForModels(c.Models)
		modelCount = len(c.Models)
		localeStr = c.UI.Locale
		pushEnabled = c.Push.Enabled
	})
	qs, qe := auto.Outreach.EffectiveQuietHours()
	runner := proactive.NewInnerMindRunner(h.db, proactive.InnerMindRunnerConfig{
		Sessions:        h.sessions,
		NodeID:          h.localNodeID(),
		Locale:          localeStr,
		QuietStartHour:  qs,
		QuietEndHour:    qe,
		ResolveAutonomy: func() config.AutonomyConfig { return auto },
	})
	diag := runner.Diagnose(r.Context())
	if modelCount == 0 {
		diag.Reasons = append([]proactive.SilenceReason{{Code: "no_model", Blocking: true}}, diag.Reasons...)
		diag.CanSpeak = false
	}
	autonomy := proactive.ExplainAutonomy(r.Context(), h.db, auto, time.Now())
	if modelCount == 0 {
		autonomy.Blockers = append([]proactive.DiscoveryBlocker{{Code: "no_model", Detail: "no model is registered"}}, autonomy.Blockers...)
	}
	var subscriptions int
	if err := h.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM push_subscriptions`).Scan(&subscriptions); err != nil {
		subscriptions = 0
	}
	runnerActive := false
	var lastHeartbeat int64
	if err := h.db.QueryRowContext(r.Context(), `SELECT COALESCE(MAX(last_heartbeat_at), 0) FROM brain_lease`).Scan(&lastHeartbeat); err == nil && lastHeartbeat > 0 {
		runnerActive = time.Now().Unix()-lastHeartbeat <= int64(core.DefaultBrainOfflineAfter/time.Second)
	}
	imBindings := 0
	if h.db != nil {
		_ = h.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM channel_bindings WHERE revoked_at = 0 AND external_chat_id != ''`).Scan(&imBindings)
	}
	writeJSON(w, map[string]any{
		"ok":          true,
		"diagnostics": diag,
		"autonomy":    autonomy,
		"delivery": map[string]any{
			"os_notify":          notify.Supported(),
			"push_enabled":       pushEnabled && h.push != nil,
			"push_subscriptions": subscriptions,
			"runner_active":      runnerActive,
			"im_enabled":         auto.Outreach.IMEnabled,
			"im_bindings":        imBindings,
		},
	})
}

// assistantProactiveReachNow serves POST /api/assistant/proactive/reach-now —
// a user-triggered test message that exercises the full delivery path
// (primary partner turn, unread badge, OS notification, Web Push when
// configured). It spends no model tokens and ignores tempo/quiet hours, but
// respects the global pause switch.
func (h *handler) assistantProactiveReachNow(w http.ResponseWriter, r *http.Request) {
	if h.db == nil || h.sessions == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database or sessions unavailable"))
		return
	}
	ctx := r.Context()
	if paused, err := proactive.NewLoopStore(h.db).IsGlobalPaused(ctx); err == nil && paused {
		writeErr(w, http.StatusConflict, errors.New("proactive is paused; resume it before sending a test message"))
		return
	}
	title := core.DefaultDisplayName
	var name string
	if err := h.db.QueryRowContext(ctx, `SELECT display_name FROM node_profile WHERE node_id = ?`, h.localNodeID()).Scan(&name); err == nil && strings.TrimSpace(name) != "" {
		title = strings.TrimSpace(name)
	}
	sess, err := h.sessions.EnsurePrimaryPartner(title)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	var localeStr string
	h.readCfg(func(c *config.Config) {
		if c != nil {
			localeStr = c.UI.Locale
		}
	})
	loc := i18n.Parse(localeStr)
	if loc == "" {
		loc = i18n.Detect()
	}
	text := i18n.T(loc, "partner.reachNow")
	var replies []string
	for _, k := range []string{"partner.reply.test.1", "partner.reply.test.2"} {
		if v := strings.TrimSpace(i18n.T(loc, k)); v != "" && v != k {
			replies = append(replies, v)
		}
	}
	turn := sessions.Turn{
		Role:             "assistant",
		Text:             text,
		Kind:             "answer",
		SourceName:       "reach-now",
		Urgency:          "gentle",
		Category:         "test",
		SuggestedReplies: replies,
		IdempotencyKey:   "proactive:test:" + uuid.NewString(),
		TS:               time.Now().Unix(),
	}
	updated, err := h.sessions.AppendProactiveTurn(sess.ID, turn)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	notifyOSAsync("OpenPanda · "+title, text)
	imSent := h.BroadcastProactiveTurn(ctx, updated, turn, true)
	if h.push != nil {
		svc := h.push
		go func() {
			pctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = svc.Notify(pctx, push.Notification{
				Title: "OpenPanda", Body: text, ID: turn.IdempotencyKey,
				Icon: "/icons/icon-192.png", Badge: "/icons/badge-72.png",
			})
		}()
	}
	writeJSON(w, map[string]any{"ok": true, "session_id": updated.ID, "turn": turn, "im_sent": imSent})
}
