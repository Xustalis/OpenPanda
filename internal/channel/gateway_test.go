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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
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
	fixedNow := time.Unix(1700000000, 0)
	drv.now = func() time.Time { return fixedNow }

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
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("GET verify Content-Type = %q, want text/plain; charset=utf-8", ct)
	}

	// Replayed nonce must be rejected.
	recReplay := httptest.NewRecorder()
	drv.CallbackHandler(nil)(recReplay, req)
	if recReplay.Code != http.StatusForbidden {
		t.Fatalf("replayed GET verify code = %d, want 403", recReplay.Code)
	}

	// Stale timestamp must be rejected.
	staleTS := strconv.FormatInt(fixedNow.Add(-wecomTimestampWindow-time.Minute).Unix(), 10)
	staleSig := signWeCom(staleTS, "nonce-stale", echoEnc)
	reqStale := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/hooks/wecom?msg_signature=%s&timestamp=%s&nonce=nonce-stale&echostr=%s",
			url.QueryEscape(staleSig), staleTS, url.QueryEscape(echoEnc)), nil)
	recStale := httptest.NewRecorder()
	drv.CallbackHandler(nil)(recStale, reqStale)
	if recStale.Code != http.StatusForbidden {
		t.Fatalf("stale GET verify code = %d, want 403", recStale.Code)
	}

	// Signature comparison is case-insensitive and uses constant-time equality.
	if !VerifyWeComSignature(token, "1700000000", "nonce1", echoEnc, strings.ToUpper(sig)) {
		t.Fatal("VerifyWeComSignature should accept valid uppercase hex signature")
	}
	if VerifyWeComSignature(token, "1700000000", "nonce1", echoEnc, sig[:len(sig)-1]+"z") {
		t.Fatal("VerifyWeComSignature accepted invalid signature")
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

func TestPairingCodeRateLimitAndLockout(t *testing.T) {
	store := NewStore(testdb.Open(t))
	ctx := context.Background()
	pc, err := store.CreatePairingCode(ctx, PlatformTelegram, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < pairingUserMaxFails; i++ {
		if _, err := store.ConsumePairingCode(ctx, "000000", PlatformTelegram, "attacker", "c1", "a"); !errors.Is(err, ErrInvalidPairingCode) {
			t.Fatalf("attempt %d: err=%v, want ErrInvalidPairingCode", i, err)
		}
	}
	if _, err := store.ConsumePairingCode(ctx, pc.Code, PlatformTelegram, "attacker", "c1", "a"); !errors.Is(err, ErrPairingRateLimited) {
		t.Fatalf("expected ErrPairingRateLimited after max user fails, got %v", err)
	}
	// Another 5 failures from a second user hit global lockout and invalidate pc.Code.
	for i := 0; i < pairingUserMaxFails; i++ {
		_, _ = store.ConsumePairingCode(ctx, "111111", PlatformTelegram, "attacker2", "c2", "a2")
	}
	if _, err := store.ConsumePairingCode(ctx, pc.Code, PlatformTelegram, "owner", "c3", "o"); !errors.Is(err, ErrPairingRateLimited) {
		t.Fatalf("expected ErrPairingRateLimited after global lockout, got %v", err)
	}
}

func TestPairingGlobalLockoutExpiresAndMapPrunesExpired(t *testing.T) {
	store := NewStore(testdb.Open(t))
	now := time.Unix(1_700_000_000, 0)
	store.now = func() time.Time { return now }
	ctx := context.Background()

	if _, err := store.CreatePairingCode(ctx, PlatformTelegram, 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < pairingGlobalMaxFails; i++ {
		uid := fmt.Sprintf("attacker-%d", i)
		_, _ = store.ConsumePairingCode(ctx, "000000", PlatformTelegram, uid, "c", uid)
	}
	pc2, err := store.CreatePairingCode(ctx, PlatformTelegram, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Trigger global lockout again without issuing a new code afterwards.
	for i := 0; i < pairingGlobalMaxFails; i++ {
		uid := fmt.Sprintf("bot-%d", i)
		_, _ = store.ConsumePairingCode(ctx, "999999", PlatformTelegram, uid, "c", uid)
	}
	if allowed, _ := store.reservePairingAttempt("owner"); allowed {
		t.Fatal("expected global lockout before window expires")
	}
	// Advance clock past pairingFailWindow: global lockout expires automatically.
	now = now.Add(pairingFailWindow + time.Second)
	if allowed, _ := store.reservePairingAttempt("owner"); !allowed {
		t.Fatal("expected global lockout to expire after pairingFailWindow")
	}
	store.refundPairingAttempt("owner")

	// Fill map with expired buckets; pruning before cap allows a fresh user.
	store.pairMu.Lock()
	for i := 0; i < pairingFailMapCap; i++ {
		store.pairFails[fmt.Sprintf("old-%d", i)] = &pairingFailBucket{
			fails:   pairingUserMaxFails,
			resetAt: now.Add(-time.Second),
		}
	}
	store.pairMu.Unlock()
	if allowed, _ := store.reservePairingAttempt("fresh-user"); !allowed {
		t.Fatal("expected expired buckets to be pruned before pairingFailMapCap rejects new user")
	}
	_ = pc2
}

func TestIsPairedPreservesExistingChatAndGatewayHardening(t *testing.T) {
	db := testdb.Open(t)
	store := NewStore(db)
	ctx := context.Background()

	// Unpaired spam must not grow channel_delivery_dedup.
	sink := &fakeSink{}
	gw := NewGateway(store, sink, nil)
	drv := &fakeDriver{name: PlatformTelegram}
	gw.Register(drv)
	for i := 0; i < 5; i++ {
		gw.HandleMessage(ctx, InboundMessage{
			Platform: PlatformTelegram, MessageID: fmt.Sprintf("spam-%d", i),
			ChatID: "999", UserID: "stranger", Text: "hello",
		})
	}
	var dedupCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM channel_delivery_dedup`).Scan(&dedupCount); err != nil {
		t.Fatal(err)
	}
	if dedupCount != 0 {
		t.Fatalf("unpaired spam inserted %d rows into channel_delivery_dedup", dedupCount)
	}

	// Paired DM binding must not be overwritten by a group chat ID.
	if _, err := store.UpsertBinding(ctx, PlatformTelegram, "owner1", "owner1", "Owner"); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.IsPaired(ctx, PlatformTelegram, "owner1", "-100123456"); err != nil || !ok {
		t.Fatalf("IsPaired = %v, %v", ok, err)
	}
	bindings, err := store.ListBindings(ctx)
	if err != nil || len(bindings) != 1 || bindings[0].ExternalChatID != "owner1" {
		t.Fatalf("group chat overwrote DM binding: %+v err=%v", bindings, err)
	}

	// Invalid approval scope must be rejected before calling ResolveApproval.
	gw.HandleMessage(ctx, InboundMessage{
		Platform: PlatformTelegram, MessageID: "m-bad-scope",
		ChatID: "owner1", UserID: "owner1", Text: "/approve task1 forever",
	})
	if sink.lastApproval != "" {
		t.Fatalf("invalid approval scope reached sink: %q", sink.lastApproval)
	}

	// Error messages returned to IM must be redacted.
	errSink := &erroringSink{err: errors.New("upstream failed with sk-1234567890abcdefghijklmnop")}
	gw2 := NewGateway(store, errSink, nil)
	drv2 := &fakeDriver{name: PlatformTelegram}
	gw2.Register(drv2)
	gw2.HandleMessage(ctx, InboundMessage{
		Platform: PlatformTelegram, MessageID: "m-err",
		ChatID: "owner1", UserID: "owner1", Text: "trigger error",
	})
	if len(drv2.cards) == 0 || strings.Contains(drv2.cards[0].BodyMD, "sk-1234567890abcdefghijklmnop") {
		t.Fatalf("secret leaked in IM error reply: %+v", drv2.cards)
	}
}

type erroringSink struct {
	fakeSink
	err error
}

func (s *erroringSink) Ask(context.Context, string, string, []string, func(AskProgress)) (string, error) {
	return "", s.err
}

type failFastDriver struct {
	name string
	err  error
}

func (f *failFastDriver) Name() string { return f.name }
func (f *failFastDriver) Start(context.Context, func(InboundMessage), func(ApprovalCallback)) error {
	return f.err
}
func (f *failFastDriver) SendText(context.Context, string, string) (string, error) { return "", nil }
func (f *failFastDriver) SendCard(context.Context, string, OutboundCard) (string, error) {
	return "", nil
}
func (f *failFastDriver) UpdateCard(context.Context, string, string, OutboundCard) error { return nil }

func TestGatewayRunDriverLoopDoesNotMarkImmediateFailureConnected(t *testing.T) {
	old := driverReadyDelay
	driverReadyDelay = 50 * time.Millisecond
	t.Cleanup(func() { driverReadyDelay = old })

	gw := NewGateway(NewStore(testdb.Open(t)), &fakeSink{}, nil)
	drv := &failFastDriver{name: PlatformQQ, err: errors.New("auth failed")}
	gw.Register(drv)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	gw.runDriverLoop(ctx, drv)
	for _, st := range gw.Statuses() {
		if st.Platform == PlatformQQ && st.Connected {
			t.Fatalf("immediate-failure driver reported Connected=true: %+v", st)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestTelegramRedactsTokenAndDropsOversizedCallbackData(t *testing.T) {
	const secretToken = "123456:ABCDEF-secret-token"
	var sentPayload map[string]any
	drv := NewTelegramDriver(config.TelegramConfig{
		Enabled:    true,
		BotToken:   secretToken,
		APIBaseURL: "https://api.telegram.test",
	})
	drv.client = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "getMe") {
				return nil, fmt.Errorf("dial failed for %s", req.URL.String())
			}
			_ = json.NewDecoder(req.Body).Decode(&sentPayload)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":7}}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	if _, err := drv.GetMe(context.Background()); err == nil || strings.Contains(err.Error(), secretToken) {
		t.Fatalf("Telegram error leaked BotToken: %v", err)
	}
	if _, err := drv.SendCard(context.Background(), "42", OutboundCard{
		Title:  "Approve",
		BodyMD: "body",
		Actions: []CardAction{
			{Label: "Huge", Action: "approve", TaskID: strings.Repeat("t", 80), Scope: "once"},
			{Label: "OK", Action: "approve", TaskID: "t1", Scope: "once"},
		},
	}); err != nil {
		t.Fatalf("SendCard: %v", err)
	}
	markup, ok := sentPayload["reply_markup"].(map[string]any)
	if !ok {
		t.Fatalf("expected reply_markup with valid button, got %+v", sentPayload)
	}
	rows := markup["inline_keyboard"].([]any)
	row := rows[0].([]any)
	if len(row) != 1 {
		t.Fatalf("expected oversized callback button omitted, got %+v", row)
	}
}

func TestDingTalkWebhookSSRFAndWSValidation(t *testing.T) {
	for _, bad := range []string{
		"http://oapi.dingtalk.com/robot/send",
		"https://user:pass@oapi.dingtalk.com/robot/send",
		"https://127.0.0.1/robot/send",
		"https://169.254.169.254/latest/meta-data",
		"https://10.0.0.1/internal",
	} {
		if _, err := validateDingTalkWebhook(bad); err == nil {
			t.Fatalf("expected DingTalk webhook %q to be refused", bad)
		}
	}
	if _, err := validateDingTalkWebhook("https://oapi.dingtalk.com/robot/send?access_token=abc"); err != nil {
		t.Fatalf("expected valid DingTalk webhook allowed, got %v", err)
	}
	if err := validateChannelWSURL("dingtalk", "ws://evil.example.com/stream"); err == nil {
		t.Fatal("expected non-loopback ws:// URL to be refused")
	}
	if err := validateChannelWSURL("dingtalk", "wss://wss-open-connection.dingtalk.com/connect"); err != nil {
		t.Fatalf("expected wss:// URL allowed, got %v", err)
	}
	client := newDingTalkWebhookClient(time.Second)
	origReq, _ := http.NewRequest(http.MethodPost, "https://oapi.dingtalk.com/robot/send", nil)
	crossHostReq, _ := http.NewRequest(http.MethodPost, "https://evil.example.com/hook", nil)
	if err := client.CheckRedirect(crossHostReq, []*http.Request{origReq}); err == nil {
		t.Fatal("expected cross-host webhook redirect to be refused")
	}
	downgradeReq, _ := http.NewRequest(http.MethodPost, "http://oapi.dingtalk.com/robot/send", nil)
	if err := client.CheckRedirect(downgradeReq, []*http.Request{origReq}); err == nil {
		t.Fatal("expected http downgrade webhook redirect to be refused")
	}
}

func TestFeishuPBRejectsLengthOverflow(t *testing.T) {
	// Field 8 (payload), wire type 2 (length-delimited): tag = (8<<3)|2 = 0x42.
	// Length = 0xffffffffffffffff (max uint64, becomes -1 when cast to int).
	var buf []byte
	buf = append(buf, 0x42)
	buf = binary.AppendUvarint(buf, ^uint64(0))
	if _, err := unmarshalFeishuPBFrame(buf); err == nil {
		t.Fatal("expected unmarshalFeishuPBFrame to reject uint64 length overflow")
	}
	hBuf := append([]byte{0x0a}, binary.AppendUvarint(nil, ^uint64(0))...)
	if _, err := unmarshalFeishuPBHeader(hBuf); err == nil {
		t.Fatal("expected unmarshalFeishuPBHeader to reject uint64 length overflow")
	}
}

type panicDriver struct {
	fakeDriver
}

func (p *panicDriver) Start(context.Context, func(InboundMessage), func(ApprovalCallback)) error {
	panic("boom")
}

type secretReplySink struct {
	fakeSink
	calls int
}

func (s *secretReplySink) Ask(context.Context, string, string, []string, func(AskProgress)) (string, error) {
	return "token sk-1234567890abcdefghijklmnop done", nil
}
func (s *secretReplySink) ResolveApproval(context.Context, string, string, string) (string, error) {
	s.calls++
	return "ok", nil
}

func TestGatewayPanicRecoveryOutboundRedactionAndApprovalDedup(t *testing.T) {
	db := testdb.Open(t)
	store := NewStore(db)
	ctx := context.Background()
	if _, err := store.UpsertBinding(ctx, PlatformFeishu, "owner", "chat1", "Owner"); err != nil {
		t.Fatal(err)
	}
	sink := &secretReplySink{}
	gw := NewGateway(store, sink, nil)
	drv := &fakeDriver{name: PlatformFeishu}
	gw.Register(drv)

	// Outbound reply redaction.
	gw.HandleMessage(ctx, InboundMessage{
		Platform: PlatformFeishu, MessageID: "m-redact", ChatID: "chat1", UserID: "owner", Text: "show key",
	})
	if len(drv.updated) == 0 || strings.Contains(drv.updated[len(drv.updated)-1].BodyMD, "sk-1234567890abcdefghijklmnop") {
		t.Fatalf("outbound reply leaked secret: %+v", drv.updated)
	}

	// Duplicate approval callback runs once.
	cb := ApprovalCallback{
		Platform: PlatformFeishu, UserID: "owner", ChatID: "chat1",
		TaskID: "t1", Action: "approve", Scope: "once", MessageID: "card-7",
	}
	gw.HandleApprovalCallback(ctx, cb)
	gw.HandleApprovalCallback(ctx, cb)
	if sink.calls != 1 {
		t.Fatalf("duplicate approval callback executed %d times, want 1", sink.calls)
	}

	// Panic recovery in runDriverLoop records error instead of crashing.
	pDrv := &panicDriver{fakeDriver: fakeDriver{name: PlatformQQ}}
	gw.Register(pDrv)
	pCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	gw.runDriverLoop(pCtx, pDrv)
	foundPanic := false
	for _, st := range gw.Statuses() {
		if st.Platform == PlatformQQ && !st.Connected {
			foundPanic = true
		}
	}
	if !foundPanic {
		t.Fatalf("expected panicked driver marked disconnected: %+v", gw.Statuses())
	}
}

func TestGatewayBroadcastProactiveDedupAndPlatformFilter(t *testing.T) {
	db := testdb.Open(t)
	store := NewStore(db)
	ctx := context.Background()
	for _, plat := range []string{PlatformFeishu, PlatformTelegram} {
		code, err := store.CreatePairingCode(ctx, plat, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConsumePairingCode(ctx, code.Code, plat, "u1", "chat-"+plat, "Owner"); err != nil {
			t.Fatal(err)
		}
	}
	gw := NewGateway(store, nil, nil)
	feishu := &fakeDriver{name: PlatformFeishu}
	tg := &fakeDriver{name: PlatformTelegram}
	gw.Register(feishu)
	gw.Register(tg)

	notice := ProactiveNotice{
		Key:         "briefing:2026-12-26",
		Body:        "早安，记得带上 key=sk-1234567890abcdefghijklmnop",
		Category:    "briefing",
		Urgency:     "gentle",
		PartnerName: "Panda",
	}
	sent := gw.BroadcastProactive(ctx, notice, []string{PlatformFeishu})
	if sent != 1 || len(feishu.cards) != 1 || len(tg.cards) != 0 {
		t.Fatalf("platform filter failed: sent=%d feishu=%d tg=%d", sent, len(feishu.cards), len(tg.cards))
	}
	if strings.Contains(feishu.cards[0].BodyMD, "sk-1234567890abcdefghijklmnop") {
		t.Fatalf("proactive broadcast leaked secret: %+v", feishu.cards[0])
	}
	// Duplicate key must not resend on the same platform.
	if dup := gw.BroadcastProactive(ctx, notice, []string{PlatformFeishu}); dup != 0 {
		t.Fatalf("duplicate proactive broadcast sent %d times, want 0", dup)
	}
	// All-platform broadcast delivers to telegram only (feishu already claimed).
	if rest := gw.BroadcastProactive(ctx, notice, nil); rest != 1 || len(tg.cards) != 1 {
		t.Fatalf("remaining platform broadcast failed: rest=%d tg=%d", rest, len(tg.cards))
	}
}
