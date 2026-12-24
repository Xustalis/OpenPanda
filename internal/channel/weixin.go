// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Xustalis/OpenPanda/internal/config"
)

const (
	DefaultWeixinILinkBaseURL = "https://ilinkai.weixin.qq.com"
	weixinChannelVersion      = "1.0.2"
)

// WeixinQRStart holds the result of GET /ilink/bot/get_bot_qrcode.
type WeixinQRStart struct {
	QRCode  string `json:"qrcode"`
	QRURL   string `json:"qr_url"`
	QRSVG   string `json:"qr_svg"`
	BaseURL string `json:"base_url"`
}

// WeixinQRStatus holds the result of GET /ilink/bot/get_qrcode_status.
type WeixinQRStatus struct {
	Status   string `json:"status"` // wait | scaned | confirmed | expired
	BotToken string `json:"bot_token,omitempty"`
	BotID    string `json:"ilink_bot_id,omitempty"`
	UserID   string `json:"ilink_user_id,omitempty"`
	BaseURL  string `json:"baseurl,omitempty"`
}

// StartWeixinQR fetches a fresh Tencent iLink personal WeChat bot QR code.
func StartWeixinQR(ctx context.Context, baseURL string) (WeixinQRStart, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultWeixinILinkBaseURL
	}
	client := newHTTPClient(15 * time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		base+"/ilink/bot/get_bot_qrcode?bot_type=3", nil)
	if err != nil {
		return WeixinQRStart{}, err
	}
	req.Header.Set("iLink-App-ClientVersion", "1")
	resp, err := client.Do(req)
	if err != nil {
		return WeixinQRStart{}, fmt.Errorf("weixin get_bot_qrcode: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
		return WeixinQRStart{}, fmt.Errorf("weixin get_bot_qrcode HTTP %d", resp.StatusCode)
	}
	var res struct {
		QRCode           string `json:"qrcode"`
		QRCodeImgContent string `json:"qrcode_img_content"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&res); err != nil {
		return WeixinQRStart{}, err
	}
	if res.QRCode == "" || res.QRCodeImgContent == "" {
		return WeixinQRStart{}, fmt.Errorf("weixin get_bot_qrcode returned empty qrcode")
	}
	svg := ""
	if strings.HasPrefix(res.QRCodeImgContent, "http://") || strings.HasPrefix(res.QRCodeImgContent, "https://") {
		if m, err := EncodeQR(res.QRCodeImgContent); err == nil {
			svg = m.SVG()
		}
	}
	return WeixinQRStart{
		QRCode:  res.QRCode,
		QRURL:   res.QRCodeImgContent,
		QRSVG:   svg,
		BaseURL: base,
	}, nil
}

// PollWeixinQR checks whether the user has scanned and confirmed the WeChat QR code.
func PollWeixinQR(ctx context.Context, baseURL, qrcode string) (WeixinQRStatus, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultWeixinILinkBaseURL
	}
	client := newHTTPClient(15 * time.Second)
	u := base + "/ilink/bot/get_qrcode_status?qrcode=" + url.QueryEscape(qrcode)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return WeixinQRStatus{}, err
	}
	req.Header.Set("iLink-App-ClientVersion", "1")
	resp, err := client.Do(req)
	if err != nil {
		return WeixinQRStatus{}, fmt.Errorf("weixin get_qrcode_status: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
		return WeixinQRStatus{}, fmt.Errorf("weixin get_qrcode_status HTTP %d", resp.StatusCode)
	}
	var st WeixinQRStatus
	if err := json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&st); err != nil {
		return WeixinQRStatus{}, err
	}
	if st.Status == "" {
		st.Status = "wait"
	}
	return st, nil
}

// WeixinDriver connects personal WeChat via Tencent's official iLink Bot
// HTTP long-polling API (zero public IP, zero WeCom registration).
type WeixinDriver struct {
	cfg    config.WeixinConfig
	client *http.Client

	ctxMu         sync.RWMutex
	contextTokens map[string]string // userID -> latest context_token
}

// NewWeixinDriver creates a personal WeChat iLink Bot driver.
func NewWeixinDriver(cfg config.WeixinConfig) *WeixinDriver {
	return &WeixinDriver{
		cfg:           cfg,
		client:        newHTTPClient(45 * time.Second),
		contextTokens: make(map[string]string),
	}
}

func (d *WeixinDriver) Name() string { return PlatformWeixin }

func (d *WeixinDriver) baseURL() string {
	b := strings.TrimRight(strings.TrimSpace(d.cfg.BaseURL), "/")
	if b == "" {
		return DefaultWeixinILinkBaseURL
	}
	return b
}

func randomWechatUIN() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	v := binary.BigEndian.Uint32(b[:])
	return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%d", v)))
}

func (d *WeixinDriver) setAuthHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("iLink-App-ClientVersion", "1")
	req.Header.Set("AuthorizationType", "ilink_bot_token")
	req.Header.Set("Authorization", "Bearer "+d.cfg.BotToken)
	req.Header.Set("X-WECHAT-UIN", randomWechatUIN())
}

// Start runs the official /ilink/bot/getupdates long-polling loop until ctx ends.
func (d *WeixinDriver) Start(ctx context.Context, onMsg func(InboundMessage), _ func(ApprovalCallback)) error {
	cursor := ""
	backoff := time.Second
	const maxBackoff = 30 * time.Second
	msgSem := make(chan struct{}, channelMaxMsgWorkers)
	for {
		if ctx.Err() != nil {
			return nil
		}
		payload, _ := json.Marshal(map[string]any{
			"get_updates_buf": cursor,
			"base_info":       map[string]string{"channel_version": weixinChannelVersion},
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			d.baseURL()+"/ilink/bot/getupdates", bytes.NewReader(payload))
		if err != nil {
			return err
		}
		d.setAuthHeaders(req)
		resp, err := d.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("weixin getupdates: %w", err)
		}
		if resp.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
			resp.Body.Close()
			if !sleepBackoff(ctx, backoff) {
				return nil
			}
			backoff = nextBackoff(backoff, maxBackoff)
			continue
		}
		var res struct {
			Ret           int    `json:"ret"`
			ErrMsg        string `json:"errmsg"`
			GetUpdatesBuf string `json:"get_updates_buf"`
			Msgs          []struct {
				FromUserID   string `json:"from_user_id"`
				ClientMsgID  string `json:"client_msg_id"`
				MessageType  int    `json:"message_type"`
				ContextToken string `json:"context_token"`
				TextItem     *struct {
					Text string `json:"text"`
				} `json:"text_item"`
				ItemList []struct {
					Type     int `json:"type"`
					TextItem *struct {
						Text string `json:"text"`
					} `json:"text_item"`
				} `json:"item_list"`
			} `json:"msgs"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&res)
		resp.Body.Close()
		if err != nil {
			if !sleepBackoff(ctx, backoff) {
				return nil
			}
			backoff = nextBackoff(backoff, maxBackoff)
			continue
		}
		if res.Ret == -14 {
			return fmt.Errorf("weixin iLink session expired (ret=-14); please re-scan QR code")
		}
		if res.Ret != 0 {
			if !sleepBackoff(ctx, backoff) {
				return nil
			}
			backoff = nextBackoff(backoff, maxBackoff)
			continue
		}
		backoff = time.Second
		if res.GetUpdatesBuf != "" {
			cursor = res.GetUpdatesBuf
		}
		for _, m := range res.Msgs {
			if m.FromUserID == "" || m.MessageType == 2 {
				continue // skip bot echo
			}
			if m.ContextToken != "" {
				d.ctxMu.Lock()
				d.contextTokens[m.FromUserID] = m.ContextToken
				d.ctxMu.Unlock()
			}
			var text string
			if m.TextItem != nil && strings.TrimSpace(m.TextItem.Text) != "" {
				text = strings.TrimSpace(m.TextItem.Text)
			}
			if text == "" {
				for _, it := range m.ItemList {
					if it.Type == 1 && it.TextItem != nil && strings.TrimSpace(it.TextItem.Text) != "" {
						text = strings.TrimSpace(it.TextItem.Text)
						break
					}
				}
			}
			if text == "" || onMsg == nil {
				continue
			}
			// Leave MessageID empty when absent so ClaimDelivery treats it as
			// non-dedupable rather than polluting dedup with synthetic UUIDs.
			msg := InboundMessage{
				Platform:  PlatformWeixin,
				MessageID: m.ClientMsgID,
				ChatID:    m.FromUserID,
				UserID:    m.FromUserID,
				Text:      text,
				Timestamp: time.Now(),
			}
			if !dispatchBounded(ctx, msgSem, func() { onMsg(msg) }) {
				return nil
			}
		}
	}
}

func (d *WeixinDriver) SendText(ctx context.Context, chatID, text string) (string, error) {
	d.ctxMu.RLock()
	ctxTok := d.contextTokens[chatID]
	d.ctxMu.RUnlock()

	clientID := "panda_" + uuid.NewString()[:12]
	payload, _ := json.Marshal(map[string]any{
		"msg": map[string]any{
			"from_user_id":  "",
			"to_user_id":    chatID,
			"client_id":     clientID,
			"message_type":  2,
			"message_state": 2,
			"context_token": ctxTok,
			"item_list": []map[string]any{
				{
					"type":      1,
					"text_item": map[string]string{"text": text},
				},
			},
		},
		"base_info": map[string]string{"channel_version": weixinChannelVersion},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.baseURL()+"/ilink/bot/sendmessage", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	d.setAuthHeaders(req)
	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
		return "", fmt.Errorf("weixin sendmessage HTTP %d", resp.StatusCode)
	}
	var res struct {
		Ret    int    `json:"ret"`
		ErrMsg string `json:"errmsg"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&res)
	if res.Ret != 0 {
		return "", fmt.Errorf("weixin sendmessage failed (ret=%d): %s", res.Ret, res.ErrMsg)
	}
	return clientID, nil
}

func (d *WeixinDriver) SendCard(ctx context.Context, chatID string, card OutboundCard) (string, error) {
	text := card.BodyMD
	if strings.TrimSpace(card.Title) != "" && card.Title != "OpenPanda" {
		text = fmt.Sprintf("【%s】\n%s", card.Title, card.BodyMD)
	}
	return d.SendText(ctx, chatID, text)
}

func (d *WeixinDriver) UpdateCard(_ context.Context, _, _ string, _ OutboundCard) error {
	return fmt.Errorf("weixin iLink does not support in-place message edit")
}
