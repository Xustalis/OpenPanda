// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type fakeDriver struct {
	name string

	mu      sync.Mutex
	texts   []string
	cards   []OutboundCard
	updated []OutboundCard
}

func (f *fakeDriver) Name() string { return f.name }
func (f *fakeDriver) Start(ctx context.Context, _ func(InboundMessage), _ func(ApprovalCallback)) error {
	<-ctx.Done()
	return nil
}
func (f *fakeDriver) SendText(_ context.Context, _, text string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.texts = append(f.texts, text)
	return fmt.Sprintf("msg-%d", len(f.texts)), nil
}
func (f *fakeDriver) SendCard(_ context.Context, _ string, card OutboundCard) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cards = append(f.cards, card)
	return fmt.Sprintf("card-%d", len(f.cards)), nil
}
func (f *fakeDriver) UpdateCard(_ context.Context, _, _ string, card OutboundCard) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updated = append(f.updated, card)
	return nil
}

type fakeSink struct {
	mu           sync.Mutex
	lastSession  string
	lastPrompt   string
	askCalls     int
	lastApproval string
}

func (s *fakeSink) Ask(_ context.Context, sid, text string, _ []string, onProg func(AskProgress)) (string, error) {
	s.mu.Lock()
	s.lastSession = sid
	s.lastPrompt = text
	s.askCalls++
	s.mu.Unlock()
	if onProg != nil {
		onProg(AskProgress{Phase: "running", Note: "正在调用构建机"})
	}
	return "已完成：" + text, nil
}
func (s *fakeSink) ResolveApproval(_ context.Context, taskID, action, scope string) (string, error) {
	s.mu.Lock()
	s.lastApproval = fmt.Sprintf("%s:%s:%s", taskID, action, scope)
	s.mu.Unlock()
	return "已执行 " + action + " (" + taskID + ")", nil
}
func (s *fakeSink) StatusSummary(_ context.Context) (string, error) { return "online: 2 nodes", nil }
func (s *fakeSink) NodesSummary(_ context.Context) (string, error) {
	return "- macbook\n- build-box", nil
}
func (s *fakeSink) CancelSession(_ context.Context, sid string) (string, error) {
	return "canceled " + sid, nil
}
func (s *fakeSink) TranscribeAudio(_ context.Context, _ string) (string, error) { return "", nil }

func TestGatewayPairingAllowlistDedupAndApproval(t *testing.T) {
	db := testdb.Open(t)
	store := NewStore(db)
	sink := &fakeSink{}
	gw := NewGateway(store, sink, nil)
	drv := &fakeDriver{name: PlatformFeishu}
	gw.Register(drv)

	ctx := context.Background()

	// 1. Unpaired user message is silently dropped.
	gw.HandleMessage(ctx, InboundMessage{
		Platform: PlatformFeishu, MessageID: "m1", ChatID: "chat1", UserID: "ou_stranger", Text: "run rm -rf",
	})
	if sink.askCalls != 0 || len(drv.cards) != 0 || len(drv.texts) != 0 {
		t.Fatalf("unpaired user should be dropped silently: asks=%d cards=%d texts=%d", sink.askCalls, len(drv.cards), len(drv.texts))
	}

	// 2. Pair with 6-digit code.
	pc, err := store.CreatePairingCode(ctx, "", 5*time.Minute)
	if err != nil {
		t.Fatalf("CreatePairingCode: %v", err)
	}
	gw.HandleMessage(ctx, InboundMessage{
		Platform: PlatformFeishu, MessageID: "m2", ChatID: "chat1", UserID: "ou_owner", UserName: "Owner", Text: "/pair " + pc.Code,
	})
	if len(drv.cards) != 1 || !strings.Contains(drv.cards[0].Title, "配对成功") {
		t.Fatalf("expected pairing success card, got %+v", drv.cards)
	}

	// Code cannot be reused by another user.
	gw.HandleMessage(ctx, InboundMessage{
		Platform: PlatformFeishu, MessageID: "m3", ChatID: "chat2", UserID: "ou_stranger", Text: "/pair " + pc.Code,
	})
	if ok, _ := store.IsPaired(ctx, PlatformFeishu, "ou_stranger", ""); ok {
		t.Fatal("consumed pairing code must not bind a second user")
	}

	// 3. Paired user message triggers Ask and deduplicates replays.
	gw.HandleMessage(ctx, InboundMessage{
		Platform: PlatformFeishu, MessageID: "m4", ChatID: "chat1", UserID: "ou_owner", Text: "帮我跑测试",
	})
	gw.HandleMessage(ctx, InboundMessage{
		Platform: PlatformFeishu, MessageID: "m4", ChatID: "chat1", UserID: "ou_owner", Text: "帮我跑测试",
	})
	if sink.askCalls != 1 {
		t.Fatalf("askCalls = %d, want 1 (dedup failed)", sink.askCalls)
	}
	if len(drv.updated) == 0 || !strings.Contains(drv.updated[len(drv.updated)-1].BodyMD, "已完成：帮我跑测试") {
		t.Fatalf("expected final updated card with reply, got %+v", drv.updated)
	}

	// 4. PushApproval broadcasts card and ApprovalCallback resolves it.
	if err := gw.PushApproval(ctx, ApprovalRequest{
		TaskID: "task_abc", Title: "Deploy build", NodeName: "build-box", Summary: "Run deploy.sh",
	}); err != nil {
		t.Fatalf("PushApproval: %v", err)
	}
	lastCard := drv.cards[len(drv.cards)-1]
	if lastCard.Severity != SeverityApproval || len(lastCard.Actions) != 3 {
		t.Fatalf("unexpected approval card: %+v", lastCard)
	}
	gw.HandleApprovalCallback(ctx, ApprovalCallback{
		Platform: PlatformFeishu, UserID: "ou_owner", ChatID: "chat1",
		TaskID: "task_abc", Action: "approve", Scope: "session", MessageID: "card-9",
	})
	if sink.lastApproval != "task_abc:approve:session" {
		t.Fatalf("lastApproval = %q, want task_abc:approve:session", sink.lastApproval)
	}

	// 5. Revoke binding immediately blocks subsequent messages.
	bindings, err := store.ListBindings(ctx)
	if err != nil || len(bindings) != 1 {
		t.Fatalf("ListBindings = %+v, err=%v", bindings, err)
	}
	if err := store.RevokeBinding(ctx, bindings[0].BindingID); err != nil {
		t.Fatalf("RevokeBinding: %v", err)
	}
	gw.HandleMessage(ctx, InboundMessage{
		Platform: PlatformFeishu, MessageID: "m5", ChatID: "chat1", UserID: "ou_owner", Text: "after revoke",
	})
	if sink.askCalls != 1 {
		t.Fatalf("revoked binding must not invoke Ask, got askCalls=%d", sink.askCalls)
	}
}

func TestFeishuDriverWebSocketRoundTrip(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/callback/ws/endpoint":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]string{"URL": wsURL},
			})
		case "/ws":
			c, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			ev := `{"header":{"event_type":"im.message.receive_v1","event_id":"e1"},"event":{"sender":{"sender_id":{"open_id":"ou_1"}},"message":{"message_id":"om_1","chat_id":"oc_1","message_type":"text","content":"{\"text\":\"hello panda\"}"}}}`
			_ = c.WriteMessage(websocket.TextMessage, []byte(ev))
			time.Sleep(150 * time.Millisecond)
		}
	}))
	defer srv.Close()

	drv := NewFeishuDriver(config.FeishuConfig{
		Enabled: true, AppID: "cli_1", AppSecret: "sec_1", Domain: srv.URL,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	gotCh := make(chan InboundMessage, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- drv.Start(ctx, func(m InboundMessage) {
			gotCh <- m
			cancel()
		}, nil)
	}()

	select {
	case m := <-gotCh:
		if m.Platform != PlatformFeishu || m.UserID != "ou_1" || m.Text != "hello panda" {
			t.Fatalf("unexpected feishu msg: %+v", m)
		}
	case err := <-errCh:
		t.Fatalf("drv.Start exited early: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for feishu ws message")
	}
}

func TestFeishuDriverBinaryProtobufFrameAndACK(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	ackCh := make(chan feishuPBFrame, 1)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/callback/ws/endpoint":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?service_id=42"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"URL": wsURL},
			})
		case "/ws":
			c, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			ev := `{"header":{"event_type":"im.message.receive_v1","event_id":"e_pb"},"event":{"sender":{"sender_id":{"open_id":"ou_pb"}},"message":{"message_id":"om_pb","chat_id":"oc_pb","message_type":"text","content":"{\"text\":\"pb hello\"}"}}}`
			inFrame := feishuPBFrame{
				SeqID:   7,
				LogID:   99,
				Service: 42,
				Method:  1,
				Headers: []feishuPBHeader{{Key: "type", Value: "event"}},
				Payload: []byte(ev),
			}
			_ = c.WriteMessage(websocket.BinaryMessage, inFrame.Marshal())
			if mt, raw, err := c.ReadMessage(); err == nil && mt == websocket.BinaryMessage {
				if ack, err := unmarshalFeishuPBFrame(raw); err == nil {
					ackCh <- ack
				}
			}
		}
	}))
	defer srv.Close()

	drv := NewFeishuDriver(config.FeishuConfig{
		Enabled: true, AppID: "cli_1", AppSecret: "sec_1", Domain: srv.URL,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	gotCh := make(chan InboundMessage, 1)
	go func() {
		_ = drv.Start(ctx, func(m InboundMessage) {
			gotCh <- m
		}, nil)
	}()

	select {
	case m := <-gotCh:
		if m.UserID != "ou_pb" || m.Text != "pb hello" {
			t.Fatalf("unexpected pb msg: %+v", m)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for feishu pb event")
	}

	select {
	case ack := <-ackCh:
		if ack.SeqID != 7 || ack.Method != 1 || string(ack.Payload) != `{"code":200}` {
			t.Fatalf("unexpected feishu pb ack: %+v payload=%q", ack, string(ack.Payload))
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for feishu pb ACK")
	}
}

func TestWeComCryptoAndCallbackHandler(t *testing.T) {
	rawKey := bytes.Repeat([]byte{0x42}, 32)
	encodingAESKey := strings.TrimRight(base64.StdEncoding.EncodeToString(rawKey), "=")
	corpID := "ww_test_corp"
	token := "test_token"

	encryptWeCom := func(plain []byte) string {
		var buf bytes.Buffer
		buf.Write(bytes.Repeat([]byte{'R'}, 16))
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(plain)))
		buf.Write(lenBuf[:])
		buf.Write(plain)
		buf.WriteString(corpID)
		pad := 32 - (buf.Len() % 32)
		buf.Write(bytes.Repeat([]byte{byte(pad)}, pad))
		block, _ := aes.NewCipher(rawKey)
		out := make([]byte, buf.Len())
		cipher.NewCBCEncrypter(block, rawKey[:aes.BlockSize]).CryptBlocks(out, buf.Bytes())
		return base64.StdEncoding.EncodeToString(out)
	}
	signWeCom := func(ts, nonce, enc string) string {
		parts := []string{token, ts, nonce, enc}
		sort.Strings(parts)
		sum := sha1.Sum([]byte(strings.Join(parts, "")))
		return hex.EncodeToString(sum[:])
	}

	drv := NewWeComDriver(config.WeComConfig{
		Enabled: true, CorpID: corpID, AgentID: 10001, Secret: "sec",
		Token: token, EncodingAESKey: encodingAESKey,
	})

	// 1. GET URL verification.
	echoEnc := encryptWeCom([]byte("verify_ok_123"))
	sig := signWeCom("1700000000", "nonce1", echoEnc)
	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/hooks/wecom?msg_signature=%s&timestamp=1700000000&nonce=nonce1&echostr=%s",
			url.QueryEscape(sig), url.QueryEscape(echoEnc)), nil)
	rec := httptest.NewRecorder()
	drv.CallbackHandler(nil)(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "verify_ok_123" {
		t.Fatalf("GET verify failed: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// 2. POST encrypted text message.
	xmlInner := `<xml><FromUserName>zhangsan</FromUserName><MsgType>text</MsgType><Content>/status</Content><MsgId>999</MsgId></xml>`
	msgEnc := encryptWeCom([]byte(xmlInner))
	sig2 := signWeCom("1700000001", "nonce2", msgEnc)
	postBody := fmt.Sprintf(`<xml><Encrypt>%s</Encrypt></xml>`, msgEnc)
	gotCh := make(chan InboundMessage, 1)
	req2 := httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/hooks/wecom?msg_signature=%s&timestamp=1700000001&nonce=nonce2", sig2),
		strings.NewReader(postBody))
	rec2 := httptest.NewRecorder()
	drv.CallbackHandler(func(m InboundMessage) { gotCh <- m })(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("POST callback code = %d", rec2.Code)
	}
	select {
	case m := <-gotCh:
		if m.Platform != PlatformWeCom || m.UserID != "zhangsan" || m.Text != "/status" {
			t.Fatalf("unexpected wecom msg: %+v", m)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for wecom inbound msg")
	}
}
