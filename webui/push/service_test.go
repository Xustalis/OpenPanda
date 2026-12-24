// SPDX-License-Identifier: AGPL-3.0-or-later

package push

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func newTestService(t *testing.T) (*Service, *Store) {
	t.Helper()
	db := testdb.Open(t)
	keys, err := GenerateVAPIDKeys("mailto:test@example.com")
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore(db)
	return NewService(keys, store, slog.New(slog.DiscardHandler)), store
}

// testSubscription mints a valid subscriber identity (keypair + auth) and
// returns the private key plus a Subscription pointing at endpoint.
func testSubscription(t *testing.T, endpoint string) (*ecdh.PrivateKey, Subscription) {
	t.Helper()
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	if _, err := rand.Read(authSecret); err != nil {
		t.Fatal(err)
	}
	sub := Subscription{Endpoint: endpoint}
	sub.Keys.P256dh = base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes())
	sub.Keys.Auth = base64.RawURLEncoding.EncodeToString(authSecret)
	return uaPriv, sub
}

func TestSubscribeRejectsMalformed(t *testing.T) {
	svc, _ := newTestService(t)
	bad := Subscription{Endpoint: "https://example.com/push/1"}
	bad.Keys.P256dh = base64.RawURLEncoding.EncodeToString([]byte("short"))
	bad.Keys.Auth = base64.RawURLEncoding.EncodeToString(make([]byte, 16))
	if err := svc.Subscribe(context.Background(), bad); err == nil {
		t.Fatal("expected error for malformed p256dh")
	}
}

func TestNotifyEndToEnd(t *testing.T) {
	var received struct {
		authz string
		enc   string
		ttl   string
		body  []byte
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.authz = r.Header.Get("Authorization")
		received.enc = r.Header.Get("Content-Encoding")
		received.ttl = r.Header.Get("TTL")
		received.body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	svc, _ := newTestService(t)
	svc.client = srv.Client() // trust the test server's self-signed cert
	uaPriv, sub := testSubscription(t, srv.URL+"/push/1")
	if err := svc.Subscribe(context.Background(), sub); err != nil {
		t.Fatal(err)
	}

	want := Notification{Title: "PANDA", Body: "needs review", ID: "t-1", Icon: "/icons/icon-192.png", Badge: "/icons/badge-72.png"}
	if err := svc.Notify(context.Background(), want); err != nil {
		t.Fatal(err)
	}

	if !strings.HasPrefix(received.authz, "vapid t=") || !strings.Contains(received.authz, ", k=") {
		t.Fatalf("authorization = %q", received.authz)
	}
	if received.enc != "aes128gcm" {
		t.Fatalf("content-encoding = %q, want aes128gcm", received.enc)
	}
	if received.ttl != "86400" {
		t.Fatalf("ttl = %q, want 86400", received.ttl)
	}

	pt, err := decryptForTest(received.body, uaPriv, uaPriv.PublicKey().Bytes(), decodeAuth(t, sub))
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	var got Notification
	if err := json.Unmarshal(pt, &got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("notification = %+v, want %+v", got, want)
	}
}

func TestSendRemovesGoneSubscription(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
	}))
	defer srv.Close()

	svc, store := newTestService(t)
	svc.client = srv.Client() // trust the test server's self-signed cert
	_, sub := testSubscription(t, srv.URL+"/push/gone")
	if err := svc.Subscribe(context.Background(), sub); err != nil {
		t.Fatal(err)
	}

	_ = svc.Notify(context.Background(), Notification{Title: "x", Body: "y", ID: "z"})

	subs, err := store.All(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(subs) != 0 {
		t.Fatalf("gone subscription not removed, got %d", len(subs))
	}
}

func TestUnsubscribeRemoves(t *testing.T) {
	svc, store := newTestService(t)
	_, sub := testSubscription(t, "https://example.com/push/1")
	if err := svc.Subscribe(context.Background(), sub); err != nil {
		t.Fatal(err)
	}
	if err := svc.Unsubscribe(context.Background(), sub.Endpoint); err != nil {
		t.Fatal(err)
	}
	subs, _ := store.All(context.Background())
	if len(subs) != 0 {
		t.Fatalf("subscription still present after unsubscribe")
	}
}

// TestSubscribeRejectsNonHTTPS verifies the endpoint validator (P2-4): only
// https endpoints with a host are accepted, so a leaked panel token cannot turn
// the daemon into an SSRF proxy against http:// metadata endpoints or file://.
func TestSubscribeRejectsNonHTTPS(t *testing.T) {
	svc, _ := newTestService(t)
	for _, ep := range []string{
		"http://169.254.169.254/latest/meta-data",
		"file:///etc/passwd",
		"https://", // hostless
	} {
		sub := Subscription{Endpoint: ep}
		sub.Keys.P256dh = "x"
		sub.Keys.Auth = "y"
		if err := svc.Subscribe(context.Background(), sub); err == nil {
			t.Fatalf("endpoint %q: expected validation error", ep)
		}
	}
}

func decodeAuth(t *testing.T, sub Subscription) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(sub.Keys.Auth)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestRedactEndpoint verifies the log scrubbing (L2): the capability-secret
// path never appears, the host is kept, and the hash is stable per path.
func TestRedactEndpoint(t *testing.T) {
	got := redactEndpoint("https://push.example.com/send/secret-token-123")
	if strings.Contains(got, "secret-token-123") {
		t.Fatalf("redacted endpoint leaks path: %q", got)
	}
	if !strings.HasPrefix(got, "https://push.example.com/") {
		t.Fatalf("redacted endpoint dropped scheme/host: %q", got)
	}
	if got != redactEndpoint("https://push.example.com/send/secret-token-123") {
		t.Fatal("redaction must be deterministic so failures stay correlatable")
	}
	if got == redactEndpoint("https://push.example.com/send/other-device") {
		t.Fatal("different paths must hash differently")
	}
	if bad := redactEndpoint("https://"); bad != "[invalid endpoint]" {
		t.Fatalf("hostless endpoint = %q, want [invalid endpoint]", bad)
	}
}

// TestNotifyLogsRedactedEndpoint drives a real send failure and asserts the
// log line carries no usable endpoint URL.
func TestNotifyLogsRedactedEndpoint(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, store := newTestService(t)
	keys, err := GenerateVAPIDKeys("mailto:test@example.com")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	svc := NewService(keys, store, slog.New(slog.NewTextHandler(&logs, nil)))
	svc.client = srv.Client() // trust the test server's self-signed cert

	_, sub := testSubscription(t, srv.URL+"/push/secret-capability")
	if err := svc.Subscribe(context.Background(), sub); err != nil {
		t.Fatal(err)
	}
	if err := svc.Notify(context.Background(), Notification{Title: "x", Body: "y", ID: "z"}); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	if !strings.Contains(out, "push send failed") {
		t.Fatalf("expected a failure log line, got %q", out)
	}
	if strings.Contains(out, "secret-capability") {
		t.Fatalf("log leaked endpoint capability secret: %q", out)
	}
}

// A push endpoint naming the cloud metadata service must be refused. The
// scheme check alone does not catch it: https://169.254.169.254/ has the
// right scheme and still reaches the instance credential service, so the
// daemon would POST to it and the response would decide what happens next.
func TestSubscribeRejectsMetadataEndpoint(t *testing.T) {
	svc, _ := newTestService(t)
	for _, endpoint := range []string{
		"https://169.254.169.254/latest/meta-data/",
		"https://100.100.100.200/latest/meta-data/",
		"https://169.254.1.1/",
	} {
		_, sub := testSubscription(t, endpoint)
		err := svc.Subscribe(context.Background(), sub)
		if err == nil {
			t.Fatalf("endpoint %s was accepted", endpoint)
		}
		if !strings.Contains(err.Error(), "metadata") {
			t.Fatalf("endpoint %s: error = %v, want it to name the metadata address", endpoint, err)
		}
	}
}

// A public push service is the normal case and must still be accepted.
func TestSubscribeAcceptsPublicEndpoint(t *testing.T) {
	svc, _ := newTestService(t)
	_, sub := testSubscription(t, "https://fcm.googleapis.com/fcm/send/abc123")
	if err := svc.Subscribe(context.Background(), sub); err != nil {
		t.Fatalf("public endpoint refused: %v", err)
	}
}

type pushRoundTripFunc func(*http.Request) (*http.Response, error)

func (f pushRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNotifyRefusesRedirect(t *testing.T) {
	var targetHit atomic.Bool
	var logs bytes.Buffer
	_, store := newTestService(t)
	keys, err := GenerateVAPIDKeys("mailto:test@example.com")
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(keys, store, slog.New(slog.NewTextHandler(&logs, nil)))
	tr, ok := svc.client.Transport.(*http.Transport)
	if !ok || tr.Proxy == nil {
		t.Fatal("metadataGuardTransport must wire security.ProxyForRequest")
	}
	// Keep NewService's real CheckRedirect while stubbing transport to avoid loopback sockets.
	svc.client.Transport = pushRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/stolen" {
			targetHit.Store(true)
			return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		}
		return &http.Response{
			StatusCode: http.StatusTemporaryRedirect,
			Status:     "307 Temporary Redirect",
			Header:     http.Header{"Location": []string{"https://evil.example.com/stolen"}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    r,
		}, nil
	})

	_, sub := testSubscription(t, "https://push.example.com/push/1")
	if err := svc.Subscribe(context.Background(), sub); err != nil {
		t.Fatal(err)
	}
	if err := svc.Notify(context.Background(), Notification{Title: "t", Body: "b", ID: "1"}); err != nil {
		t.Fatal(err)
	}
	if targetHit.Load() {
		t.Fatal("push client followed redirect to target server")
	}
	if !strings.Contains(logs.String(), "push service 307") {
		t.Fatalf("expected 307 failure log, got %q", logs.String())
	}
}

func TestNotifyConcurrentAvoidsHeadOfLineStarvation(t *testing.T) {
	releaseSlow := make(chan struct{})
	var fastDone atomic.Int32
	allFastDone := make(chan struct{})

	svc, _ := newTestService(t)
	svc.client.Transport = pushRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/slow" {
			select {
			case <-releaseSlow:
			case <-r.Context().Done():
			}
			return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		}
		if fastDone.Add(1) == 3 {
			close(allFastDone)
		}
		return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})

	for _, p := range []string{"/slow", "/fast1", "/fast2", "/fast3"} {
		_, sub := testSubscription(t, "https://push.example.com"+p)
		if err := svc.Subscribe(context.Background(), sub); err != nil {
			t.Fatal(err)
		}
	}

	done := make(chan error, 1)
	go func() {
		done <- svc.Notify(context.Background(), Notification{Title: "t", Body: "b", ID: "1"})
	}()

	select {
	case <-allFastDone:
		close(releaseSlow)
	case <-time.After(2 * time.Second):
		close(releaseSlow)
		t.Fatal("fast subscriptions were starved behind slow endpoint")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
