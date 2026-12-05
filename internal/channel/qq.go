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

// QQDriver connects to the official QQ Open Platform Bot API over WebSocket v2
// (zero public IP required).
type QQDriver struct {
	cfg    config.QQConfig
	client *http.Client

	tokMu    sync.Mutex
	token    string
	tokenExp time.Time
}

// NewQQDriver creates an official QQ Bot WebSocket driver.
func NewQQDriver(cfg config.QQConfig) *QQDriver {
	return &QQDriver{
		cfg:    cfg,
		client: newHTTPClient(30 * time.Second),
	}
}

func (d *QQDriver) Name() string { return PlatformQQ }

func (d *QQDriver) apiBase() string {
	if b := strings.TrimSpace(d.cfg.APIBaseURL); b != "" {
		return strings.TrimRight(b, "/")
	}
	if d.cfg.Sandbox {
		return "https://sandbox.api.sgroup.qq.com"
	}
	return "https://api.sgroup.qq.com"
}

func (d *QQDriver) authURL() string {
	if b := strings.TrimSpace(d.cfg.APIBaseURL); b != "" {
		return strings.TrimRight(b, "/") + "/app/getAppAccessToken"
	}
	return "https://bots.qq.com/app/getAppAccessToken"
}

func (d *QQDriver) accessToken(ctx context.Context) (string, error) {
	d.tokMu.Lock()
	defer d.tokMu.Unlock()
	if d.token != "" && time.Now().Before(d.tokenExp) {
		return d.token, nil
	}
	body, _ := json.Marshal(map[string]string{
		"appId":        d.cfg.AppID,
		"clientSecret": d.cfg.AppSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.authURL(), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var res struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   any    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", err
	}
	if res.AccessToken == "" {
		return "", fmt.Errorf("qq auth returned empty access_token")
	}
	d.token = res.AccessToken
	d.tokenExp = time.Now().Add(90 * time.Minute)
	return d.token, nil
}

func (d *QQDriver) gatewayURL(ctx context.Context, tok string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.apiBase()+"/gateway", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "QQBot "+tok)
	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var res struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", err
	}
	if res.URL == "" {
		return "", fmt.Errorf("qq gateway returned empty url")
	}
	return res.URL, nil
}

// Start connects to QQ's WebSocket gateway, performs Identify + Heartbeat, and
// forwards C2C private messages to onMsg.
func (d *QQDriver) Start(ctx context.Context, onMsg func(InboundMessage), _ func(ApprovalCallback)) error {
	tok, err := d.accessToken(ctx)
	if err != nil {
		return err
	}
	gwURL, err := d.gatewayURL(ctx, tok)
	if err != nil {
		return err
	}
	dialer := websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: 15 * time.Second}
	conn, _, err := dialer.DialContext(ctx, gwURL, nil)
	if err != nil {
		return fmt.Errorf("qq ws dial: %w", err)
	}
	defer conn.Close()

	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	var writeMu sync.Mutex
	var lastSeq int64
	hbStop := make(chan struct{})
	defer close(hbStop)

	for {
		var frame struct {
			Op int             `json:"op"`
			S  int64           `json:"s"`
			T  string          `json:"t"`
			D  json.RawMessage `json:"d"`
		}
		if err := conn.ReadJSON(&frame); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("qq ws read: %w", err)
		}
		if frame.S > 0 {
			lastSeq = frame.S
		}
		switch frame.Op {
		case 10: // Hello
			var hello struct {
				HeartbeatInterval int `json:"heartbeat_interval"`
			}
			_ = json.Unmarshal(frame.D, &hello)
			// Identify with GROUP_AND_C2C_EVENT intent (1 << 25).
			ident := map[string]any{
				"op": 2,
				"d": map[string]any{
					"token":   "QQBot " + tok,
					"intents": 1 << 25,
					"shard":   []int{0, 1},
				},
			}
			writeMu.Lock()
			_ = conn.WriteJSON(ident)
			writeMu.Unlock()

			interval := time.Duration(hello.HeartbeatInterval) * time.Millisecond
			if interval < 5*time.Second {
				interval = 30 * time.Second
			}
			go func(iv time.Duration) {
				t := time.NewTicker(iv)
				defer t.Stop()
				for {
					select {
					case <-hbStop:
						return
					case <-ctx.Done():
						return
					case <-t.C:
						writeMu.Lock()
						_ = conn.WriteJSON(map[string]any{"op": 1, "d": lastSeq})
						writeMu.Unlock()
					}
				}
			}(interval)

		case 0: // Dispatch
			if frame.T == "C2C_MESSAGE_CREATE" && onMsg != nil {
				var ev struct {
					ID      string `json:"id"`
					Content string `json:"content"`
					Author  struct {
						UserOpenID string `json:"user_openid"`
					} `json:"author"`
				}
				if json.Unmarshal(frame.D, &ev) == nil && ev.Author.UserOpenID != "" {
					onMsg(InboundMessage{
						Platform:  PlatformQQ,
						MessageID: ev.ID,
						ChatID:    ev.Author.UserOpenID,
						UserID:    ev.Author.UserOpenID,
						Text:      strings.TrimSpace(ev.Content),
						Timestamp: time.Now(),
					})
				}
			}
		}
	}
}

func (d *QQDriver) SendText(ctx context.Context, chatID, text string) (string, error) {
	tok, err := d.accessToken(ctx)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(map[string]any{
		"content":  text,
		"msg_type": 0,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.apiBase()+"/v2/users/"+chatID+"/messages", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "QQBot "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("qq send HTTP %d", resp.StatusCode)
	}
	var res struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&res)
	return res.ID, nil
}

func (d *QQDriver) SendCard(ctx context.Context, chatID string, card OutboundCard) (string, error) {
	text := fmt.Sprintf("【%s】\n%s", card.Title, card.BodyMD)
	return d.SendText(ctx, chatID, text)
}

func (d *QQDriver) UpdateCard(_ context.Context, _, _ string, _ OutboundCard) error {
	// QQ C2C messages do not support in-place edits; caller falls back to SendCard.
	return fmt.Errorf("qq does not support in-place card update")
}
