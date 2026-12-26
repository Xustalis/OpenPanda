// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
)

// newDeviceMux builds the console routes behind the device-session gate, so
// the auth table below runs the real middleware.
func newDeviceMux(t *testing.T, db *sql.DB) (http.Handler, *handler) {
	t.Helper()
	h := &handler{db: db}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/probe", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	h.registerPrivacyRoutes(mux)
	return h.deviceSessionGate(mux), h
}

func deviceReq(method, target, remote, token, body string) *http.Request {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.RemoteAddr = remote
	if token != "" {
		r.Header.Set(deviceTokenHeader, token)
	}
	return r
}

// TestDeviceSessionGate is the auth table: a non-loopback console connection
// must present a live device token, and loopback behaviour is untouched.
func TestDeviceSessionGate(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	gated, h := newDeviceMux(t, db)

	valid, validToken, err := h.issueDeviceSession(ctx, "phone", "192.168.1.50:5000", "ua", time.Hour)
	if err != nil {
		t.Fatalf("issue valid: %v", err)
	}
	_, revokedToken, err := h.issueDeviceSession(ctx, "tablet", "192.168.1.51:5000", "ua", time.Hour)
	if err != nil {
		t.Fatalf("issue revoked: %v", err)
	}
	if err := h.revokeDeviceSession(ctx, mustSessionID(t, db, revokedToken), "lost"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	_, expiredToken, err := h.issueDeviceSession(ctx, "old", "192.168.1.52:5000", "ua", time.Hour)
	if err != nil {
		t.Fatalf("issue expired: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE device_sessions SET expires_at = ? WHERE session_id = ?`,
		time.Now().Add(-time.Hour).Unix(), mustSessionID(t, db, expiredToken)); err != nil {
		t.Fatalf("expire row: %v", err)
	}

	tests := []struct {
		name   string
		remote string
		token  string
		want   int
	}{
		{"non-loopback without token", "192.168.1.50:51000", "", http.StatusUnauthorized},
		{"non-loopback with valid token", "192.168.1.50:51000", validToken, http.StatusOK},
		{"non-loopback with revoked token", "192.168.1.50:51000", revokedToken, http.StatusUnauthorized},
		{"non-loopback with expired token", "192.168.1.50:51000", expiredToken, http.StatusUnauthorized},
		{"non-loopback with unknown token", "192.168.1.50:51000", "deadbeef", http.StatusUnauthorized},
		{"loopback without token", "127.0.0.1:51000", "", http.StatusOK},
		{"loopback with revoked token", "127.0.0.1:51000", revokedToken, http.StatusOK},
		{"ipv6 loopback without token", "[::1]:51000", "", http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			gated.ServeHTTP(rr, deviceReq(http.MethodGet, "/api/probe", tc.remote, tc.token, ""))
			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %s)", rr.Code, tc.want, rr.Body.String())
			}
		})
	}

	if valid.SessionID == "" {
		t.Fatalf("issued session has no id")
	}
}

// TestDeviceTokenStoredAsHash pins the storage rule: the database never holds
// the presented token.
func TestDeviceTokenStoredAsHash(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	_, h := newDeviceMux(t, db)

	_, token, err := h.issueDeviceSession(ctx, "laptop", "192.168.1.60:5000", "ua", time.Hour)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	var stored string
	if err := db.QueryRowContext(ctx, `SELECT token_hash FROM device_sessions`).Scan(&stored); err != nil {
		t.Fatalf("read token_hash: %v", err)
	}
	sum := sha256.Sum256([]byte(token))
	if stored == token {
		t.Fatalf("device token was stored in the clear")
	}
	if stored != hex.EncodeToString(sum[:]) {
		t.Fatalf("token_hash = %q, want the sha256 hex of the token", stored)
	}
}

// TestDeviceListShowsRevocation proves a revoked terminal is visible in the
// device-list endpoint, with its reason.
func TestDeviceListShowsRevocation(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	mux, h := newDeviceMux(t, db)

	sess, token, err := h.issueDeviceSession(ctx, "phone", "192.168.1.70:5000", "ua", time.Hour)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if err := h.revokeDeviceSession(ctx, sess.SessionID, "stolen"); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, deviceReq(http.MethodGet, "/api/devices", "127.0.0.1:5000", "", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200 (body %s)", rr.Code, rr.Body.String())
	}
	var out struct {
		Devices []struct {
			SessionID     string `json:"session_id"`
			Revoked       bool   `json:"revoked"`
			RevokedReason string `json:"revoked_reason"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode list: %v (%s)", err, rr.Body.String())
	}
	if len(out.Devices) != 1 {
		t.Fatalf("devices = %d, want 1", len(out.Devices))
	}
	if !out.Devices[0].Revoked || out.Devices[0].RevokedReason != "stolen" {
		t.Fatalf("device row = %+v, want revoked with reason", out.Devices[0])
	}

	// The revoked token no longer opens a non-loopback connection.
	gated := h.deviceSessionGate(mux)
	rr = httptest.NewRecorder()
	gated.ServeHTTP(rr, deviceReq(http.MethodGet, "/api/probe", "192.168.1.70:5000", token, ""))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d, want 401", rr.Code)
	}
}

// TestDevicePairShortCodeIssuance covers the pairing ceremony: the brain mints
// a code over loopback only, a LAN device claims it once for a token.
func TestDevicePairShortCodeIssuance(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	// The raw mux is what proves the handler's own loopback rule; the gated
	// one below is what a LAN device actually talks to.
	h := &handler{db: db}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/probe", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h.registerPrivacyRoutes(mux)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, deviceReq(http.MethodPost, "/api/devices/pair", "192.168.1.80:5000", "", ""))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("non-loopback code issue status = %d, want 403", rr.Code)
	}

	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, deviceReq(http.MethodPost, "/api/devices/pair", "127.0.0.1:5000", "", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("loopback code issue status = %d, want 200 (body %s)", rr.Code, rr.Body.String())
	}
	var code struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &code); err != nil {
		t.Fatalf("decode code: %v", err)
	}
	if len(code.Code) != 6 {
		t.Fatalf("code = %q, want a 6-digit short code", code.Code)
	}

	// A device with no token claims the code from the LAN.
	gated := h.deviceSessionGate(mux)
	rr = httptest.NewRecorder()
	gated.ServeHTTP(rr, deviceReq(http.MethodPost, "/api/devices/pair/claim", "192.168.1.81:5000", "",
		`{"code":"`+code.Code+`","label":"tablet"}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("claim status = %d, want 200 (body %s)", rr.Code, rr.Body.String())
	}
	var claim struct {
		SessionID string `json:"session_id"`
		Token     string `json:"token"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &claim); err != nil {
		t.Fatalf("decode claim: %v", err)
	}
	if claim.Token == "" || claim.SessionID == "" {
		t.Fatalf("claim = %+v, want a session id and a token", claim)
	}

	rr = httptest.NewRecorder()
	gated.ServeHTTP(rr, deviceReq(http.MethodGet, "/api/probe", "192.168.1.81:5000", claim.Token, ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("claimed token status = %d, want 200", rr.Code)
	}

	// The code is one-time.
	rr = httptest.NewRecorder()
	gated.ServeHTTP(rr, deviceReq(http.MethodPost, "/api/devices/pair/claim", "192.168.1.82:5000", "",
		`{"code":"`+code.Code+`","label":"attacker"}`))
	if rr.Code == http.StatusOK {
		t.Fatalf("a consumed pairing code was accepted a second time")
	}

	if _, _, err := h.issueDeviceSession(ctx, "x", "192.168.1.83:5000", "ua", time.Hour); err != nil {
		t.Fatalf("issue after claim: %v", err)
	}
}

func TestBrainSyncMeshAuthBypassesDeviceGateOnlyOnVerifiedRoute(t *testing.T) {
	db := newTestDB(t)
	cfg := config.Default()
	cfg.Network.SharedSecret = "mesh-secret-xyz"
	srv := New(Deps{
		DB:                db,
		Cfg:               cfg,
		Token:             "panel-tok",
		RequireDeviceAuth: true,
	})

	// 1. Valid X-Panda-Mesh-Auth on /api/assistant/brain from non-loopback passes device gate.
	req := httptest.NewRequest(http.MethodGet, "/api/assistant/brain", nil)
	req.RemoteAddr = "192.168.1.99:5555"
	core.SignBrainHTTPRequest(req, nil, "mesh-secret-xyz", time.Now())
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code == http.StatusUnauthorized {
		t.Fatalf("valid brain mesh HMAC from non-loopback got 401: %s", rr.Body.String())
	}

	// 2. Bearer-only without device token from non-loopback still fails with 401 device gate.
	req2 := httptest.NewRequest(http.MethodGet, "/api/assistant/brain", nil)
	req2.RemoteAddr = "192.168.1.99:5555"
	req2.Header.Set("Authorization", "Bearer panel-tok")
	rr2 := httptest.NewRecorder()
	srv.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusUnauthorized || rr2.Header().Get("X-OpenPanda-Device-Auth") != "required" {
		t.Fatalf("bearer-only non-loopback brain request got %d header=%q, want 401 required", rr2.Code, rr2.Header().Get("X-OpenPanda-Device-Auth"))
	}

	// 3. Invalid HMAC gets 401.
	req3 := httptest.NewRequest(http.MethodGet, "/api/assistant/brain", nil)
	req3.RemoteAddr = "192.168.1.99:5555"
	req3.Header.Set(core.BrainAuthHeader, "bogus")
	rr3 := httptest.NewRecorder()
	srv.ServeHTTP(rr3, req3)
	if rr3.Code != http.StatusUnauthorized {
		t.Fatalf("invalid brain HMAC got %d, want 401", rr3.Code)
	}
}

// mustSessionID resolves the session id for a presented token.
func mustSessionID(t *testing.T, db *sql.DB, token string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(token))
	var id string
	if err := db.QueryRow(`SELECT session_id FROM device_sessions WHERE token_hash = ?`, hex.EncodeToString(sum[:])).Scan(&id); err != nil {
		t.Fatalf("resolve session for token: %v", err)
	}
	return id
}

func TestPanelNewWiresPrivacyRoutesAndDeviceGate(t *testing.T) {
	db := newTestDB(t)
	h := New(Deps{Store: newTestStore(t), DB: db, Token: "panel-token", RequireDeviceAuth: true})

	// A non-loopback request with only the Bearer token is refused: the panel is
	// LAN-exposed, so a live device token is required.
	r1 := httptest.NewRequest(http.MethodGet, "/api/privacy/egress", nil)
	r1.RemoteAddr = "192.168.1.90:5000"
	r1.Header.Set("Authorization", "Bearer panel-token")
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, r1)
	if rr1.Code != http.StatusUnauthorized {
		t.Fatalf("non-loopback without device token: status=%d body=%s", rr1.Code, rr1.Body.String())
	}

	// Loopback still works with just the panel token.
	r2 := httptest.NewRequest(http.MethodGet, "/api/privacy/egress", nil)
	r2.RemoteAddr = "127.0.0.1:5000"
	r2.Header.Set("Authorization", "Bearer panel-token")
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, r2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("loopback privacy summary: status=%d body=%s", rr2.Code, rr2.Body.String())
	}
}
