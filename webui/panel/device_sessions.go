// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

// Per-device console sessions. A connection that did not come from loopback
// must present a device session token minted by short-code pairing, so the
// brain can revoke one terminal without rotating the shared panel token.
//
// Only the token's SHA-256 hash is stored: a database copy cannot be replayed
// against the console. Pairing reuses the existing short-code channel
// (channel_pairing_codes, internal/channel) rather than inventing a second
// code table; claiming a code here consumes it without creating an IM binding.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/channel"
)

const (
	// deviceTokenHeader carries the device session token. It is deliberately
	// not the Authorization header: that one belongs to the shared panel
	// token, and a LAN client needs both.
	deviceTokenHeader   = "X-Device-Token"
	devicePairClaimPath = "/api/devices/pair/claim"
	// devicePairPlatform scopes a pairing code to console devices so an IM
	// pairing code can never be redeemed for a console session.
	devicePairPlatform = "console-device"
)

var (
	errDeviceTokenMissing     = errors.New("device session token required")
	errDeviceTokenUnknown     = errors.New("unknown device session token")
	errDeviceTokenRevoked     = errors.New("device session revoked")
	errDeviceTokenExpired     = errors.New("device session expired")
	errDeviceSessionNotFound  = errors.New("no such device session")
	errDevicePairCodeInvalid  = errors.New("invalid or expired pairing code")
	errDevicePairCodeRequired = errors.New("a 6-digit pairing code is required")
)

// deviceSession is one paired terminal. The token itself is never part of it.
type deviceSession struct {
	SessionID     string `json:"session_id"`
	Label         string `json:"label"`
	PeerAddr      string `json:"peer_addr"`
	UserAgent     string `json:"user_agent"`
	CreatedAt     int64  `json:"created_at"`
	LastSeenAt    int64  `json:"last_seen_at"`
	ExpiresAt     int64  `json:"expires_at"`
	RevokedAt     int64  `json:"revoked_at"`
	RevokedReason string `json:"revoked_reason"`
	Revoked       bool   `json:"revoked"`
}

func hashDeviceToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newDeviceSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// issueDeviceSession mints one token and stores only its hash. A ttl of zero
// means "no expiry": a paired device lives until the user revokes it.
func (h *handler) issueDeviceSession(ctx context.Context, label, peerAddr, userAgent string, ttl time.Duration) (deviceSession, string, error) {
	if h.db == nil {
		return deviceSession{}, "", errors.New("database not attached")
	}
	token := NewToken()
	id, err := newDeviceSessionID()
	if err != nil {
		return deviceSession{}, "", err
	}
	now := time.Now().Unix()
	var expires int64
	if ttl > 0 {
		expires = now + int64(ttl.Seconds())
	}
	if _, err := h.db.ExecContext(ctx,
		`INSERT INTO device_sessions(session_id, token_hash, label, peer_addr, user_agent, created_at, last_seen_at, expires_at, revoked_at, revoked_reason)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, 0, '')`,
		id, hashDeviceToken(token), strings.TrimSpace(label), peerAddr, userAgent, now, now, expires,
	); err != nil {
		return deviceSession{}, "", err
	}
	return deviceSession{
		SessionID:  id,
		Label:      strings.TrimSpace(label),
		PeerAddr:   peerAddr,
		UserAgent:  userAgent,
		CreatedAt:  now,
		LastSeenAt: now,
		ExpiresAt:  expires,
	}, token, nil
}

const deviceSessionColumns = `session_id, label, peer_addr, user_agent, created_at, last_seen_at, expires_at, revoked_at, revoked_reason`

func scanDeviceSession(scan func(dest ...any) error) (deviceSession, error) {
	var s deviceSession
	if err := scan(&s.SessionID, &s.Label, &s.PeerAddr, &s.UserAgent, &s.CreatedAt, &s.LastSeenAt, &s.ExpiresAt, &s.RevokedAt, &s.RevokedReason); err != nil {
		return deviceSession{}, err
	}
	s.Revoked = s.RevokedAt != 0
	return s, nil
}

// verifyDeviceToken resolves a presented token. A revoked or expired session
// fails immediately — the next request after a revocation is already refused.
func (h *handler) verifyDeviceToken(ctx context.Context, token string) (deviceSession, error) {
	token = strings.TrimSpace(token)
	if token == "" || h.db == nil {
		return deviceSession{}, errDeviceTokenMissing
	}
	row := h.db.QueryRowContext(ctx,
		`SELECT `+deviceSessionColumns+` FROM device_sessions WHERE token_hash = ?`, hashDeviceToken(token))
	s, err := scanDeviceSession(row.Scan)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return deviceSession{}, errDeviceTokenUnknown
		}
		return deviceSession{}, err
	}
	if s.RevokedAt != 0 {
		return s, errDeviceTokenRevoked
	}
	now := time.Now().Unix()
	if s.ExpiresAt != 0 && now >= s.ExpiresAt {
		return s, errDeviceTokenExpired
	}
	if _, err := h.db.ExecContext(ctx, `UPDATE device_sessions SET last_seen_at = ? WHERE session_id = ?`, now, s.SessionID); err != nil {
		return s, err
	}
	s.LastSeenAt = now
	return s, nil
}

// revokeDeviceSession retires one terminal. Revoking an already-revoked
// session is a no-op, not an error.
func (h *handler) revokeDeviceSession(ctx context.Context, sessionID, reason string) error {
	if h.db == nil {
		return errors.New("database not attached")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return errDeviceSessionNotFound
	}
	res, err := h.db.ExecContext(ctx,
		`UPDATE device_sessions SET revoked_at = ?, revoked_reason = ? WHERE session_id = ? AND revoked_at = 0`,
		time.Now().Unix(), strings.TrimSpace(reason), sessionID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		var exists int
		if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM device_sessions WHERE session_id = ?`, sessionID).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return errDeviceSessionNotFound
		}
	}
	return nil
}

func (h *handler) listDeviceSessions(ctx context.Context) ([]deviceSession, error) {
	if h.db == nil {
		return nil, errors.New("database not attached")
	}
	rows, err := h.db.QueryContext(ctx,
		`SELECT `+deviceSessionColumns+` FROM device_sessions ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []deviceSession{}
	for rows.Next() {
		s, err := scanDeviceSession(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// deviceRequestIsLoopback reports whether the peer address is loopback. An
// address that cannot be parsed is NOT loopback: the gate fails closed.
func deviceRequestIsLoopback(remote string) bool {
	host := remote
	if h, _, err := net.SplitHostPort(remote); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type brainMeshAuthCtxKey struct{}

func isBrainMeshAuthed(ctx context.Context) bool {
	v, _ := ctx.Value(brainMeshAuthCtxKey{}).(bool)
	return v
}

// deviceSessionGate refuses a non-loopback API request that carries no live
// device session token. Loopback behaviour is untouched, the pairing claim
// endpoint stays open so a device can obtain its first token, and verified
// cross-subnet brain sync HMAC requests are allowed on /api/assistant/brain*.
func (h *handler) deviceSessionGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if !strings.HasPrefix(path, "/api/") || path == "/api/healthz" || path == devicePairClaimPath {
			next.ServeHTTP(w, r)
			return
		}
		if isBrainMeshAuthed(r.Context()) && isBrainSyncRoute(path) {
			next.ServeHTTP(w, r)
			return
		}
		if deviceRequestIsLoopback(r.RemoteAddr) {
			next.ServeHTTP(w, r)
			return
		}
		// Mark device-gate refusals so the console can tell "pair this device"
		// apart from "the panel Bearer token was rejected", which logs out.
		w.Header().Set("X-OpenPanda-Device-Auth", "required")
		token := strings.TrimSpace(r.Header.Get(deviceTokenHeader))
		if token == "" {
			writeErr(w, http.StatusUnauthorized, errDeviceTokenMissing)
			return
		}
		if _, err := h.verifyDeviceToken(r.Context(), token); err != nil {
			writeErr(w, http.StatusUnauthorized, err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// listDevices serves GET /api/devices — every paired terminal, including the
// revoked ones, so a revocation is visible rather than inferred.
func (h *handler) listDevices(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	devices, err := h.listDeviceSessions(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("list device sessions failed"))
		return
	}
	writeJSON(w, map[string]any{"devices": devices})
}

// createDevicePair serves POST /api/devices/pair — mints a short code the
// brain reads off its own screen. Only a loopback caller may mint one.
func (h *handler) createDevicePair(w http.ResponseWriter, r *http.Request) {
	if !deviceRequestIsLoopback(r.RemoteAddr) {
		writeErr(w, http.StatusForbidden, errors.New("a pairing code can only be minted from this machine"))
		return
	}
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	code, err := channel.NewStore(h.db).CreatePairingCode(r.Context(), devicePairPlatform, channel.DefaultPairingTTL)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("create pairing code failed"))
		return
	}
	writeJSON(w, code)
}

type devicePairClaimRequest struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

// claimDevicePair serves POST /api/devices/pair/claim — exchanges a one-time
// short code for a device session token.
func (h *handler) claimDevicePair(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var req devicePairClaimRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	code := strings.TrimSpace(req.Code)
	if len(code) != 6 {
		writeErr(w, http.StatusBadRequest, errDevicePairCodeRequired)
		return
	}
	ip := clientIP(r)
	if !devicePairLimiter.allowed(ip) {
		writeErr(w, http.StatusTooManyRequests, errors.New("too many pairing attempts"))
		return
	}
	now := time.Now().Unix()
	res, err := h.db.ExecContext(r.Context(),
		`UPDATE channel_pairing_codes SET consumed_at = ?, consumed_by = ?
		 WHERE code = ? AND consumed_at = 0 AND expires_at >= ? AND platform_hint = ?`,
		now, "device:"+ip, code, now, devicePairPlatform)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("claim pairing code failed"))
		return
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		devicePairLimiter.fail(ip)
		writeErr(w, http.StatusUnauthorized, errDevicePairCodeInvalid)
		return
	}
	label := strings.TrimSpace(req.Label)
	if label == "" {
		label = "paired device"
	}
	sess, token, err := h.issueDeviceSession(r.Context(), label, r.RemoteAddr, r.UserAgent(), 0)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("issue device session failed"))
		return
	}
	devicePairLimiter.success(ip)
	writeJSON(w, map[string]any{
		"session_id": sess.SessionID,
		"token":      token,
		"label":      sess.Label,
		"expires_at": sess.ExpiresAt,
	})
}

type deviceRevokeRequest struct {
	Reason string `json:"reason"`
}

// revokeDevice serves POST /api/devices/{id}/revoke — retires one terminal.
func (h *handler) revokeDevice(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeErr(w, http.StatusBadRequest, errors.New("session id is required"))
		return
	}
	var req deviceRevokeRequest
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	}
	if err := h.revokeDeviceSession(r.Context(), id, req.Reason); err != nil {
		if errors.Is(err, errDeviceSessionNotFound) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, errors.New("revoke device session failed"))
		return
	}
	writeJSON(w, map[string]any{"session_id": id, "revoked": true})
}

// A 6-digit code is small enough to guess, so claim attempts are throttled per
// peer IP. The state is process-local and deliberately tiny.
const (
	maxDevicePairFails   = 5
	devicePairFailWindow = 10 * time.Minute
	devicePairFailCap    = 4096
)

var devicePairLimiter = &pairAttemptLimiter{fails: map[string]*pairAttempt{}}

type pairAttempt struct {
	count   int
	resetAt time.Time
}

type pairAttemptLimiter struct {
	mu    sync.Mutex
	fails map[string]*pairAttempt
}

func (l *pairAttemptLimiter) allowed(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.fails[key]
	if f == nil {
		return true
	}
	if !time.Now().Before(f.resetAt) {
		delete(l.fails, key)
		return true
	}
	return f.count < maxDevicePairFails
}

func (l *pairAttemptLimiter) fail(key string) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.fails[key]
	if f == nil || !now.Before(f.resetAt) {
		if f == nil && len(l.fails) >= devicePairFailCap {
			for k, v := range l.fails {
				if !now.Before(v.resetAt) {
					delete(l.fails, k)
				}
			}
			if len(l.fails) >= devicePairFailCap {
				clear(l.fails)
			}
		}
		f = &pairAttempt{resetAt: now.Add(devicePairFailWindow)}
		l.fails[key] = f
	}
	f.count++
}

func (l *pairAttemptLimiter) success(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.fails, key)
}
