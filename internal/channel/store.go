// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/google/uuid"
)

// DefaultPairingTTL is how long a generated 6-digit pairing code remains valid.
const DefaultPairingTTL = 5 * time.Minute

var (
	ErrInvalidPairingCode = errors.New("channel: invalid or expired pairing code")
	ErrPairingRateLimited = errors.New("channel: too many pairing attempts; generate a new code or retry later")
	ErrBindingNotFound    = errors.New("channel: binding not found")
)

const (
	pairingUserMaxFails   = 5
	pairingGlobalMaxFails = 10
	pairingFailWindow     = 10 * time.Minute
	pairingFailMapCap     = 4096
)

type pairingFailBucket struct {
	fails   int
	resetAt time.Time
}

// Binding represents one paired owner account on an external IM platform.
type Binding struct {
	BindingID      string `json:"binding_id"`
	Platform       string `json:"platform"`
	ExternalUserID string `json:"external_user_id"`
	ExternalChatID string `json:"external_chat_id"`
	DisplayName    string `json:"display_name"`
	PairedAt       int64  `json:"paired_at"`
	RevokedAt      int64  `json:"revoked_at,omitempty"`
}

// PairingCode is a one-time 6-digit code shown locally on the host machine.
type PairingCode struct {
	Code         string `json:"code"`
	PlatformHint string `json:"platform_hint,omitempty"`
	CreatedAt    int64  `json:"created_at"`
	ExpiresAt    int64  `json:"expires_at"`
}

// Store persists channel bindings, pairing codes, chat->session mapping, and
// inbound delivery deduplication in OpenPanda's SQLite database (Schema V85).
type Store struct {
	db  *sql.DB
	now func() time.Time

	pairMu            sync.Mutex
	pairFails         map[string]*pairingFailBucket
	pairGlobalFails   int
	pairGlobalResetAt time.Time
}

// NewStore wraps an already-migrated OpenPanda SQLite handle.
func NewStore(db *sql.DB) *Store {
	return &Store{
		db:        db,
		now:       time.Now,
		pairFails: make(map[string]*pairingFailBucket),
	}
}

// CreatePairingCode generates a cryptographically random 6-digit pairing code
// valid for ttl (defaults to DefaultPairingTTL when <= 0).
func (s *Store) CreatePairingCode(ctx context.Context, platformHint string, ttl time.Duration) (PairingCode, error) {
	if ttl <= 0 {
		ttl = DefaultPairingTTL
	}
	now := s.now().Unix()
	exp := s.now().Add(ttl).Unix()
	for range 8 {
		n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
		if err != nil {
			return PairingCode{}, fmt.Errorf("channel: random pairing code: %w", err)
		}
		code := fmt.Sprintf("%06d", n.Int64())
		_, err = s.db.ExecContext(ctx,
			`INSERT INTO channel_pairing_codes (code, platform_hint, created_at, expires_at, consumed_at, consumed_by)
			 VALUES (?, ?, ?, ?, 0, '')`,
			code, platformHint, now, exp,
		)
		if err == nil {
			s.pairMu.Lock()
			s.pairGlobalFails = 0
			s.pairGlobalResetAt = time.Time{}
			s.pairMu.Unlock()
			return PairingCode{
				Code:         code,
				PlatformHint: platformHint,
				CreatedAt:    now,
				ExpiresAt:    exp,
			}, nil
		}
	}
	return PairingCode{}, fmt.Errorf("channel: failed to allocate unique pairing code")
}

func (s *Store) reservePairingAttempt(userKey string) (bool, bool) {
	now := s.now()
	s.pairMu.Lock()
	defer s.pairMu.Unlock()
	if s.pairFails == nil {
		s.pairFails = make(map[string]*pairingFailBucket)
	}
	if s.pairGlobalFails > 0 && !now.Before(s.pairGlobalResetAt) {
		s.pairGlobalFails = 0
		s.pairGlobalResetAt = time.Time{}
	}
	b := s.pairFails[userKey]
	if b == nil {
		if len(s.pairFails) >= pairingFailMapCap {
			for k, bucket := range s.pairFails {
				if !now.Before(bucket.resetAt) {
					delete(s.pairFails, k)
				}
			}
			if len(s.pairFails) >= pairingFailMapCap {
				return false, false
			}
		}
		b = &pairingFailBucket{resetAt: now.Add(pairingFailWindow)}
		s.pairFails[userKey] = b
	} else if !now.Before(b.resetAt) {
		b = &pairingFailBucket{resetAt: now.Add(pairingFailWindow)}
		s.pairFails[userKey] = b
	}
	if b.fails >= pairingUserMaxFails {
		return false, false
	}
	if s.pairGlobalFails >= pairingGlobalMaxFails {
		return false, true
	}
	if s.pairGlobalFails == 0 {
		s.pairGlobalResetAt = now.Add(pairingFailWindow)
	}
	b.fails++
	s.pairGlobalFails++
	return true, s.pairGlobalFails >= pairingGlobalMaxFails
}

func (s *Store) refundPairingAttempt(userKey string) {
	s.pairMu.Lock()
	defer s.pairMu.Unlock()
	if b := s.pairFails[userKey]; b != nil && b.fails > 0 {
		b.fails--
	}
	if s.pairGlobalFails > 0 {
		s.pairGlobalFails--
		if s.pairGlobalFails == 0 {
			s.pairGlobalResetAt = time.Time{}
		}
	}
}

func (s *Store) clearPairingFailures(userKey string) {
	s.pairMu.Lock()
	defer s.pairMu.Unlock()
	delete(s.pairFails, userKey)
	s.pairGlobalFails = 0
	s.pairGlobalResetAt = time.Time{}
}

// ConsumePairingCode atomically consumes a valid unexpired pairing code and
// upserts the owner's binding in the allowlist.
func (s *Store) ConsumePairingCode(ctx context.Context, code, platform, userID, chatID, displayName string) (Binding, error) {
	userKey := platform + ":" + userID
	allowed, hitGlobal := s.reservePairingAttempt(userKey)
	if !allowed {
		if hitGlobal {
			_, _ = s.db.ExecContext(ctx,
				`UPDATE channel_pairing_codes SET consumed_at = ?, consumed_by = 'lockout' WHERE consumed_at = 0 AND expires_at >= ?`,
				s.now().Unix(), s.now().Unix(),
			)
		}
		return Binding{}, ErrPairingRateLimited
	}
	now := s.now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.refundPairingAttempt(userKey)
		return Binding{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE channel_pairing_codes
		 SET consumed_at = ?, consumed_by = ?
		 WHERE code = ? AND consumed_at = 0 AND expires_at >= ?
		   AND (platform_hint = '' OR platform_hint = ?)`,
		now, userKey, code, now, platform,
	)
	if err != nil {
		s.refundPairingAttempt(userKey)
		return Binding{}, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		s.refundPairingAttempt(userKey)
		return Binding{}, err
	}
	if affected == 0 {
		if hitGlobal {
			_, _ = tx.ExecContext(ctx,
				`UPDATE channel_pairing_codes SET consumed_at = ?, consumed_by = 'lockout' WHERE consumed_at = 0 AND expires_at >= ?`,
				now, now,
			)
			_ = tx.Commit()
			return Binding{}, ErrPairingRateLimited
		}
		return Binding{}, ErrInvalidPairingCode
	}

	bindingID := "chb_" + uuid.NewString()[:8]
	_, err = tx.ExecContext(ctx,
		`INSERT INTO channel_bindings (binding_id, platform, external_user_id, external_chat_id, display_name, paired_at, revoked_at)
		 VALUES (?, ?, ?, ?, ?, ?, 0)
		 ON CONFLICT(platform, external_user_id) DO UPDATE SET
		   external_chat_id = excluded.external_chat_id,
		   display_name = CASE WHEN excluded.display_name != '' THEN excluded.display_name ELSE channel_bindings.display_name END,
		   paired_at = excluded.paired_at,
		   revoked_at = 0`,
		bindingID, platform, userID, chatID, displayName, now,
	)
	if err != nil {
		s.refundPairingAttempt(userKey)
		return Binding{}, err
	}

	var b Binding
	err = tx.QueryRowContext(ctx,
		`SELECT binding_id, platform, external_user_id, external_chat_id, display_name, paired_at, revoked_at
		 FROM channel_bindings WHERE platform = ? AND external_user_id = ?`,
		platform, userID,
	).Scan(&b.BindingID, &b.Platform, &b.ExternalUserID, &b.ExternalChatID, &b.DisplayName, &b.PairedAt, &b.RevokedAt)
	if err != nil {
		s.refundPairingAttempt(userKey)
		return Binding{}, err
	}
	if err := tx.Commit(); err != nil {
		s.refundPairingAttempt(userKey)
		return Binding{}, err
	}
	s.clearPairingFailures(userKey)
	return b, nil
}

// IsPaired reports whether (platform, userID) holds an active, unrevoked
// binding. If the binding has no stored external_chat_id yet and chatID is
// non-empty, it populates external_chat_id. An existing chat ID is preserved
// so a paired owner messaging from a group chat never redirects proactive
// approvals or pushes out of their paired DM thread.
func (s *Store) IsPaired(ctx context.Context, platform, userID, chatID string) (bool, error) {
	var existingChat string
	err := s.db.QueryRowContext(ctx,
		`SELECT external_chat_id FROM channel_bindings
		 WHERE platform = ? AND external_user_id = ? AND revoked_at = 0`,
		platform, userID,
	).Scan(&existingChat)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if existingChat == "" && chatID != "" {
		_, _ = s.db.ExecContext(ctx,
			`UPDATE channel_bindings SET external_chat_id = ?
			 WHERE platform = ? AND external_user_id = ? AND revoked_at = 0`,
			chatID, platform, userID,
		)
	}
	return true, nil
}

// ListBindings returns all active (unrevoked) bindings ordered by paired_at.
func (s *Store) ListBindings(ctx context.Context) ([]Binding, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT binding_id, platform, external_user_id, external_chat_id, display_name, paired_at, revoked_at
		 FROM channel_bindings WHERE revoked_at = 0 ORDER BY paired_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Binding
	for rows.Next() {
		var b Binding
		if err := rows.Scan(&b.BindingID, &b.Platform, &b.ExternalUserID, &b.ExternalChatID, &b.DisplayName, &b.PairedAt, &b.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// UpsertBinding directly binds an owner account authenticated via an official
// QR login flow (e.g. WeChat iLink or Feishu QR registration), skipping manual
// 6-digit pairing codes.
func (s *Store) UpsertBinding(ctx context.Context, platform, userID, chatID, displayName string) (Binding, error) {
	if platform == "" || userID == "" {
		return Binding{}, fmt.Errorf("channel: platform and user_id are required")
	}
	if chatID == "" {
		chatID = userID
	}
	now := s.now().Unix()
	bindingID := "chb_" + uuid.NewString()[:8]
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO channel_bindings (binding_id, platform, external_user_id, external_chat_id, display_name, paired_at, revoked_at)
		 VALUES (?, ?, ?, ?, ?, ?, 0)
		 ON CONFLICT(platform, external_user_id) DO UPDATE SET
		   external_chat_id = excluded.external_chat_id,
		   display_name = CASE WHEN excluded.display_name != '' THEN excluded.display_name ELSE channel_bindings.display_name END,
		   paired_at = excluded.paired_at,
		   revoked_at = 0`,
		bindingID, platform, userID, chatID, displayName, now,
	)
	if err != nil {
		return Binding{}, err
	}
	var b Binding
	err = s.db.QueryRowContext(ctx,
		`SELECT binding_id, platform, external_user_id, external_chat_id, display_name, paired_at, revoked_at
		 FROM channel_bindings WHERE platform = ? AND external_user_id = ?`,
		platform, userID,
	).Scan(&b.BindingID, &b.Platform, &b.ExternalUserID, &b.ExternalChatID, &b.DisplayName, &b.PairedAt, &b.RevokedAt)
	return b, err
}

// RevokeBinding immediately revokes a paired external account.
func (s *Store) RevokeBinding(ctx context.Context, bindingID string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE channel_bindings SET revoked_at = ? WHERE binding_id = ? AND revoked_at = 0`,
		s.now().Unix(), bindingID,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrBindingNotFound
	}
	return nil
}

// SessionForChat returns the OpenPanda session_id mapped to (platform, chatID),
// creating a deterministic new session ID if none exists yet.
func (s *Store) SessionForChat(ctx context.Context, platform, chatID string) (string, error) {
	var sid string
	err := s.db.QueryRowContext(ctx,
		`SELECT session_id FROM channel_sessions WHERE platform = ? AND external_chat_id = ?`,
		platform, chatID,
	).Scan(&sid)
	if err == nil && sid != "" {
		return sid, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	sid = fmt.Sprintf("im-%s-%s", platform, uuid.NewString()[:8])
	if err := s.SetChatSession(ctx, platform, chatID, sid); err != nil {
		return "", err
	}
	return sid, nil
}

// SetChatSession points (platform, chatID) at a specific OpenPanda session_id.
func (s *Store) SetChatSession(ctx context.Context, platform, chatID, sessionID string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO channel_sessions (platform, external_chat_id, session_id, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(platform, external_chat_id) DO UPDATE SET
		   session_id = excluded.session_id,
		   updated_at = excluded.updated_at`,
		platform, chatID, sessionID, s.now().Unix(),
	)
	return err
}

// ClaimDelivery records (platform, msgID) and reports whether this is the first
// time the message was seen. Empty msgID always returns true.
func (s *Store) ClaimDelivery(ctx context.Context, platform, msgID string) (bool, error) {
	if msgID == "" {
		return true, nil
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO channel_delivery_dedup (platform, external_msg_id, received_at)
		 VALUES (?, ?, ?)`,
		platform, msgID, s.now().Unix(),
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// PruneDeliveryDedup removes delivery deduplication entries older than
// olderThan so channel_delivery_dedup stays bounded over long daemon lifetimes.
func (s *Store) PruneDeliveryDedup(ctx context.Context, olderThan time.Duration) error {
	if olderThan <= 0 {
		return nil
	}
	cutoff := s.now().Add(-olderThan).Unix()
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM channel_delivery_dedup WHERE received_at < ?`,
		cutoff,
	)
	return err
}
