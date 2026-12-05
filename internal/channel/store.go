// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/google/uuid"
)

// DefaultPairingTTL is how long a generated 6-digit pairing code remains valid.
const DefaultPairingTTL = 5 * time.Minute

var (
	ErrInvalidPairingCode = errors.New("channel: invalid or expired pairing code")
	ErrBindingNotFound    = errors.New("channel: binding not found")
)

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
}

// NewStore wraps an already-migrated OpenPanda SQLite handle.
func NewStore(db *sql.DB) *Store {
	return &Store{db: db, now: time.Now}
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

// ConsumePairingCode atomically consumes a valid unexpired pairing code and
// upserts the owner's binding in the allowlist.
func (s *Store) ConsumePairingCode(ctx context.Context, code, platform, userID, chatID, displayName string) (Binding, error) {
	now := s.now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Binding{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE channel_pairing_codes
		 SET consumed_at = ?, consumed_by = ?
		 WHERE code = ? AND consumed_at = 0 AND expires_at >= ?
		   AND (platform_hint = '' OR platform_hint = ?)`,
		now, platform+":"+userID, code, now, platform,
	)
	if err != nil {
		return Binding{}, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return Binding{}, err
	}
	if affected == 0 {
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
		return Binding{}, err
	}

	var b Binding
	err = tx.QueryRowContext(ctx,
		`SELECT binding_id, platform, external_user_id, external_chat_id, display_name, paired_at, revoked_at
		 FROM channel_bindings WHERE platform = ? AND external_user_id = ?`,
		platform, userID,
	).Scan(&b.BindingID, &b.Platform, &b.ExternalUserID, &b.ExternalChatID, &b.DisplayName, &b.PairedAt, &b.RevokedAt)
	if err != nil {
		return Binding{}, err
	}
	if err := tx.Commit(); err != nil {
		return Binding{}, err
	}
	return b, nil
}

// IsPaired reports whether (platform, userID) holds an active, unrevoked
// binding. If chatID is non-empty and differs from the stored chat ID, it
// refreshes external_chat_id so proactive pushes reach the latest DM thread.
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
	if chatID != "" && chatID != existingChat {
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
