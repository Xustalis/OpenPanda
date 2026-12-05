// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Xustalis/OpenPanda/internal/config"
)

// DingTalkDriver connects to DingTalk's official Stream WebSocket gateway
// (zero public IP required) and replies via the per-session webhook or
// open-API robot endpoint.
type DingTalkDriver struct {
	cfg    config.DingTalkConfig
	client *http.Client

	hookMu   sync.RWMutex
	webhooks map[string]string // chatID -> latest sessionWebhook
}

// NewDingTalkDriver creates a DingTalk Stream channel driver.
func NewDingTalkDriver(cfg config.DingTalkConfig) *DingTalkDriver {
	return &DingTalkDriver{
		cfg:      cfg,
		client:   newHTTPClient(30 * time.Second),
		webhooks: make(map[string]string),
	}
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
	var res struct {
		Endpoint string `json:"endpoint"`
		Ticket   string `json:"ticket"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", "", err
	}
	if res.Endpoint == "" || res.Ticket == "" {
		return "", "", fmt.Errorf("dingtalk stream open returned empty endpoint/ticket")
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
	wsURL := endpoint + sep + "ticket=" + ticket
	dialer := websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: 15 * time.Second}
	conn, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return fmt.Errorf("dingtalk stream dial: %w", err)
	}
	defer conn.Close()

	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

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
			d.hookMu.Lock()
			d.webhooks[chatID] = ev.SessionWebhook
			d.hookMu.Unlock()
		}
		if strings.TrimSpace(ev.Text.Content) != "" {
			onMsg(InboundMessage{
				Platform:  PlatformDingTalk,
				MessageID: ev.MsgID,
				ChatID:    chatID,
				UserID:    uid,
				UserName:  ev.SenderNick,
				Text:      strings.TrimSpace(ev.Text.Content),
				Timestamp: time.Now(),
			})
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
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hook, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("dingtalk webhook HTTP %d", resp.StatusCode)
	}
	return "", nil
}
