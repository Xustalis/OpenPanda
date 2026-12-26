// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/channel"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	projectstore "github.com/Xustalis/OpenPanda/internal/projects"
	"github.com/Xustalis/OpenPanda/internal/sessions"
)

type channelQRSession struct {
	ID        string
	Platform  string
	Token     string // qrcode (weixin) or device_code (feishu)
	BaseOrDom string // base_url (weixin) or domain (feishu)
	ExpiresAt time.Time
}

type channelConfigView struct {
	Enabled bool `json:"enabled"`
	Weixin  struct {
		Enabled     bool   `json:"enabled"`
		BotID       string `json:"bot_id"`
		OwnerUserID string `json:"owner_user_id"`
		HasToken    bool   `json:"has_token"`
	} `json:"weixin"`
	Feishu struct {
		Enabled   bool   `json:"enabled"`
		AppID     string `json:"app_id"`
		Domain    string `json:"domain"`
		HasSecret bool   `json:"has_secret"`
	} `json:"feishu"`
	WeCom struct {
		Enabled           bool   `json:"enabled"`
		CorpID            string `json:"corp_id"`
		AgentID           int    `json:"agent_id"`
		CallbackListen    string `json:"callback_listen"`
		CallbackPath      string `json:"callback_path"`
		HasSecret         bool   `json:"has_secret"`
		HasToken          bool   `json:"has_token"`
		HasEncodingAESKey bool   `json:"has_encoding_aes_key"`
	} `json:"wecom"`
	QQ struct {
		Enabled   bool   `json:"enabled"`
		AppID     string `json:"app_id"`
		Sandbox   bool   `json:"sandbox"`
		HasSecret bool   `json:"has_secret"`
	} `json:"qq"`
	DingTalk struct {
		Enabled   bool   `json:"enabled"`
		ClientID  string `json:"client_id"`
		HasSecret bool   `json:"has_secret"`
	} `json:"dingtalk"`
	Telegram struct {
		Enabled  bool `json:"enabled"`
		HasToken bool `json:"has_token"`
	} `json:"telegram"`
}

func redactChannelsConfig(ch config.ChannelsConfig) channelConfigView {
	var v channelConfigView
	v.Enabled = ch.Enabled

	v.Weixin.Enabled = ch.Weixin.Enabled
	v.Weixin.BotID = ch.Weixin.BotID
	v.Weixin.OwnerUserID = ch.Weixin.OwnerUserID
	v.Weixin.HasToken = strings.TrimSpace(ch.Weixin.BotToken) != ""

	v.Feishu.Enabled = ch.Feishu.Enabled
	v.Feishu.AppID = ch.Feishu.AppID
	v.Feishu.Domain = ch.Feishu.Domain
	v.Feishu.HasSecret = strings.TrimSpace(ch.Feishu.AppSecret) != ""

	v.WeCom.Enabled = ch.WeCom.Enabled
	v.WeCom.CorpID = ch.WeCom.CorpID
	v.WeCom.AgentID = ch.WeCom.AgentID
	v.WeCom.CallbackListen = ch.WeCom.CallbackListen
	v.WeCom.CallbackPath = ch.WeCom.CallbackPath
	v.WeCom.HasSecret = strings.TrimSpace(ch.WeCom.Secret) != ""
	v.WeCom.HasToken = strings.TrimSpace(ch.WeCom.Token) != ""
	v.WeCom.HasEncodingAESKey = strings.TrimSpace(ch.WeCom.EncodingAESKey) != ""

	v.QQ.Enabled = ch.QQ.Enabled
	v.QQ.AppID = ch.QQ.AppID
	v.QQ.Sandbox = ch.QQ.Sandbox
	v.QQ.HasSecret = strings.TrimSpace(ch.QQ.AppSecret) != ""

	v.DingTalk.Enabled = ch.DingTalk.Enabled
	v.DingTalk.ClientID = ch.DingTalk.ClientID
	v.DingTalk.HasSecret = strings.TrimSpace(ch.DingTalk.ClientSecret) != ""

	v.Telegram.Enabled = ch.Telegram.Enabled
	v.Telegram.HasToken = strings.TrimSpace(ch.Telegram.BotToken) != ""
	return v
}

// panelChannelSink bridges mobile IM messages directly into the live panel
// askengine and SQLite store so scanning a QR code in `panda web` works
// immediately without restarting a separate daemon.
type panelChannelSink struct {
	h *handler
}

func (s *panelChannelSink) Ask(ctx context.Context, sessionID, text string, _ []string, onProgress func(channel.AskProgress)) (string, error) {
	loc := s.h.locale()
	eng := s.h.currentEngine()
	if eng == nil {
		return "", errors.New(i18n.T(loc, "channel.err.noModel"))
	}
	res, err := eng.AskTurnsScoped(ctx, nil, text, askengine.AskScope{SessionID: sessionID}, false, askengine.StreamCallbacks{
		OnProgress: func(ev askengine.Progress) {
			if onProgress != nil {
				onProgress(channel.AskProgress{Phase: string(ev.Kind), Note: ev.Detail})
			}
		},
	})
	if err != nil {
		return "", err
	}
	if res == nil {
		return "(no output)", nil
	}
	if strings.TrimSpace(res.Answer) != "" {
		return res.Answer, nil
	}
	if res.TaskID != "" {
		return i18n.Tf(loc, "channel.reply.submitted", "id", res.TaskID), nil
	}
	return i18n.T(loc, "channel.reply.done"), nil
}

func (s *panelChannelSink) ResolveApproval(ctx context.Context, taskID, action, scope string) (string, error) {
	loc := s.h.locale()
	if s.h.store == nil {
		return "", errors.New("task store not attached")
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return "", errors.New("task id is required")
	}
	action = strings.ToLower(strings.TrimSpace(action))
	scope = strings.ToLower(strings.TrimSpace(scope))
	if scope != "" && scope != projectstore.ScopeOnce {
		if err := projectstore.ValidateApprovalScope(scope); err != nil {
			return "", err
		}
	}
	eng := s.h.currentEngine()
	remember := func(decision string) {
		if eng == nil || scope == "" || scope == projectstore.ScopeOnce {
			return
		}
		if t, err := s.h.store.Get(ctx, taskID); err == nil {
			_ = eng.RememberApproval(t.SessionID, t.Project, scope, decision)
		}
	}
	switch action {
	case "reject":
		if eng != nil {
			if err := eng.RejectTask(ctx, taskID, "rejected from mobile channel"); err != nil {
				return "", err
			}
		} else {
			if err := s.h.store.Reject(ctx, taskID, "rejected from mobile channel"); err != nil {
				return "", err
			}
		}
		remember(projectstore.DecisionDeny)
		return i18n.Tf(loc, "channel.reply.rejected", "id", taskID), nil
	case "approve", "":
		disposition, err := s.h.store.ApprovalDisposition(ctx, taskID)
		if err != nil {
			return "", err
		}
		switch disposition {
		case core.ApprovalNeedsChangedInput:
			return "", core.ErrApprovalNeedsChangedInput
		case core.ApprovalSelfMerge:
			if s.h.sidecar {
				return "", errors.New("self-merge proposals must be approved with `panda approve`")
			}
		case core.ApprovalResumeExecution:
			if _, q := s.h.parkedQuestion(ctx, taskID); q != "" {
				return "", errors.New("this task is waiting on an answer")
			}
		case core.ApprovalAcceptWork:
			cur, gerr := s.h.store.Get(ctx, taskID)
			if gerr != nil {
				return "", gerr
			}
			if err := cur.ObjectiveApprovalError(); err != nil {
				return "", err
			}
			if cur.NeedsFollowup() {
				return "", core.ErrApprovalNeedsFollowup
			}
		}
		remember(projectstore.DecisionApprove)
		if disposition == core.ApprovalAcceptWork {
			if eng != nil {
				out := eng.ResumeApproved(ctx, taskID, "", askengine.StreamCallbacks{})
				if out == nil {
					return "", errors.New("approve failed")
				}
				if out.TaskState != core.StateDone {
					if out.Stderr != "" {
						return "", errors.New(out.Stderr)
					}
					return "", fmt.Errorf("approve failed: state=%s", out.TaskState)
				}
			} else {
				if err := s.h.store.Approve(ctx, taskID); err != nil {
					return "", err
				}
			}
			return i18n.Tf(loc, "channel.reply.approved", "id", taskID), nil
		}
		if eng == nil {
			return "", errors.New("task execution engine is unavailable")
		}
		if out := eng.ResumeApproved(ctx, taskID, "", askengine.StreamCallbacks{}); out == nil {
			return "", errors.New("approve failed")
		}
		return i18n.Tf(loc, "channel.reply.approved", "id", taskID), nil
	default:
		return "", fmt.Errorf("unsupported approval action %q", action)
	}
}

func (s *panelChannelSink) StatusSummary(ctx context.Context) (string, error) {
	loc := s.h.locale()
	if s.h.db == nil {
		return i18n.T(loc, "channel.status.online"), nil
	}
	var queued, running, review int
	_ = s.h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE state = 'queued'`).Scan(&queued)
	_ = s.h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE state = 'running'`).Scan(&running)
	_ = s.h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE state = 'review'`).Scan(&review)
	name := "OpenPanda"
	s.h.readCfg(func(c *config.Config) {
		if c.Node.Name != "" {
			name = c.Node.Name
		}
	})
	return i18n.Tf(loc, "channel.status.summary",
		"name", name,
		"running", strconv.Itoa(running),
		"queued", strconv.Itoa(queued),
		"review", strconv.Itoa(review),
	), nil
}

func (s *panelChannelSink) NodesSummary(ctx context.Context) (string, error) {
	loc := s.h.locale()
	if s.h.db == nil {
		return i18n.T(loc, "channel.nodes.localOnline"), nil
	}
	rows, err := s.h.db.QueryContext(ctx, `SELECT node_id, name, status FROM nodes ORDER BY name`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, name, status string
		if rows.Scan(&id, &name, &status) == nil {
			lines = append(lines, fmt.Sprintf("- **%s** (`%s`) — %s", name, id, status))
		}
	}
	if len(lines) == 0 {
		return i18n.T(loc, "channel.nodes.localOnline"), nil
	}
	return strings.Join(lines, "\n"), nil
}

func (s *panelChannelSink) CancelSession(ctx context.Context, sessionID string) (string, error) {
	loc := s.h.locale()
	if s.h.store == nil {
		return i18n.T(loc, "channel.cancel.none"), nil
	}
	tasks, err := s.h.store.ListBySession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	eng := s.h.currentEngine()
	seen := make(map[string]bool)
	for _, t := range tasks {
		if seen[t.TaskID] || !core.CanTransition(t.State, core.StateCancelled) {
			continue
		}
		var ids []string
		var cerr error
		if eng != nil {
			ids, cerr = eng.CancelTask(ctx, t.TaskID)
		} else {
			ids, cerr = s.h.store.CancelCascade(ctx, t.TaskID)
		}
		if cerr != nil {
			if errors.Is(cerr, core.ErrConflict) || errors.Is(cerr, core.ErrIllegal) || errors.Is(cerr, sql.ErrNoRows) {
				continue
			}
			return "", cerr
		}
		for _, id := range ids {
			seen[id] = true
		}
		if len(ids) == 0 {
			seen[t.TaskID] = true
		}
	}
	if len(seen) == 0 {
		return i18n.T(loc, "channel.cancel.none"), nil
	}
	return i18n.Tf(loc, "channel.cancel.done", "count", strconv.Itoa(len(seen))), nil
}

func (s *panelChannelSink) TranscribeAudio(_ context.Context, _ string) (string, error) {
	return "", errors.New("audio transcription not configured")
}

// reloadChannelGateway hot-restarts the in-panel channel gateway so newly
// scanned or saved channels go live immediately with zero manual restart.
func (h *handler) reloadChannelGateway() {
	if h.db == nil || h.cfg == nil {
		return
	}
	var ch config.ChannelsConfig
	h.readCfg(func(c *config.Config) { ch = c.Channels })
	h.channelMu.Lock()
	defer h.channelMu.Unlock()

	if h.channelStop != nil {
		h.channelStop()
		h.channelStop = nil
		h.channelGW = nil
	}
	if !ch.Enabled || len(ch.ActivePlatforms()) == 0 {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	gw := channel.NewGateway(channel.NewStore(h.db), &panelChannelSink{h: h}, slog.Default())
	if channel.RegisterFromConfig(gw, ch) == 0 {
		cancel()
		return
	}
	h.channelGW = gw
	h.channelStop = cancel
	go func() {
		_ = gw.Start(ctx)
	}()
}

// pushChannelApproval forwards a task entering tier-2 review to all paired
// mobile IM accounts when the in-panel channel gateway is active.
func (h *handler) pushChannelApproval(tk core.Task) {
	h.channelMu.Lock()
	gw := h.channelGW
	h.channelMu.Unlock()
	if gw == nil {
		return
	}
	nodeName := "OpenPanda"
	h.readCfg(func(c *config.Config) {
		if c.Node.Name != "" {
			nodeName = c.Node.Name
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = gw.PushApproval(ctx, channel.ApprovalRequest{
		TaskID:   tk.TaskID,
		Title:    tk.Title,
		Summary:  tk.Intent,
		NodeName: nodeName,
	})
}

func hourInQuietWindow(hour, start, end int) bool {
	if start == end {
		return false
	}
	if start > end {
		return hour >= start || hour < end
	}
	return hour >= start && hour < end
}

// BroadcastProactiveTurn mirrors a Panda-initiated turn to paired IM bindings
// when assistant.autonomy.outreach.im_enabled is true and urgency meets the
// configured threshold. ignoreQuietHours is true only for explicit user tests.
func (h *handler) BroadcastProactiveTurn(ctx context.Context, sess *sessions.Session, turn sessions.Turn, ignoreQuietHours bool) int {
	h.channelMu.Lock()
	gw := h.channelGW
	h.channelMu.Unlock()
	if gw == nil || strings.TrimSpace(turn.Text) == "" {
		return 0
	}
	var outreach config.OutreachConfig
	h.readCfg(func(c *config.Config) {
		if c != nil {
			outreach = c.Assistant.Autonomy.Outreach
		}
	})
	if !outreach.AllowsIM(turn.Urgency) {
		return 0
	}
	if !ignoreQuietHours {
		qs, qe := outreach.EffectiveQuietHours()
		if hourInQuietWindow(time.Now().Hour(), qs, qe) {
			return 0
		}
	}
	partnerName := "Panda"
	if sess != nil && strings.TrimSpace(sess.Title) != "" {
		partnerName = strings.TrimSpace(sess.Title)
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return gw.BroadcastProactive(pctx, channel.ProactiveNotice{
		Key:         turn.IdempotencyKey,
		Body:        turn.Text,
		Category:    turn.Category,
		Urgency:     turn.Urgency,
		PartnerName: partnerName,
	}, outreach.IMPlatforms)
}

// persistChannels validates, saves config.yaml (when configPath is set), updates
// h.cfg.Channels, and hot-reloads the live channel gateway.
func (h *handler) persistChannels(next config.ChannelsConfig) error {
	if err := next.Validate(); err != nil {
		return err
	}
	if h.configPath != "" {
		if err := config.UpdateChannelsSection(h.configPath, next); err != nil {
			return err
		}
	}
	if err := h.mutateCfgErr(func(c *config.Config) error {
		c.Channels = next
		return nil
	}); err != nil {
		return err
	}
	h.reloadChannelGateway()
	return nil
}

// mutateChannels applies a read-modify-write update to c.Channels under the
// config write lock, persists to disk before committing in memory, and
// hot-reloads the live gateway outside the lock.
func (h *handler) mutateChannels(mutate func(*config.ChannelsConfig)) error {
	var next config.ChannelsConfig
	var mutated bool
	if err := h.mutateCfgErr(func(c *config.Config) error {
		mutated = true
		next = c.Channels
		mutate(&next)
		if err := next.Validate(); err != nil {
			return err
		}
		if h.configPath != "" {
			if err := config.UpdateChannelsSection(h.configPath, next); err != nil {
				return err
			}
		}
		c.Channels = next
		return nil
	}); err != nil {
		return err
	}
	if !mutated {
		mutate(&next)
		return h.persistChannels(next)
	}
	h.reloadChannelGateway()
	return nil
}

func (h *handler) requestLocale(r *http.Request) i18n.Locale {
	if loc := h.locale(); loc != "" {
		return loc
	}
	if r != nil {
		if loc := parseAcceptLanguage(r.Header.Get("Accept-Language")); loc != "" {
			return loc
		}
	}
	return i18n.English
}

// getChannels serves GET /api/channels — returns configured mobile IM
// platforms (with secrets redacted), live connection status, and bindings.
func (h *handler) getChannels(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	store := channel.NewStore(h.db)
	bindings, err := store.ListBindings(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	var ch config.ChannelsConfig
	h.readCfg(func(c *config.Config) { ch = c.Channels })
	platforms := ch.ActivePlatforms()
	if platforms == nil {
		platforms = []string{}
	}
	if bindings == nil {
		bindings = []channel.Binding{}
	}
	h.channelMu.Lock()
	var live []channel.DriverStatus
	if h.channelGW != nil {
		live = h.channelGW.Statuses()
	}
	h.channelMu.Unlock()
	if live == nil {
		live = []channel.DriverStatus{}
	}
	writeJSON(w, map[string]any{
		"enabled":   ch.Enabled,
		"platforms": platforms,
		"live":      live,
		"bindings":  bindings,
		"config":    redactChannelsConfig(ch),
	})
}

// startChannelQR serves POST /api/channels/qr/start — launches one-scan QR
// login for personal WeChat (iLink Bot API) or Feishu / Lark one-click bot
// registration.
func (h *handler) startChannelQR(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Platform string `json:"platform"` // weixin | feishu
		Domain   string `json:"domain"`   // feishu | lark
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	plat := strings.ToLower(strings.TrimSpace(req.Platform))
	sid := "qr_" + uuid.NewString()[:10]

	switch plat {
	case channel.PlatformWeixin:
		base := ""
		h.readCfg(func(c *config.Config) { base = c.Channels.Weixin.BaseURL })
		res, err := channel.StartWeixinQR(r.Context(), base)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
		h.saveQRSession(&channelQRSession{
			ID:        sid,
			Platform:  channel.PlatformWeixin,
			Token:     res.QRCode,
			BaseOrDom: res.BaseURL,
			ExpiresAt: time.Now().Add(5 * time.Minute),
		})
		writeJSON(w, map[string]any{
			"session_id": sid,
			"platform":   channel.PlatformWeixin,
			"qr_url":     res.QRURL,
			"qr_svg":     res.QRSVG,
			"expires_in": 300,
		})

	case channel.PlatformFeishu:
		dom := strings.TrimSpace(req.Domain)
		if dom == "" {
			dom = "feishu"
		}
		res, err := channel.StartFeishuQR(r.Context(), dom)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
		h.saveQRSession(&channelQRSession{
			ID:        sid,
			Platform:  channel.PlatformFeishu,
			Token:     res.DeviceCode,
			BaseOrDom: res.Domain,
			ExpiresAt: time.Now().Add(time.Duration(res.ExpiresIn) * time.Second),
		})
		writeJSON(w, map[string]any{
			"session_id": sid,
			"platform":   channel.PlatformFeishu,
			"qr_url":     res.VerifyURL,
			"qr_svg":     res.QRSVG,
			"interval":   res.Interval,
			"expires_in": res.ExpiresIn,
		})

	default:
		writeErr(w, http.StatusBadRequest, fmt.Errorf("qr login is supported for weixin and feishu (got %q)", plat))
	}
}

func (h *handler) saveQRSession(s *channelQRSession) {
	h.channelMu.Lock()
	defer h.channelMu.Unlock()
	if h.qrSessions == nil {
		h.qrSessions = make(map[string]*channelQRSession)
	}
	now := time.Now()
	for k, v := range h.qrSessions {
		if now.After(v.ExpiresAt) {
			delete(h.qrSessions, k)
		}
	}
	h.qrSessions[s.ID] = s
}

func (h *handler) getQRSession(id string) *channelQRSession {
	h.channelMu.Lock()
	defer h.channelMu.Unlock()
	if h.qrSessions == nil {
		return nil
	}
	return h.qrSessions[id]
}

func (h *handler) deleteQRSession(id string) {
	h.channelMu.Lock()
	defer h.channelMu.Unlock()
	delete(h.qrSessions, id)
}

// pollChannelQR serves GET /api/channels/qr/poll?session=<id> — checks scan
// status and, on confirmation, automatically saves credentials, pairs the
// scanning user as owner, and hot-starts the driver.
func (h *handler) pollChannelQR(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimSpace(r.URL.Query().Get("session"))
	sess := h.getQRSession(sid)
	if sess == nil || time.Now().After(sess.ExpiresAt) {
		writeJSON(w, map[string]any{"status": "expired"})
		return
	}

	switch sess.Platform {
	case channel.PlatformWeixin:
		st, err := channel.PollWeixinQR(r.Context(), sess.BaseOrDom, sess.Token)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
		if st.Status != "confirmed" {
			writeJSON(w, map[string]any{"status": st.Status})
			return
		}
		h.deleteQRSession(sid)
		baseURL := st.BaseURL
		if baseURL == "" {
			baseURL = sess.BaseOrDom
		}
		if err := h.mutateChannels(func(ch *config.ChannelsConfig) {
			ch.Enabled = true
			ch.Weixin = config.WeixinConfig{
				Enabled:     true,
				BotToken:    st.BotToken,
				BotID:       st.BotID,
				OwnerUserID: st.UserID,
				BaseURL:     baseURL,
			}
		}); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if h.db != nil && st.UserID != "" {
			_, _ = channel.NewStore(h.db).UpsertBinding(r.Context(), channel.PlatformWeixin, st.UserID, st.UserID, i18n.T(h.requestLocale(r), "channel.owner.weixin"))
		}
		writeJSON(w, map[string]any{
			"status":    "confirmed",
			"platform":  channel.PlatformWeixin,
			"connected": true,
		})

	case channel.PlatformFeishu:
		st, err := channel.PollFeishuQR(r.Context(), sess.BaseOrDom, sess.Token)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
		if st.Status != "confirmed" {
			writeJSON(w, map[string]any{"status": st.Status, "error": st.Error})
			return
		}
		h.deleteQRSession(sid)
		if err := h.mutateChannels(func(ch *config.ChannelsConfig) {
			ch.Enabled = true
			ch.Feishu = config.FeishuConfig{
				Enabled:   true,
				AppID:     st.AppID,
				AppSecret: st.AppSecret,
				Domain:    sess.BaseOrDom,
			}
		}); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		var pairCode string
		if h.db != nil {
			store := channel.NewStore(h.db)
			if st.OpenID != "" {
				_, _ = store.UpsertBinding(r.Context(), channel.PlatformFeishu, st.OpenID, st.OpenID, i18n.T(h.requestLocale(r), "channel.owner.feishu"))
			} else if pc, err := store.CreatePairingCode(r.Context(), channel.PlatformFeishu, channel.DefaultPairingTTL); err == nil {
				pairCode = pc.Code
			}
		}
		writeJSON(w, map[string]any{
			"status":    "confirmed",
			"platform":  channel.PlatformFeishu,
			"app_id":    st.AppID,
			"pair_code": pairCode,
			"connected": true,
		})
	}
}

// connectTelegramQuick serves POST /api/channels/telegram/connect — validates
// BotToken via getMe, saves + hot-starts Telegram long-polling, and returns a
// scannable Deep Link QR code (https://t.me/<bot>?start=pair_<code>) for
// zero-typing one-tap pairing.
func (h *handler) connectTelegramQuick(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var req struct {
		BotToken string `json:"bot_token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	tok := strings.TrimSpace(req.BotToken)
	if tok == "" {
		h.readCfg(func(c *config.Config) { tok = strings.TrimSpace(c.Channels.Telegram.BotToken) })
	}
	if tok == "" {
		writeErr(w, http.StatusBadRequest, errors.New("bot_token is required"))
		return
	}
	drv := channel.NewTelegramDriver(config.TelegramConfig{Enabled: true, BotToken: tok})
	info, err := drv.GetMe(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadRequest, errors.New(i18n.Tf(h.requestLocale(r), "channel.err.telegramToken", "err", err.Error())))
		return
	}

	if err := h.mutateChannels(func(ch *config.ChannelsConfig) {
		ch.Enabled = true
		ch.Telegram = config.TelegramConfig{Enabled: true, BotToken: tok}
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}

	pc, err := channel.NewStore(h.db).CreatePairingCode(r.Context(), channel.PlatformTelegram, channel.DefaultPairingTTL)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	deepLink := fmt.Sprintf("https://t.me/%s?start=pair_%s", info.Username, pc.Code)
	qrSVG := ""
	if m, err := channel.EncodeQR(deepLink); err == nil {
		qrSVG = m.SVG()
	}
	writeJSON(w, map[string]any{
		"ok":           true,
		"bot_username": info.Username,
		"deep_link":    deepLink,
		"qr_svg":       qrSVG,
		"pair_code":    pc.Code,
	})
}

// connectQQQuick serves POST /api/channels/qq/connect — accepts a single-line
// "AppID:AppSecret" (or separate fields), saves + hot-starts QQ Bot WS v2, and
// returns a ready-to-send 6-digit pairing code.
func (h *handler) connectQQQuick(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var req struct {
		Token     string `json:"token"` // optional "AppID:AppSecret" single-line paste
		AppID     string `json:"app_id"`
		AppSecret string `json:"app_secret"`
		Sandbox   bool   `json:"sandbox"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	appID := strings.TrimSpace(req.AppID)
	appSecret := strings.TrimSpace(req.AppSecret)
	if tok := strings.TrimSpace(req.Token); tok != "" && (appID == "" || appSecret == "") {
		parts := strings.SplitN(tok, ":", 2)
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			writeErr(w, http.StatusBadRequest, errors.New(i18n.T(h.requestLocale(r), "channel.err.qqFormat")))
			return
		}
		appID = strings.TrimSpace(parts[0])
		appSecret = strings.TrimSpace(parts[1])
	}
	if appID == "" || appSecret == "" {
		writeErr(w, http.StatusBadRequest, errors.New("app_id and app_secret are required"))
		return
	}

	if err := h.mutateChannels(func(ch *config.ChannelsConfig) {
		ch.Enabled = true
		ch.QQ = config.QQConfig{
			Enabled:   true,
			AppID:     appID,
			AppSecret: appSecret,
			Sandbox:   req.Sandbox,
		}
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}

	pc, err := channel.NewStore(h.db).CreatePairingCode(r.Context(), channel.PlatformQQ, channel.DefaultPairingTTL)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{
		"ok":        true,
		"app_id":    appID,
		"pair_code": pc.Code,
	})
}

// disconnectChannel serves POST /api/channels/disconnect — disables one
// platform and hot-reloads the live gateway.
func (h *handler) disconnectChannel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Platform string `json:"platform"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	var next config.ChannelsConfig
	h.readCfg(func(c *config.Config) { next = c.Channels })
	switch strings.ToLower(strings.TrimSpace(req.Platform)) {
	case channel.PlatformWeixin:
		next.Weixin.Enabled = false
	case channel.PlatformFeishu:
		next.Feishu.Enabled = false
	case channel.PlatformTelegram:
		next.Telegram.Enabled = false
	case channel.PlatformQQ:
		next.QQ.Enabled = false
	case channel.PlatformWeCom:
		next.WeCom.Enabled = false
	case channel.PlatformDingTalk:
		next.DingTalk.Enabled = false
	default:
		writeErr(w, http.StatusBadRequest, errors.New("unknown platform"))
		return
	}
	if len(next.ActivePlatforms()) == 0 {
		next.Enabled = false
	}
	if err := h.persistChannels(next); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "platforms": next.ActivePlatforms()})
}

// saveChannelsConfig serves PUT /api/channels/config — merges non-empty secret
// updates, validates, persists to config.yaml, and hot-reloads the gateway.
func (h *handler) saveChannelsConfig(w http.ResponseWriter, r *http.Request) {
	var req config.ChannelsConfig
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	var prev config.ChannelsConfig
	var hasCfg bool
	h.readCfg(func(c *config.Config) {
		prev = c.Channels
		hasCfg = true
	})
	if hasCfg {
		if strings.TrimSpace(req.Weixin.BotToken) == "" {
			req.Weixin.BotToken = prev.Weixin.BotToken
		}
		if strings.TrimSpace(req.Feishu.AppSecret) == "" {
			req.Feishu.AppSecret = prev.Feishu.AppSecret
		}
		if strings.TrimSpace(req.WeCom.Secret) == "" {
			req.WeCom.Secret = prev.WeCom.Secret
		}
		if strings.TrimSpace(req.WeCom.Token) == "" {
			req.WeCom.Token = prev.WeCom.Token
		}
		if strings.TrimSpace(req.WeCom.EncodingAESKey) == "" {
			req.WeCom.EncodingAESKey = prev.WeCom.EncodingAESKey
		}
		if strings.TrimSpace(req.QQ.AppSecret) == "" {
			req.QQ.AppSecret = prev.QQ.AppSecret
		}
		if strings.TrimSpace(req.DingTalk.ClientSecret) == "" {
			req.DingTalk.ClientSecret = prev.DingTalk.ClientSecret
		}
		if strings.TrimSpace(req.Telegram.BotToken) == "" {
			req.Telegram.BotToken = prev.Telegram.BotToken
		}
	}
	if err := h.persistChannels(req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{
		"ok":        true,
		"enabled":   req.Enabled,
		"platforms": req.ActivePlatforms(),
		"config":    redactChannelsConfig(req),
	})
}

// createChannelPairCode serves POST /api/channels/pair — generates a one-time
// 6-digit pairing code valid for 5 minutes.
func (h *handler) createChannelPairCode(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var req struct {
		Platform string `json:"platform"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
	}
	plat := strings.ToLower(strings.TrimSpace(req.Platform))
	if plat != "" && !channel.IsValidPlatform(plat) {
		writeErr(w, http.StatusBadRequest, errors.New("unsupported channel platform"))
		return
	}
	store := channel.NewStore(h.db)
	pc, err := store.CreatePairingCode(r.Context(), plat, channel.DefaultPairingTTL)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, pc)
}

// revokeChannelBinding serves DELETE /api/channels/bindings/{id}.
func (h *handler) revokeChannelBinding(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeErr(w, http.StatusBadRequest, errors.New("binding id is required"))
		return
	}
	store := channel.NewStore(h.db)
	if err := store.RevokeBinding(r.Context(), id); err != nil {
		if errors.Is(err, channel.ErrBindingNotFound) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "binding_id": id})
}
