// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
)

const (
	wecomTimestampWindow = 5 * time.Minute
	wecomNonceCacheCap   = 4096
)

// WeComDriver connects to Enterprise WeChat (which supports native WeChat
// plugin interop without risking personal WeChat bans). It handles official
// SHA1 signature verification + AES-256-CBC callback decryption and outbound
// app messaging.
type WeComDriver struct {
	cfg    config.WeComConfig
	client *http.Client
	now    func() time.Time

	tokMu    sync.Mutex
	token    string
	tokenExp time.Time

	replayMu   sync.Mutex
	seenNonces map[string]time.Time

	semOnce sync.Once
	msgSem  chan struct{}
}

// NewWeComDriver creates a WeCom (WeChat interop) driver.
func NewWeComDriver(cfg config.WeComConfig) *WeComDriver {
	return &WeComDriver{
		cfg:        cfg,
		client:     newHTTPClient(30 * time.Second),
		now:        time.Now,
		seenNonces: make(map[string]time.Time),
		msgSem:     make(chan struct{}, channelMaxMsgWorkers),
	}
}

func (d *WeComDriver) workerSem() chan struct{} {
	d.semOnce.Do(func() {
		if d.msgSem == nil {
			d.msgSem = make(chan struct{}, channelMaxMsgWorkers)
		}
	})
	return d.msgSem
}

func (d *WeComDriver) currentTime() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (d *WeComDriver) checkTimestampAndNonce(tsRaw, nonce string) (int, string) {
	tsRaw = strings.TrimSpace(tsRaw)
	nonce = strings.TrimSpace(nonce)
	if tsRaw == "" || nonce == "" {
		return http.StatusForbidden, "missing timestamp or nonce"
	}
	tsSec, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil {
		return http.StatusForbidden, "invalid timestamp"
	}
	now := d.currentTime()
	delta := now.Sub(time.Unix(tsSec, 0))
	if delta < 0 {
		delta = -delta
	}
	if delta > wecomTimestampWindow {
		return http.StatusForbidden, "stale timestamp"
	}
	d.replayMu.Lock()
	defer d.replayMu.Unlock()
	if d.seenNonces == nil {
		d.seenNonces = make(map[string]time.Time)
	}
	key := tsRaw + ":" + nonce
	if exp, exists := d.seenNonces[key]; exists && now.Before(exp) {
		return http.StatusForbidden, "replayed nonce"
	}
	if len(d.seenNonces) >= wecomNonceCacheCap {
		for k, exp := range d.seenNonces {
			if !now.Before(exp) {
				delete(d.seenNonces, k)
			}
		}
		if len(d.seenNonces) >= wecomNonceCacheCap {
			return http.StatusTooManyRequests, "replay cache full"
		}
	}
	d.seenNonces[key] = now.Add(2 * wecomTimestampWindow)
	return 0, ""
}

func (d *WeComDriver) forgetNonce(tsRaw, nonce string) {
	tsRaw = strings.TrimSpace(tsRaw)
	nonce = strings.TrimSpace(nonce)
	if tsRaw == "" || nonce == "" {
		return
	}
	d.replayMu.Lock()
	delete(d.seenNonces, tsRaw+":"+nonce)
	d.replayMu.Unlock()
}

func (d *WeComDriver) Name() string { return PlatformWeCom }

func (d *WeComDriver) apiBase() string {
	if b := strings.TrimSpace(d.cfg.APIBaseURL); b != "" {
		return strings.TrimRight(b, "/")
	}
	return "https://qyapi.weixin.qq.com"
}

func (d *WeComDriver) accessToken(ctx context.Context) (string, error) {
	d.tokMu.Lock()
	defer d.tokMu.Unlock()
	if d.token != "" && time.Now().Before(d.tokenExp) {
		return d.token, nil
	}
	u := fmt.Sprintf("%s/cgi-bin/gettoken?corpid=%s&corpsecret=%s",
		d.apiBase(), url.QueryEscape(d.cfg.CorpID), url.QueryEscape(d.cfg.Secret))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
		return "", fmt.Errorf("wecom gettoken HTTP %d", resp.StatusCode)
	}
	var res struct {
		ErrCode     int    `json:"errcode"`
		ErrMsg      string `json:"errmsg"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&res); err != nil {
		return "", err
	}
	if res.ErrCode != 0 || res.AccessToken == "" {
		return "", fmt.Errorf("wecom gettoken failed (%d): %s", res.ErrCode, res.ErrMsg)
	}
	d.token = res.AccessToken
	ttl := time.Duration(res.ExpiresIn-120) * time.Second
	if ttl < time.Minute {
		ttl = time.Minute
	}
	d.tokenExp = time.Now().Add(ttl)
	return d.token, nil
}

// Start runs the loopback/configured HTTP callback server when CallbackListen
// is set; otherwise it stays idle in outbound-push-only mode until ctx ends.
func (d *WeComDriver) Start(ctx context.Context, onMsg func(InboundMessage), _ func(ApprovalCallback)) error {
	listen := strings.TrimSpace(d.cfg.CallbackListen)
	if listen == "" {
		<-ctx.Done()
		return nil
	}
	path := strings.TrimSpace(d.cfg.CallbackPath)
	if path == "" {
		path = "/hooks/wecom"
	}
	mux := http.NewServeMux()
	mux.HandleFunc(path, d.CallbackHandler(onMsg))
	srv := &http.Server{
		Addr:              listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

// CallbackHandler returns an http.HandlerFunc implementing WeCom's URL
// verification (GET) and encrypted XML message delivery (POST).
func (d *WeComDriver) CallbackHandler(onMsg func(InboundMessage)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		sig := q.Get("msg_signature")
		ts := q.Get("timestamp")
		nonce := q.Get("nonce")

		if r.Method == http.MethodGet {
			echostr := q.Get("echostr")
			if !VerifyWeComSignature(d.cfg.Token, ts, nonce, echostr, sig) {
				http.Error(w, "invalid signature", http.StatusForbidden)
				return
			}
			if status, msg := d.checkTimestampAndNonce(ts, nonce); status != 0 {
				http.Error(w, msg, status)
				return
			}
			plain, err := DecryptWeComMessage(d.cfg.EncodingAESKey, echostr, d.cfg.CorpID)
			if err != nil {
				http.Error(w, "decrypt failed", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(plain)
			return
		}

		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "read failed", http.StatusBadRequest)
			return
		}
		var env struct {
			Encrypt string `xml:"Encrypt"`
		}
		if err := xml.Unmarshal(body, &env); err != nil || env.Encrypt == "" {
			http.Error(w, "invalid xml", http.StatusBadRequest)
			return
		}
		if !VerifyWeComSignature(d.cfg.Token, ts, nonce, env.Encrypt, sig) {
			http.Error(w, "invalid signature", http.StatusForbidden)
			return
		}
		if status, msg := d.checkTimestampAndNonce(ts, nonce); status != 0 {
			http.Error(w, msg, status)
			return
		}
		plain, err := DecryptWeComMessage(d.cfg.EncodingAESKey, env.Encrypt, d.cfg.CorpID)
		if err != nil {
			http.Error(w, "decrypt failed", http.StatusBadRequest)
			return
		}
		var msg struct {
			FromUserName string `xml:"FromUserName"`
			MsgType      string `xml:"MsgType"`
			Content      string `xml:"Content"`
			MsgId        string `xml:"MsgId"`
		}
		if err := xml.Unmarshal(plain, &msg); err == nil && msg.FromUserName != "" && onMsg != nil {
			if msg.MsgType == "text" && strings.TrimSpace(msg.Content) != "" {
				in := InboundMessage{
					Platform:  PlatformWeCom,
					MessageID: msg.MsgId,
					ChatID:    msg.FromUserName,
					UserID:    msg.FromUserName,
					Text:      strings.TrimSpace(msg.Content),
					Timestamp: time.Now(),
				}
				sem := d.workerSem()
				select {
				case sem <- struct{}{}:
					go func() {
						defer func() {
							_ = recover()
							<-sem
						}()
						onMsg(in)
					}()
				default:
					// Release the replay marker so WeCom retries after 503 are
					// processed instead of rejected as replayed.
					d.forgetNonce(ts, nonce)
					http.Error(w, "worker pool busy", http.StatusServiceUnavailable)
					return
				}
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("success"))
	}
}

func (d *WeComDriver) SendText(ctx context.Context, chatID, text string) (string, error) {
	return d.sendPayload(ctx, map[string]any{
		"touser":  chatID,
		"msgtype": "text",
		"agentid": d.cfg.AgentID,
		"text":    map[string]string{"content": text},
	})
}

func (d *WeComDriver) SendCard(ctx context.Context, chatID string, card OutboundCard) (string, error) {
	return d.sendPayload(ctx, map[string]any{
		"touser":  chatID,
		"msgtype": "markdown",
		"agentid": d.cfg.AgentID,
		"markdown": map[string]string{
			"content": fmt.Sprintf("### %s\n%s", card.Title, card.BodyMD),
		},
	})
}

func (d *WeComDriver) UpdateCard(_ context.Context, _, _ string, _ OutboundCard) error {
	return fmt.Errorf("wecom markdown message does not support in-place update")
}

func (d *WeComDriver) sendPayload(ctx context.Context, payload map[string]any) (string, error) {
	tok, err := d.accessToken(ctx)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.apiBase()+"/cgi-bin/message/send?access_token="+url.QueryEscape(tok), bytes.NewReader(body))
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
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
		return "", fmt.Errorf("wecom send HTTP %d", resp.StatusCode)
	}
	var res struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
		MsgID   string `json:"msgid"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&res); err != nil {
		return "", err
	}
	if res.ErrCode != 0 {
		return "", fmt.Errorf("wecom send failed (%d): %s", res.ErrCode, res.ErrMsg)
	}
	return res.MsgID, nil
}

// VerifyWeComSignature checks WeCom's official SHA1 callback signature in
// constant time.
func VerifyWeComSignature(token, timestamp, nonce, encrypt, wantSig string) bool {
	if token == "" || wantSig == "" {
		return false
	}
	parts := []string{token, timestamp, nonce, encrypt}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	got := hex.EncodeToString(sum[:])
	return hmac.Equal([]byte(got), []byte(strings.ToLower(strings.TrimSpace(wantSig))))
}

// DecryptWeComMessage decrypts a base64 WeCom AES-256-CBC payload and verifies
// the trailing CorpID matches expectedCorpID.
func DecryptWeComMessage(encodingAESKey, cipherB64, expectedCorpID string) ([]byte, error) {
	aesKey, err := base64.StdEncoding.DecodeString(encodingAESKey + "=")
	if err != nil || len(aesKey) != 32 {
		return nil, fmt.Errorf("wecom: invalid encoding_aes_key")
	}
	ciphertext, err := base64.StdEncoding.DecodeString(cipherB64)
	if err != nil || len(ciphertext) < aes.BlockSize || len(ciphertext)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("wecom: invalid ciphertext length")
	}
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, aesKey[:aes.BlockSize]).CryptBlocks(plain, ciphertext)

	// Strip PKCS#7 padding (WeCom uses 32-byte block padding).
	pad := int(plain[len(plain)-1])
	if pad < 1 || pad > 32 || pad > len(plain) {
		return nil, fmt.Errorf("wecom: invalid pkcs7 padding")
	}
	plain = plain[:len(plain)-pad]
	if len(plain) < 20 {
		return nil, fmt.Errorf("wecom: decrypted frame too short")
	}
	msgLen := binary.BigEndian.Uint32(plain[16:20])
	if int(20+msgLen) > len(plain) {
		return nil, fmt.Errorf("wecom: decrypted length exceeds frame")
	}
	msg := plain[20 : 20+msgLen]
	corpID := string(plain[20+msgLen:])
	if expectedCorpID == "" || corpID != expectedCorpID {
		return nil, fmt.Errorf("wecom: corp_id mismatch")
	}
	return msg, nil
}
