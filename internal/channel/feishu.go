// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// FeishuDriver connects to Feishu / Lark via official outbound WebSocket long
// connection (no public IP or domain required) and renders rich interactive
// cards with one-click approval buttons.
type FeishuDriver struct {
	cfg    config.FeishuConfig
	client *http.Client

	tokMu    sync.Mutex
	token    string
	tokenExp time.Time
}

// NewFeishuDriver creates a Feishu / Lark channel driver.
func NewFeishuDriver(cfg config.FeishuConfig) *FeishuDriver {
	return &FeishuDriver{
		cfg:    cfg,
		client: newHTTPClient(30 * time.Second),
	}
}

func (d *FeishuDriver) Name() string { return PlatformFeishu }

func (d *FeishuDriver) baseURL() string {
	dom := strings.TrimSpace(d.cfg.Domain)
	switch strings.ToLower(dom) {
	case "", "feishu":
		return "https://open.feishu.cn"
	case "lark":
		return "https://open.larksuite.com"
	default:
		return strings.TrimRight(dom, "/")
	}
}

func (d *FeishuDriver) tenantAccessToken(ctx context.Context) (string, error) {
	d.tokMu.Lock()
	defer d.tokMu.Unlock()
	if d.token != "" && time.Now().Before(d.tokenExp) {
		return d.token, nil
	}
	payload, _ := json.Marshal(map[string]string{
		"app_id":     d.cfg.AppID,
		"app_secret": d.cfg.AppSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.baseURL()+"/open-apis/auth/v3/tenant_access_token/internal", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
		return "", fmt.Errorf("feishu auth HTTP %d", resp.StatusCode)
	}
	var res struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
		Expire            int    `json:"expire"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&res); err != nil {
		return "", err
	}
	if res.Code != 0 || res.TenantAccessToken == "" {
		return "", fmt.Errorf("feishu auth failed (%d): %s", res.Code, res.Msg)
	}
	d.token = res.TenantAccessToken
	ttl := time.Duration(res.Expire-120) * time.Second
	if ttl < time.Minute {
		ttl = time.Minute
	}
	d.tokenExp = time.Now().Add(ttl)
	return d.token, nil
}

func (d *FeishuDriver) wsEndpoint(ctx context.Context) (string, time.Duration, error) {
	payload, _ := json.Marshal(map[string]string{
		"AppID":     d.cfg.AppID,
		"AppSecret": d.cfg.AppSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.baseURL()+"/callback/ws/endpoint", bytes.NewReader(payload))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
		return "", 0, fmt.Errorf("feishu ws endpoint HTTP %d", resp.StatusCode)
	}
	var res struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			URL          string `json:"URL"`
			ClientConfig struct {
				PingInterval int `json:"PingInterval"`
			} `json:"ClientConfig"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&res); err != nil {
		return "", 0, err
	}
	if res.Code != 0 || res.Data.URL == "" {
		return "", 0, fmt.Errorf("feishu ws endpoint failed (%d): %s", res.Code, res.Msg)
	}
	pingEvery := time.Duration(res.Data.ClientConfig.PingInterval) * time.Second
	if pingEvery < 10*time.Second {
		pingEvery = 120 * time.Second
	}
	return res.Data.URL, pingEvery, nil
}

// Start opens the Feishu official WebSocket endpoint, handles binary
// pbbp2.Frame protobuf events + mandatory ACK responses (as well as plain JSON
// frames for tests), and streams inbound IM messages and card callbacks.
func (d *FeishuDriver) Start(ctx context.Context, onMsg func(InboundMessage), onAction func(ApprovalCallback)) error {
	wsURL, pingEvery, err := d.wsEndpoint(ctx)
	if err != nil {
		return err
	}
	var serviceID int32
	if parsed, err := url.Parse(wsURL); err == nil {
		if sid, err := strconv.Atoi(parsed.Query().Get("service_id")); err == nil {
			serviceID = int32(sid)
		}
	}

	if err := validateChannelWSURL("feishu", wsURL); err != nil {
		return err
	}
	dialer := websocket.Dialer{
		Proxy:            security.ProxyForRequest,
		HandshakeTimeout: 15 * time.Second,
	}
	conn, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return fmt.Errorf("feishu ws dial: %w", err)
	}
	conn.SetReadLimit(channelMaxWSReadBytes)
	defer conn.Close()

	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()
	go func() {
		<-connCtx.Done()
		_ = conn.Close()
	}()

	var writeMu sync.Mutex
	pingDone := make(chan struct{})
	defer close(pingDone)
	eventQueue := make(chan func(), 64)
	for i := 0; i < channelMaxMsgWorkers; i++ {
		go func() {
			for {
				select {
				case <-connCtx.Done():
					return
				case fn := <-eventQueue:
					func() {
						defer func() { _ = recover() }()
						fn()
					}()
				}
			}
		}()
	}
	enqueueEvent := func(fn func()) {
		select {
		case eventQueue <- fn:
		default:
			// Never block the WS read loop when all workers and the burst
			// queue are full, so Feishu's 3s ACK deadline is never stalled.
		}
	}
	go func() {
		t := time.NewTicker(pingEvery)
		defer t.Stop()
		for {
			select {
			case <-pingDone:
				return
			case <-connCtx.Done():
				return
			case <-t.C:
				pingFrame := feishuPBFrame{
					Service: serviceID,
					Method:  0,
					Headers: []feishuPBHeader{{Key: "type", Value: "ping"}},
				}
				writeMu.Lock()
				_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				_ = conn.WriteMessage(websocket.BinaryMessage, pingFrame.Marshal())
				writeMu.Unlock()
			}
		}
	}()

	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("feishu ws read: %w", err)
		}
		if msgType == websocket.TextMessage {
			enqueueEvent(func() { d.dispatchEventPayload(data, onMsg, onAction) })
			continue
		}
		if msgType != websocket.BinaryMessage {
			continue
		}
		frame, err := unmarshalFeishuPBFrame(data)
		if err != nil {
			continue
		}
		if frame.Method == 0 {
			// Control frame (pong / config update)
			continue
		}
		if frame.Method == 1 {
			started := time.Now()
			payload := frame.Payload
			if frame.PayloadEncoding == "gzip" {
				if len(payload) == 0 {
					continue
				}
				zr, zerr := gzip.NewReader(bytes.NewReader(payload))
				if zerr != nil {
					continue
				}
				raw, rerr := io.ReadAll(io.LimitReader(zr, channelMaxWSReadBytes+1))
				_ = zr.Close()
				if rerr != nil || len(raw) > channelMaxWSReadBytes {
					continue
				}
				payload = raw
			}
			// Dispatch asynchronously without blocking the read loop so ACK
			// always lands well within Feishu's 3s deadline.
			dispatchPayload := payload
			enqueueEvent(func() { d.dispatchEventPayload(dispatchPayload, onMsg, onAction) })

			ack := frame
			ack.Headers = append(append([]feishuPBHeader(nil), frame.Headers...),
				feishuPBHeader{Key: "biz_rt", Value: strconv.FormatInt(time.Since(started).Milliseconds(), 10)})
			ack.Payload = []byte(`{"code":200}`)
			writeMu.Lock()
			_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			_ = conn.WriteMessage(websocket.BinaryMessage, ack.Marshal())
			writeMu.Unlock()
		}
	}
}

// dispatchEventPayload decodes Feishu v2 event envelopes (im.message.receive_v1
// and card.action.trigger).
func (d *FeishuDriver) dispatchEventPayload(raw []byte, onMsg func(InboundMessage), onAction func(ApprovalCallback)) {
	var env struct {
		Header struct {
			EventType string `json:"event_type"`
			EventID   string `json:"event_id"`
		} `json:"header"`
		Event json.RawMessage `json:"event"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return
	}
	switch env.Header.EventType {
	case "im.message.receive_v1":
		var ev struct {
			Sender struct {
				SenderID struct {
					OpenID string `json:"open_id"`
					UserID string `json:"user_id"`
				} `json:"sender_id"`
			} `json:"sender"`
			Message struct {
				MessageID   string `json:"message_id"`
				ChatID      string `json:"chat_id"`
				MessageType string `json:"message_type"`
				Content     string `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(env.Event, &ev); err != nil {
			return
		}
		userID := ev.Sender.SenderID.OpenID
		if userID == "" {
			userID = ev.Sender.SenderID.UserID
		}
		text := extractFeishuText(ev.Message.MessageType, ev.Message.Content)
		if text == "" {
			return
		}
		if onMsg != nil {
			onMsg(InboundMessage{
				Platform:  PlatformFeishu,
				MessageID: ev.Message.MessageID,
				ChatID:    ev.Message.ChatID,
				UserID:    userID,
				Text:      text,
				Timestamp: time.Now(),
			})
		}

	case "card.action.trigger":
		var ev struct {
			Operator struct {
				OpenID string `json:"open_id"`
			} `json:"operator"`
			Context struct {
				OpenChatID    string `json:"open_chat_id"`
				OpenMessageID string `json:"open_message_id"`
			} `json:"context"`
			Action struct {
				Value map[string]string `json:"value"`
			} `json:"action"`
		}
		if err := json.Unmarshal(env.Event, &ev); err != nil {
			return
		}
		if onAction != nil && ev.Action.Value["task_id"] != "" {
			onAction(ApprovalCallback{
				Platform:  PlatformFeishu,
				UserID:    ev.Operator.OpenID,
				ChatID:    ev.Context.OpenChatID,
				TaskID:    ev.Action.Value["task_id"],
				Action:    ev.Action.Value["action"],
				Scope:     ev.Action.Value["scope"],
				MessageID: ev.Context.OpenMessageID,
			})
		}
	}
}

func extractFeishuText(msgType, content string) string {
	if msgType == "text" {
		var body struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(content), &body) == nil {
			return strings.TrimSpace(body.Text)
		}
	}
	return strings.TrimSpace(content)
}

func (d *FeishuDriver) SendText(ctx context.Context, chatID, text string) (string, error) {
	contentJSON, _ := json.Marshal(map[string]string{"text": text})
	return d.sendMessage(ctx, chatID, "text", string(contentJSON))
}

func (d *FeishuDriver) SendCard(ctx context.Context, chatID string, card OutboundCard) (string, error) {
	return d.sendMessage(ctx, chatID, "interactive", buildFeishuCardJSON(card))
}

func (d *FeishuDriver) UpdateCard(ctx context.Context, _ string, msgID string, card OutboundCard) error {
	tok, err := d.tenantAccessToken(ctx)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"content": buildFeishuCardJSON(card)})
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch,
		d.baseURL()+"/open-apis/im/v1/messages/"+url.PathEscape(msgID), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("feishu update card HTTP %d: %s", resp.StatusCode, string(b))
	}
	return nil
}

func (d *FeishuDriver) sendMessage(ctx context.Context, chatID, msgType, content string) (string, error) {
	tok, err := d.tenantAccessToken(ctx)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(map[string]string{
		"receive_id": chatID,
		"msg_type":   msgType,
		"content":    content,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.baseURL()+"/open-apis/im/v1/messages?receive_id_type="+url.QueryEscape("chat_id"), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
		return "", fmt.Errorf("feishu send HTTP %d", resp.StatusCode)
	}
	var res struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			MessageID string `json:"message_id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&res); err != nil {
		return "", err
	}
	if res.Code != 0 {
		return "", fmt.Errorf("feishu send failed (%d): %s", res.Code, res.Msg)
	}
	return res.Data.MessageID, nil
}

func buildFeishuCardJSON(card OutboundCard) string {
	template := "blue"
	switch card.Severity {
	case SeverityApproval:
		template = "orange"
	case SeverityProposal:
		template = "purple"
	case SeverityProgress:
		template = "wathet"
	}
	elements := []any{
		map[string]any{
			"tag":     "markdown",
			"content": card.BodyMD,
		},
	}
	if len(card.Actions) > 0 {
		var btns []any
		for _, a := range card.Actions {
			btnType := "default"
			if a.Style == "primary" {
				btnType = "primary"
			} else if a.Style == "danger" {
				btnType = "danger"
			}
			btns = append(btns, map[string]any{
				"tag":  "button",
				"type": btnType,
				"text": map[string]string{"tag": "plain_text", "content": a.Label},
				"value": map[string]string{
					"task_id": a.TaskID,
					"action":  a.Action,
					"scope":   a.Scope,
				},
			})
		}
		elements = append(elements, map[string]any{
			"tag":     "action",
			"actions": btns,
		})
	}
	payload := map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": template,
			"title":    map[string]string{"tag": "plain_text", "content": card.Title},
		},
		"elements": elements,
	}
	raw, _ := json.Marshal(payload)
	return string(raw)
}
