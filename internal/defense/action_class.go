// SPDX-License-Identifier: AGPL-3.0-or-later

package defense

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ActionClass describes one business-level capability beyond raw shell tiers.
type ActionClass struct {
	Name               string `json:"name"`
	Reversible         bool   `json:"reversible"`
	ExternalCommitment bool   `json:"external_commitment"`
	MovesMoney         bool   `json:"moves_money"`
	IdentityBound      bool   `json:"identity_bound"`
	DefaultMode        string `json:"default_mode"` // "deny" | "draft_only" | "ask" | "standing_rule" | "auto"
}

// BuiltinActionClasses is the authoritative v0.2.0 business action registry.
var BuiltinActionClasses = map[string]ActionClass{
	"mail.send":         {Name: "mail.send", Reversible: false, ExternalCommitment: true, IdentityBound: true, DefaultMode: "draft_only"},
	"calendar.write":    {Name: "calendar.write", Reversible: true, ExternalCommitment: false, IdentityBound: true, DefaultMode: "ask"},
	"browser.submit":    {Name: "browser.submit", Reversible: false, ExternalCommitment: true, IdentityBound: true, DefaultMode: "ask"},
	"fs.delete":         {Name: "fs.delete", Reversible: false, ExternalCommitment: false, IdentityBound: false, DefaultMode: "ask"},
	"money.pay":         {Name: "money.pay", Reversible: false, ExternalCommitment: true, MovesMoney: true, IdentityBound: true, DefaultMode: "deny"},
	"social.post":       {Name: "social.post", Reversible: false, ExternalCommitment: true, IdentityBound: true, DefaultMode: "draft_only"},
	"commitment.accept": {Name: "commitment.accept", Reversible: false, ExternalCommitment: true, IdentityBound: true, DefaultMode: "draft_only"},
	"desktop.control":   {Name: "desktop.control", Reversible: false, ExternalCommitment: false, IdentityBound: true, DefaultMode: "ask"},
}

// ErrGrantSourceRejected is returned if a non-user-confirmed caller tries to mint a Grant.
var ErrGrantSourceRejected = errors.New("defense: grants may only be created via user_confirmed source")

// Grant is an auditable, time-bounded, revocable permission record.
type Grant struct {
	GrantID     string `json:"grant_id"`
	ActionClass string `json:"action_class"`
	ScopeJSON   string `json:"scope_json"`
	ExpiresAt   int64  `json:"expires_at"`
	RevokedAt   int64  `json:"revoked_at"`
	Source      string `json:"source"`
	CreatedAt   int64  `json:"created_at"`
}

// GrantStore manages user-confirmed action_grants rows in SQLite.
type GrantStore struct {
	db  *sql.DB
	now func() time.Time
}

func NewGrantStore(db *sql.DB) *GrantStore {
	return &GrantStore{db: db, now: time.Now}
}

func (s *GrantStore) CreateUserGrant(ctx context.Context, actionClass, scopeJSON string, ttl time.Duration, source string) (Grant, error) {
	if source != "user_confirmed" {
		return Grant{}, ErrGrantSourceRejected
	}
	if strings.TrimSpace(scopeJSON) == "" {
		scopeJSON = "{}"
	}
	now := s.now().Unix()
	var exp int64
	if ttl > 0 {
		exp = now + int64(ttl.Seconds())
	}
	g := Grant{
		GrantID:     uuid.NewString(),
		ActionClass: strings.TrimSpace(actionClass),
		ScopeJSON:   scopeJSON,
		ExpiresAt:   exp,
		Source:      source,
		CreatedAt:   now,
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO action_grants(grant_id, action_class, scope_json, expires_at, revoked_at, source, created_at)
		 VALUES(?, ?, ?, ?, 0, ?, ?)`,
		g.GrantID, g.ActionClass, g.ScopeJSON, g.ExpiresAt, g.Source, g.CreatedAt,
	)
	return g, err
}

func (s *GrantStore) Revoke(ctx context.Context, grantID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE action_grants SET revoked_at = ? WHERE grant_id = ?`, s.now().Unix(), grantID)
	return err
}

func (s *GrantStore) HasActiveGrant(ctx context.Context, actionClass string) (bool, error) {
	now := s.now().Unix()
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM action_grants
		 WHERE action_class = ? AND revoked_at = 0 AND (expires_at = 0 OR expires_at > ?)`,
		actionClass, now,
	).Scan(&count)
	return count > 0, err
}

func (s *GrantStore) ListActive(ctx context.Context) ([]Grant, error) {
	now := s.now().Unix()
	rows, err := s.db.QueryContext(ctx,
		`SELECT grant_id, action_class, scope_json, expires_at, revoked_at, source, created_at
		 FROM action_grants
		 WHERE revoked_at = 0 AND (expires_at = 0 OR expires_at > ?)
		 ORDER BY created_at DESC`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		if err := rows.Scan(&g.GrantID, &g.ActionClass, &g.ScopeJSON, &g.ExpiresAt, &g.RevokedAt, &g.Source, &g.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// Commitment represents one third-party obligation tracked in commitment_ledger.
type Commitment struct {
	CommitmentID string `json:"commitment_id"`
	Counterparty string `json:"counterparty"`
	Summary      string `json:"summary"`
	ActionClass  string `json:"action_class"`
	GrantID      string `json:"grant_id,omitempty"`
	Status       string `json:"status"` // "draft" | "confirmed" | "cancelled" | "fulfilled"
	DueAt        int64  `json:"due_at,omitempty"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
}

// CommitmentLedger tracks external commitments so nothing binds the user silently.
type CommitmentLedger struct {
	db  *sql.DB
	now func() time.Time
}

func NewCommitmentLedger(db *sql.DB) *CommitmentLedger {
	return &CommitmentLedger{db: db, now: time.Now}
}

func (l *CommitmentLedger) RecordDraft(ctx context.Context, counterparty, summary, actionClass string, dueAt int64) (Commitment, error) {
	now := l.now().Unix()
	c := Commitment{
		CommitmentID: uuid.NewString(),
		Counterparty: strings.TrimSpace(counterparty),
		Summary:      strings.TrimSpace(summary),
		ActionClass:  strings.TrimSpace(actionClass),
		Status:       "draft",
		DueAt:        dueAt,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	_, err := l.db.ExecContext(ctx,
		`INSERT INTO commitment_ledger(commitment_id, counterparty, summary, action_class, grant_id, status, due_at, created_at, updated_at)
		 VALUES(?, ?, ?, ?, '', ?, ?, ?, ?)`,
		c.CommitmentID, c.Counterparty, c.Summary, c.ActionClass, c.Status, c.DueAt, c.CreatedAt, c.UpdatedAt,
	)
	return c, err
}

func (l *CommitmentLedger) Confirm(ctx context.Context, commitmentID, grantID string) error {
	_, err := l.db.ExecContext(ctx,
		`UPDATE commitment_ledger SET status = 'confirmed', grant_id = ?, updated_at = ? WHERE commitment_id = ?`,
		grantID, l.now().Unix(), commitmentID,
	)
	return err
}

func (l *CommitmentLedger) UpdateStatus(ctx context.Context, commitmentID, status string) error {
	status = strings.ToLower(strings.TrimSpace(status))
	switch status {
	case "draft", "confirmed", "cancelled", "fulfilled":
	default:
		return errors.New("defense: invalid commitment status")
	}
	_, err := l.db.ExecContext(ctx,
		`UPDATE commitment_ledger SET status = ?, updated_at = ? WHERE commitment_id = ?`,
		status, l.now().Unix(), strings.TrimSpace(commitmentID),
	)
	return err
}

func (l *CommitmentLedger) ListOpen(ctx context.Context, limit int) ([]Commitment, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := l.db.QueryContext(ctx,
		`SELECT commitment_id, counterparty, summary, action_class, grant_id, status, due_at, created_at, updated_at
		 FROM commitment_ledger
		 WHERE status IN ('draft', 'confirmed')
		 ORDER BY CASE WHEN due_at > 0 THEN due_at ELSE 9999999999 END ASC, created_at DESC
		 LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Commitment
	for rows.Next() {
		var c Commitment
		if err := rows.Scan(&c.CommitmentID, &c.Counterparty, &c.Summary, &c.ActionClass, &c.GrantID, &c.Status, &c.DueAt, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (l *CommitmentLedger) List(ctx context.Context, limit int) ([]Commitment, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := l.db.QueryContext(ctx,
		`SELECT commitment_id, counterparty, summary, action_class, grant_id, status, due_at, created_at, updated_at
		 FROM commitment_ledger ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Commitment
	for rows.Next() {
		var c Commitment
		if err := rows.Scan(&c.CommitmentID, &c.Counterparty, &c.Summary, &c.ActionClass, &c.GrantID, &c.Status, &c.DueAt, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
