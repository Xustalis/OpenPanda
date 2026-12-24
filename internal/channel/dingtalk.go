// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// DingTalkDriver connects to DingTalk's official Stream WebSocket gateway
// (zero public IP required) and replies via the per-session webhook or
// open-API robot endpoint.
type DingTalkDriver struct {
	cfg           config.DingTalkConfig
	client        *http.Client
	webhookClient *http.Client

	hookMu   sync.RWMutex
	webhooks map[string]string // chatID -> latest sessionWebhook
}

// NewDingTalkDriver creates a DingTalk Stream channel driver.
func NewDingTalkDriver(cfg config.DingTalkConfig) *DingTalkDriver {
	return &DingTalkDriver{
		cfg:           cfg,
		client:        newHTTPClient(30 * time.Second),
		webhookClient: newDingTalkWebhookClient(30 * time.Second),
		webhooks:      make(map[string]string),
	}
}

func newDingTalkWebhookClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:               security.ProxyForRequest,
			DialContext:         security.GuardedDialContext(&net.Dialer{Timeout: 10 * time.Second}),
			MaxIdleConns:        16,
			IdleConnTimeout:     60 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("dingtalk webhook: too many redirects")
			}
			orig := via[0].URL
			if !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("dingtalk webhook: refusing redirect downgrade to %q", req.URL.Scheme)
			}
			if !strings.EqualFold(req.URL.Host, orig.Host) {
				return fmt.Errorf("dingtalk webhook: refusing cross-host redirect to %q", req.URL.Host)
			}
			if err := security.CheckEndpointHost(req.URL.Hostname(), false); err != nil {
				return fmt.Errorf("dingtalk webhook redirect refused: %w", err)
			}
			return nil
		},
	}
}

func validateDingTalkWebhook(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("dingtalk: invalid sessionWebhook URL")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, fmt.Errorf("dingtalk: sessionWebhook must use https (got %q)", u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("dingtalk: sessionWebhook must not contain userinfo")
	}
	if err := security.CheckEndpointHost(u.Hostname(), false); err != nil {
		return nil, fmt.Errorf("dingtalk: sessionWebhook refused: %w", err)
	}
	return u, nil
}

func (d *DingTalkDriver) Name() string { return PlatformDingTalk }

func (d *DingTalkDriver) apiBase() string {
	if b := strings.TrimSpace(d.cfg.APIBaseURL); b != "" {
		return strings.TrimRight(b, "/")
	}
	return "https://api.dingtalk.com"
}

func (d *DingTalkDriver) openStream(ctx context.Context) (string, string, error) {
	body, _ := json.Marshal(map[string]any{
		"clientId":     d.cfg.ClientID,
		"clientSecret": d.cfg.ClientSecret,
		"subscriptions": []map[string]string{
			{"type": "CALLBACK", "topic": "/v1.0/im/bot/messages/get"},
		},
		"ua": "openpanda/channel-stream",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.apiBase()+"/v1.0/gateway/connections/open", bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
		return "", "", fmt.Errorf("dingtalk stream open HTTP %d", resp.StatusCode)
	}
	var res struct {
		Endpoint string `json:"endpoint"`
		Ticket   string `json:"ticket"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&res); err != nil {
		return "", "", err
	}
	if res.Endpoint == "" || res.Ticket == "" {
		return "", "", fmt.Errorf("dingtalk stream open returned empty endpoint/ticket")
	}
	if err := validateChannelWSURL("dingtalk", res.Endpoint); err != nil {
		return "", "", err
	}
	return res.Endpoint, res.Ticket, nil
}

// Start opens the DingTalk Stream WebSocket connection and forwards bot
// messages to onMsg, sending mandatory stream frame ACKs.
func (d *DingTalkDriver) Start(ctx context.Context, onMsg func(InboundMessage), _ func(ApprovalCallback)) error {
	endpoint, ticket, err := d.openStream(ctx)
	if err != nil {
		return err
	}
	sep := "?"
	if strings.Contains(endpoint, "?") {
		sep = "&"
	}
	wsURL := endpoint + sep + "ticket=" + url.QueryEscape(ticket)
	if err := validateChannelWSURL("dingtalk", wsURL); err != nil {
		return err
	}
	dialer := websocket.Dialer{Proxy: security.ProxyForRequest, HandshakeTimeout: 15 * time.Second}
	conn, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return fmt.Errorf("dingtalk stream dial: %w", err)
	}
	conn.SetReadLimit(channelMaxWSReadBytes)
	defer conn.Close()

	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()
	go func() {
		<-connCtx.Done()
		_ = conn.Close()
	}()
	msgSem := make(chan struct{}, channelMaxMsgWorkers)

	for {
		var frame struct {
			SpecVersion string `json:"specVersion"`
			Type        string `json:"type"`
			Headers     struct {
				MessageID string `json:"messageId"`
				Topic     string `json:"topic"`
			} `json:"headers"`
			Data string `json:"data"`
		}
		if err := conn.ReadJSON(&frame); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("dingtalk stream read: %w", err)
		}
		// Acknowledge every SYSTEM / CALLBACK frame so DingTalk does not retry.
		if frame.Headers.MessageID != "" {
			_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			_ = conn.WriteJSON(map[string]any{
				"code": 200,
				"headers": map[string]string{
					"contentType": "application/json",
					"messageId":   frame.Headers.MessageID,
				},
				"message": "OK",
				"data":    `{"status":"SUCCESS"}`,
			})
		}
		if frame.Type != "CALLBACK" || onMsg == nil {
			continue
		}
		var ev struct {
			MsgID          string `json:"msgId"`
			SenderStaffID  string `json:"senderStaffId"`
			SenderID       string `json:"senderId"`
			SenderNick     string `json:"senderNick"`
			ConversationID string `json:"conversationId"`
			SessionWebhook string `json:"sessionWebhook"`
			Text           struct {
				Content string `json:"content"`
			} `json:"text"`
		}
		if json.Unmarshal([]byte(frame.Data), &ev) != nil {
			continue
		}
		uid := ev.SenderStaffID
		if uid == "" {
			uid = ev.SenderID
		}
		chatID := ev.ConversationID
		if chatID == "" {
			chatID = uid
		}
		if ev.SessionWebhook != "" {
			if _, werr := validateDingTalkWebhook(ev.SessionWebhook); werr == nil {
				d.hookMu.Lock()
				d.webhooks[chatID] = ev.SessionWebhook
				d.hookMu.Unlock()
			}
		}
		if strings.TrimSpace(ev.Text.Content) != "" {
			msg := InboundMessage{
				Platform:  PlatformDingTalk,
				MessageID: ev.MsgID,
				ChatID:    chatID,
				UserID:    uid,
				UserName:  ev.SenderNick,
				Text:      strings.TrimSpace(ev.Text.Content),
				Timestamp: time.Now(),
			}
			if !dispatchBounded(connCtx, msgSem, func() { onMsg(msg) }) {
				return nil
			}
		}
	}
}

func (d *DingTalkDriver) SendText(ctx context.Context, chatID, text string) (string, error) {
	return d.postWebhook(ctx, chatID, map[string]any{
		"msgtype": "text",
		"text":    map[string]string{"content": text},
	})
}

func (d *DingTalkDriver) SendCard(ctx context.Context, chatID string, card OutboundCard) (string, error) {
	return d.postWebhook(ctx, chatID, map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]string{
			"title": card.Title,
			"text":  fmt.Sprintf("### %s\n\n%s", card.Title, card.BodyMD),
		},
	})
}

func (d *DingTalkDriver) UpdateCard(_ context.Context, _, _ string, _ OutboundCard) error {
	return fmt.Errorf("dingtalk sessionWebhook does not support in-place update")
}

func (d *DingTalkDriver) postWebhook(ctx context.Context, chatID string, payload map[string]any) (string, error) {
	d.hookMu.RLock()
	hook := d.webhooks[chatID]
	d.hookMu.RUnlock()
	if hook == "" {
		return "", fmt.Errorf("dingtalk: no active sessionWebhook for chat %s", chatID)
	}
	u, err := validateDingTalkWebhook(hook)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	client := d.webhookClient
	if client == nil {
		client = newDingTalkWebhookClient(30 * time.Second)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("dingtalk webhook HTTP %d", resp.StatusCode)
	}
	return "", nil
}
