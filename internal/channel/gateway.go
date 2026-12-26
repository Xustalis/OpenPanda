// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Xustalis/OpenPanda/internal/security"
)

var driverReadyDelay = 250 * time.Millisecond

const (
	deliveryDedupTTL           = 7 * 24 * time.Hour
	deliveryDedupPruneInterval = time.Hour
)

func validApprovalScope(scope string) bool {
	switch scope {
	case "once", "session", "project":
		return true
	default:
		return false
	}
}

// Gateway coordinates all enabled IM platform drivers, enforces local pairing
// allowlists, routes messages to RuntimeSink, and broadcasts approval/proposal
// cards to paired mobile endpoints.
type Gateway struct {
	store   *Store
	sink    RuntimeSink
	logger  *slog.Logger
	drivers map[string]Driver

	mu       sync.RWMutex
	statuses map[string]DriverStatus
}

// NewGateway creates a channel gateway wired to store and sink.
func NewGateway(store *Store, sink RuntimeSink, logger *slog.Logger) *Gateway {
	if logger == nil {
		logger = slog.Default()
	}
	return &Gateway{
		store:    store,
		sink:     sink,
		logger:   logger,
		drivers:  make(map[string]Driver),
		statuses: make(map[string]DriverStatus),
	}
}

// Register adds a platform driver before Start is called.
func (g *Gateway) Register(d Driver) {
	if d == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.drivers[d.Name()] = d
	g.statuses[d.Name()] = DriverStatus{
		Platform:  d.Name(),
		Connected: false,
		UpdatedAt: time.Now(),
	}
}

// Statuses returns a snapshot of every registered driver's live state.
func (g *Gateway) Statuses() []DriverStatus {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]DriverStatus, 0, len(g.statuses))
	for _, st := range g.statuses {
		out = append(out, st)
	}
	return out
}

func (g *Gateway) setStatus(platform string, connected bool, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := DriverStatus{
		Platform:  platform,
		Connected: connected,
		UpdatedAt: time.Now(),
	}
	if err != nil {
		st.LastError = err.Error()
	}
	g.statuses[platform] = st
}

// Start runs all registered drivers until ctx is canceled, automatically
// reconnecting each driver with capped exponential backoff on transient errors.
func (g *Gateway) Start(ctx context.Context) error {
	g.mu.RLock()
	drivers := make([]Driver, 0, len(g.drivers))
	for _, d := range g.drivers {
		drivers = append(drivers, d)
	}
	g.mu.RUnlock()

	var wg sync.WaitGroup
	if g.store != nil {
		_ = g.store.PruneDeliveryDedup(ctx, deliveryDedupTTL)
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.NewTicker(deliveryDedupPruneInterval)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					_ = g.store.PruneDeliveryDedup(ctx, deliveryDedupTTL)
				}
			}
		}()
	}
	for _, drv := range drivers {
		wg.Add(1)
		go func(d Driver) {
			defer wg.Done()
			g.runDriverLoop(ctx, d)
		}(drv)
	}
	<-ctx.Done()
	wg.Wait()
	return nil
}

func (g *Gateway) runDriverLoop(ctx context.Context, d Driver) {
	backoff := 2 * time.Second
	const maxBackoff = 60 * time.Second
	for {
		if ctx.Err() != nil {
			g.setStatus(d.Name(), false, nil)
			return
		}
		var readyMu sync.Mutex
		finished := false
		connected := false
		readyTimer := time.AfterFunc(driverReadyDelay, func() {
			readyMu.Lock()
			if finished || ctx.Err() != nil {
				readyMu.Unlock()
				return
			}
			connected = true
			readyMu.Unlock()
			g.setStatus(d.Name(), true, nil)
		})
		var err error
		func() {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("channel driver %s panicked: %v", d.Name(), r)
				}
			}()
			err = d.Start(ctx,
				func(msg InboundMessage) { g.HandleMessage(ctx, msg) },
				func(cb ApprovalCallback) { g.HandleApprovalCallback(ctx, cb) },
			)
		}()
		readyTimer.Stop()
		readyMu.Lock()
		finished = true
		wasConnected := connected
		readyMu.Unlock()
		if wasConnected {
			backoff = 2 * time.Second
		}
		if ctx.Err() != nil {
			g.setStatus(d.Name(), false, nil)
			return
		}
		g.setStatus(d.Name(), false, err)
		g.logger.Warn("channel driver exited; reconnecting", "platform", d.Name(), "err", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

func (g *Gateway) driver(platform string) Driver {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.drivers[platform]
}

// HandleMessage processes one inbound message from any registered driver.
// Exported so tests and callback handlers can invoke it directly.
func (g *Gateway) HandleMessage(ctx context.Context, msg InboundMessage) {
	drv := g.driver(msg.Platform)
	if drv == nil {
		return
	}
	text := strings.TrimSpace(msg.Text)

	// Pairing flow is the ONLY command accepted from an unpaired user.
	// Check pairing before ClaimDelivery so unpaired spam cannot grow
	// channel_delivery_dedup unboundedly.
	// Also accepts Telegram deep-link `/start pair_<6-digit>` so scanning a QR
	// code and tapping Start pairs automatically with zero typing.
	if strings.HasPrefix(text, "/pair ") || text == "/pair" {
		g.handlePairCommand(ctx, drv, msg, strings.TrimSpace(strings.TrimPrefix(text, "/pair")))
		return
	}
	if strings.HasPrefix(text, "/start pair_") {
		code := strings.TrimSpace(strings.TrimPrefix(text, "/start pair_"))
		g.handlePairCommand(ctx, drv, msg, code)
		return
	}

	paired, err := g.store.IsPaired(ctx, msg.Platform, msg.UserID, msg.ChatID)
	if err != nil {
		g.logger.Warn("channel allowlist lookup failed", "platform", msg.Platform, "err", err)
		return
	}
	if !paired {
		// Fail-closed: never reveal host internals to unpaired accounts.
		g.logger.Info("channel dropped message from unpaired user",
			"platform", msg.Platform, "user_id", msg.UserID)
		return
	}

	first, err := g.store.ClaimDelivery(ctx, msg.Platform, msg.MessageID)
	if err != nil {
		g.logger.Warn("channel dedup error", "platform", msg.Platform, "err", err)
		return
	}
	if !first {
		return
	}

	// Quick slash commands handled directly by the gateway.
	if g.handleSlashCommand(ctx, drv, msg, text) {
		return
	}

	if g.sink == nil {
		_, _ = drv.SendText(ctx, msg.ChatID, "OpenPanda runtime is not attached.")
		return
	}

	sessionID, err := g.store.SessionForChat(ctx, msg.Platform, msg.ChatID)
	if err != nil {
		g.logger.Warn("channel session resolve failed", "err", err)
		return
	}

	// Only send a live progress card on platforms that support in-place edits
	// (Feishu & Telegram). Platforms without card updates (WeChat iLink, QQ,
	// DingTalk, WeCom) get a single clean final reply instead of double messages.
	var progressMsgID string
	if msg.Platform == PlatformFeishu || msg.Platform == PlatformTelegram {
		progressMsgID, _ = drv.SendCard(ctx, msg.ChatID, OutboundCard{
			Title:    "OpenPanda",
			BodyMD:   "收到，正在处理...",
			Severity: SeverityProgress,
		})
	}

	var lastUpdate time.Time
	var updateMu sync.Mutex
	onProgress := func(p AskProgress) {
		if progressMsgID == "" {
			return
		}
		updateMu.Lock()
		if time.Since(lastUpdate) < 2*time.Second {
			updateMu.Unlock()
			return
		}
		lastUpdate = time.Now()
		updateMu.Unlock()

		note := strings.TrimSpace(p.Note)
		if note == "" {
			note = p.Phase
		}
		note = security.NewRedactionSession().SanitizeOutbound(note)
		_ = drv.UpdateCard(ctx, msg.ChatID, progressMsgID, OutboundCard{
			Title:    "OpenPanda · 执行中",
			BodyMD:   note,
			Severity: SeverityProgress,
		})
	}

	reply, err := g.sink.Ask(ctx, sessionID, text, nil, onProgress)
	if err != nil {
		errCard := OutboundCard{
			Title:    "OpenPanda · 执行失败",
			BodyMD:   fmt.Sprintf("错误：%s", security.Redact(err.Error())),
			Severity: SeverityInfo,
		}
		if progressMsgID != "" {
			if uerr := drv.UpdateCard(ctx, msg.ChatID, progressMsgID, errCard); uerr == nil {
				return
			}
		}
		_, _ = drv.SendCard(ctx, msg.ChatID, errCard)
		return
	}

	safeReply := security.NewRedactionSession().SanitizeOutbound(reply)
	finalCard := OutboundCard{
		Title:    "OpenPanda",
		BodyMD:   safeReply,
		Severity: SeverityInfo,
	}
	if progressMsgID != "" {
		if uerr := drv.UpdateCard(ctx, msg.ChatID, progressMsgID, finalCard); uerr == nil {
			return
		}
	}
	_, _ = drv.SendCard(ctx, msg.ChatID, finalCard)
}

func (g *Gateway) handlePairCommand(ctx context.Context, drv Driver, msg InboundMessage, code string) {
	if code == "" {
		_, _ = drv.SendText(ctx, msg.ChatID, "用法：/pair <6位配对码>（请在本机运行 panda channel pair 获取）")
		return
	}
	b, err := g.store.ConsumePairingCode(ctx, code, msg.Platform, msg.UserID, msg.ChatID, msg.UserName)
	if err != nil {
		if errors.Is(err, ErrPairingRateLimited) {
			_, _ = drv.SendText(ctx, msg.ChatID, "尝试次数过多，配对已锁定；请在本机重新运行 panda channel pair 或稍后再试。")
			return
		}
		if errors.Is(err, ErrInvalidPairingCode) {
			_, _ = drv.SendText(ctx, msg.ChatID, "配对码无效或已过期，请在本机重新运行 panda channel pair。")
			return
		}
		g.logger.Warn("channel pairing error", "err", err)
		return
	}
	_, _ = drv.SendCard(ctx, msg.ChatID, OutboundCard{
		Title:    "OpenPanda · 配对成功",
		BodyMD:   fmt.Sprintf("已绑定本机控制权限（ID: `%s`）。\n现在可以直接发消息、使用 `/plan`、`/goal`、`/status`、`/nodes` 或点击审批卡片控制设备。", b.BindingID),
		Severity: SeverityInfo,
	})
}

func (g *Gateway) handleSlashCommand(ctx context.Context, drv Driver, msg InboundMessage, text string) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	cmd := strings.ToLower(fields[0])
	switch cmd {
	case "/new":
		newSID := fmt.Sprintf("im-%s-%s", msg.Platform, uuid.NewString()[:8])
		if err := g.store.SetChatSession(ctx, msg.Platform, msg.ChatID, newSID); err != nil {
			_, _ = drv.SendText(ctx, msg.ChatID, fmt.Sprintf("切换会话失败：%s", security.Redact(err.Error())))
			return true
		}
		_, _ = drv.SendText(ctx, msg.ChatID, fmt.Sprintf("已开启新会话：`%s`", newSID))
		return true

	case "/status":
		if g.sink == nil {
			return true
		}
		summary, err := g.sink.StatusSummary(ctx)
		if err != nil {
			summary = fmt.Sprintf("获取状态失败：%s", security.Redact(err.Error()))
		} else {
			summary = security.NewRedactionSession().SanitizeOutbound(summary)
		}
		_, _ = drv.SendCard(ctx, msg.ChatID, OutboundCard{Title: "OpenPanda · 状态", BodyMD: summary, Severity: SeverityInfo})
		return true

	case "/nodes":
		if g.sink == nil {
			return true
		}
		summary, err := g.sink.NodesSummary(ctx)
		if err != nil {
			summary = fmt.Sprintf("获取节点列表失败：%s", security.Redact(err.Error()))
		} else {
			summary = security.NewRedactionSession().SanitizeOutbound(summary)
		}
		_, _ = drv.SendCard(ctx, msg.ChatID, OutboundCard{Title: "OpenPanda · 节点网格", BodyMD: summary, Severity: SeverityInfo})
		return true

	case "/cancel":
		if g.sink == nil {
			return true
		}
		sid, err := g.store.SessionForChat(ctx, msg.Platform, msg.ChatID)
		if err != nil {
			return true
		}
		note, err := g.sink.CancelSession(ctx, sid)
		if err != nil {
			note = fmt.Sprintf("取消失败：%s", security.Redact(err.Error()))
		} else {
			note = security.NewRedactionSession().SanitizeOutbound(note)
		}
		_, _ = drv.SendText(ctx, msg.ChatID, note)
		return true

	case "/approve", "/reject", "y", "n":
		if len(fields) < 2 {
			if cmd == "y" || cmd == "n" {
				return false // ordinary single-letter reply if no task id
			}
			_, _ = drv.SendText(ctx, msg.ChatID, "用法：/approve <任务ID> [once|session|project] 或 /reject <任务ID>")
			return true
		}
		action := "approve"
		if cmd == "/reject" || cmd == "n" {
			action = "reject"
		}
		scope := "once"
		if len(fields) >= 3 {
			scope = strings.ToLower(strings.TrimSpace(fields[2]))
			if !validApprovalScope(scope) {
				_, _ = drv.SendText(ctx, msg.ChatID, "无效的审批范围；仅支持 once、session 或 project。")
				return true
			}
		}
		g.HandleApprovalCallback(ctx, ApprovalCallback{
			Platform: msg.Platform,
			UserID:   msg.UserID,
			ChatID:   msg.ChatID,
			TaskID:   fields[1],
			Action:   action,
			Scope:    scope,
		})
		return true
	}
	return false
}

// HandleApprovalCallback verifies the caller is a paired owner and forwards
// the decision to RuntimeSink, updating the original card if supported.
func (g *Gateway) HandleApprovalCallback(ctx context.Context, cb ApprovalCallback) {
	drv := g.driver(cb.Platform)
	if drv == nil {
		return
	}
	paired, err := g.store.IsPaired(ctx, cb.Platform, cb.UserID, cb.ChatID)
	if err != nil || !paired {
		g.logger.Info("channel dropped approval callback from unpaired user",
			"platform", cb.Platform, "user_id", cb.UserID)
		return
	}
	if g.sink == nil {
		return
	}
	scope := strings.ToLower(strings.TrimSpace(cb.Scope))
	if scope == "" {
		scope = "once"
	}
	if !validApprovalScope(scope) {
		_, _ = drv.SendText(ctx, cb.ChatID, "无效的审批范围；仅支持 once、session 或 project。")
		return
	}
	if cb.MessageID != "" {
		dedupID := fmt.Sprintf("cb:%s:%s:%s:%s", cb.MessageID, cb.TaskID, cb.Action, scope)
		first, derr := g.store.ClaimDelivery(ctx, cb.Platform, dedupID)
		if derr != nil {
			g.logger.Warn("channel approval callback dedup error", "platform", cb.Platform, "err", derr)
			return
		}
		if !first {
			return
		}
	}
	resText, err := g.sink.ResolveApproval(ctx, cb.TaskID, cb.Action, scope)
	if err != nil {
		resText = fmt.Sprintf("审批处理失败：%s", security.Redact(err.Error()))
	} else {
		resText = security.NewRedactionSession().SanitizeOutbound(resText)
	}
	updated := OutboundCard{
		Title:    fmt.Sprintf("OpenPanda · 审批已处理 (%s)", cb.Action),
		BodyMD:   resText,
		Severity: SeverityInfo,
	}
	if cb.MessageID != "" {
		if uerr := drv.UpdateCard(ctx, cb.ChatID, cb.MessageID, updated); uerr == nil {
			return
		}
	}
	_, _ = drv.SendCard(ctx, cb.ChatID, updated)
}

// PushApproval broadcasts a tier-2 approval card to all active paired bindings
// whose platform driver is currently registered.
func (g *Gateway) PushApproval(ctx context.Context, req ApprovalRequest) error {
	card := OutboundCard{
		Title: "OpenPanda · 需要你的审批",
		BodyMD: fmt.Sprintf("**任务**：`%s` — %s\n**目标节点**：%s\n**说明**：%s\n\n也可以直接回复 `/approve %s` 或 `/reject %s`。",
			req.TaskID, req.Title, req.NodeName, req.Summary, req.TaskID, req.TaskID),
		Severity: SeverityApproval,
		Actions: []CardAction{
			{Label: "批准本次", Style: "primary", TaskID: req.TaskID, Action: "approve", Scope: "once"},
			{Label: "本会话信任", Style: "default", TaskID: req.TaskID, Action: "approve", Scope: "session"},
			{Label: "拒绝", Style: "danger", TaskID: req.TaskID, Action: "reject", Scope: "once"},
		},
	}
	return g.BroadcastCard(ctx, card)
}

// BroadcastCard sends a card (e.g. approval or Phase 3 Collider proposal) to
// every active paired binding whose driver is registered.
func (g *Gateway) BroadcastCard(ctx context.Context, card OutboundCard) error {
	bindings, err := g.store.ListBindings(ctx)
	if err != nil {
		return err
	}
	var firstErr error
	for _, b := range bindings {
		if b.ExternalChatID == "" {
			continue
		}
		drv := g.driver(b.Platform)
		if drv == nil {
			continue
		}
		if _, err := drv.SendCard(ctx, b.ExternalChatID, card); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ProactiveNotice describes one Panda-initiated message mirrored to paired
// external IM bindings when outreach IM delivery is enabled.
type ProactiveNotice struct {
	Key         string
	Title       string
	Body        string
	Category    string
	Urgency     string // "quiet" | "gentle" | "urgent"
	PartnerName string
}

// BroadcastProactive delivers notice to paired active bindings matching
// platforms (all paired bindings when empty), deduplicated per platform via
// ClaimDelivery and redacted before leaving the machine. Returns successful sends.
func (g *Gateway) BroadcastProactive(ctx context.Context, notice ProactiveNotice, platforms []string) int {
	if g == nil || g.store == nil || strings.TrimSpace(notice.Body) == "" {
		return 0
	}
	bindings, err := g.store.ListBindings(ctx)
	if err != nil || len(bindings) == 0 {
		return 0
	}
	allow := map[string]bool{}
	for _, p := range platforms {
		if k := strings.ToLower(strings.TrimSpace(p)); k != "" {
			allow[k] = true
		}
	}
	redactor := security.NewRedactionSession()
	cleanBody := redactor.SanitizeOutbound(strings.TrimSpace(notice.Body))
	title := strings.TrimSpace(notice.Title)
	if title == "" {
		name := strings.TrimSpace(notice.PartnerName)
		if name == "" {
			name = "Panda"
		}
		title = "OpenPanda · " + name
	}
	title = redactor.SanitizeOutbound(title)
	severity := SeverityInfo
	if notice.Urgency == "urgent" {
		severity = SeverityApproval
	}
	card := OutboundCard{
		Title:    title,
		BodyMD:   cleanBody,
		Severity: severity,
	}
	sent := 0
	for _, b := range bindings {
		if b.ExternalChatID == "" {
			continue
		}
		plat := strings.ToLower(strings.TrimSpace(b.Platform))
		if len(allow) > 0 && !allow[plat] {
			continue
		}
		drv := g.driver(b.Platform)
		if drv == nil {
			continue
		}
		if notice.Key != "" {
			dedupKey := "proactive:" + notice.Key
			first, derr := g.store.ClaimDelivery(ctx, b.Platform, dedupKey)
			if derr != nil || !first {
				continue
			}
		}
		if _, err := drv.SendCard(ctx, b.ExternalChatID, card); err != nil {
			if _, terr := drv.SendText(ctx, b.ExternalChatID, title+"\n"+cleanBody); terr != nil {
				g.logger.Warn("channel proactive delivery failed", "platform", b.Platform, "err", terr)
				continue
			}
		}
		sent++
	}
	return sent
}
