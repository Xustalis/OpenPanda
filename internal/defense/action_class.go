// SPDX-License-Identifier: AGPL-3.0-or-later

package defense

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path"
	"strconv"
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
	// The sandboxed classes autonomous work runs in (memory-and-autonomy-redesign.md, "模型调度表"): a read,
	// a write confined to the isolated worktree, and a test run there. None
	// of them reaches outside the sandbox, so none is an external commitment.
	"browser.read":      {Name: "browser.read", Reversible: true, DefaultMode: "auto"},
	"fs.write.worktree": {Name: "fs.write.worktree", Reversible: true, DefaultMode: "ask"},
	"test.run":          {Name: "test.run", Reversible: true, DefaultMode: "ask"},
}

// ErrGrantSourceRejected is returned if a non-user-confirmed caller tries to mint a Grant.
var ErrGrantSourceRejected = errors.New("defense: grants may only be created via user_confirmed source")

// ErrUnknownActionClass is returned when a grant references an unregistered action class.
var ErrUnknownActionClass = errors.New("defense: unknown action class")

// ErrStaleEpoch is returned when a Brain write carries an epoch strictly behind
// the current primary brain_lease epoch (epoch fencing).
var ErrStaleEpoch = errors.New("defense: stale brain epoch rejected")

// ErrCommitmentNotFound is returned when confirming a commitment that does not
// exist or is no longer in draft state.
var ErrCommitmentNotFound = errors.New("defense: commitment not found or not in draft status")

// ErrGrantMismatch is returned when confirming a commitment with a missing,
// revoked, expired, or wrong-class grant.
var ErrGrantMismatch = errors.New("defense: grant is inactive or does not match commitment action class")

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func checkBrainEpochFenceQ(ctx context.Context, q rowQuerier, claimedEpoch int64) (int64, error) {
	if q == nil {
		return claimedEpoch, nil
	}
	var curEpoch int64
	err := q.QueryRowContext(ctx, `SELECT epoch FROM brain_lease WHERE lease_id = 'primary'`).Scan(&curEpoch)
	if errors.Is(err, sql.ErrNoRows) {
		return claimedEpoch, nil
	}
	if err != nil {
		return 0, err
	}
	if claimedEpoch > 0 && claimedEpoch < curEpoch {
		return curEpoch, ErrStaleEpoch
	}
	if claimedEpoch == 0 {
		return curEpoch, nil
	}
	return claimedEpoch, nil
}

// CheckBrainEpochFence verifies claimedEpoch against brain_lease (if initialized).
// A claimedEpoch of 0 bypasses caller-side pinning and returns the current lease epoch.
func CheckBrainEpochFence(ctx context.Context, db *sql.DB, claimedEpoch int64) (int64, error) {
	if db == nil {
		return claimedEpoch, nil
	}
	return checkBrainEpochFenceQ(ctx, db, claimedEpoch)
}

// Grant is an auditable, time-bounded, revocable permission record.
type Grant struct {
	GrantID     string `json:"grant_id"`
	ActionClass string `json:"action_class"`
	ScopeJSON   string `json:"scope_json"`
	ExpiresAt   int64  `json:"expires_at"`
	RevokedAt   int64  `json:"revoked_at"`
	Source      string `json:"source"`
	Epoch       int64  `json:"epoch,omitempty"`
	CreatedAt   int64  `json:"created_at"`
}

// GrantStore manages user-confirmed action_grants rows in SQLite.
type GrantStore struct {
	db    *sql.DB
	now   func() time.Time
	epoch int64
}

func NewGrantStore(db *sql.DB) *GrantStore {
	return &GrantStore{db: db, now: time.Now}
}

// WithEpoch returns a shallow copy of this store handle pinned to a brain lease epoch fence.
func (s *GrantStore) WithEpoch(epoch int64) *GrantStore {
	if s == nil {
		return nil
	}
	cp := *s
	cp.epoch = epoch
	return &cp
}

func (s *GrantStore) CreateUserGrant(ctx context.Context, actionClass, scopeJSON string, ttl time.Duration, source string) (Grant, error) {
	if source != "user_confirmed" {
		return Grant{}, ErrGrantSourceRejected
	}
	actionClass = strings.TrimSpace(actionClass)
	if _, ok := BuiltinActionClasses[actionClass]; !ok {
		return Grant{}, fmt.Errorf("%w: %q", ErrUnknownActionClass, actionClass)
	}
	if strings.TrimSpace(scopeJSON) == "" {
		scopeJSON = "{}"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Grant{}, err
	}
	defer func() { _ = tx.Rollback() }()
	effEpoch, err := checkBrainEpochFenceQ(ctx, tx, s.epoch)
	if err != nil {
		return Grant{}, err
	}
	now := s.now().Unix()
	var exp int64
	if ttl > 0 {
		exp = now + int64(ttl.Seconds())
	}
	g := Grant{
		GrantID:     uuid.NewString(),
		ActionClass: actionClass,
		ScopeJSON:   scopeJSON,
		ExpiresAt:   exp,
		Source:      source,
		Epoch:       effEpoch,
		CreatedAt:   now,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO action_grants(grant_id, action_class, scope_json, expires_at, revoked_at, source, epoch, created_at)
		 VALUES(?, ?, ?, ?, 0, ?, ?, ?)`,
		g.GrantID, g.ActionClass, g.ScopeJSON, g.ExpiresAt, g.Source, g.Epoch, g.CreatedAt,
	); err != nil {
		return Grant{}, err
	}
	if err := tx.Commit(); err != nil {
		return Grant{}, err
	}
	return g, nil
}

func (s *GrantStore) Revoke(ctx context.Context, grantID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := checkBrainEpochFenceQ(ctx, tx, s.epoch); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE action_grants SET revoked_at = ? WHERE grant_id = ?`, s.now().Unix(), grantID); err != nil {
		return err
	}
	return tx.Commit()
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
		`SELECT grant_id, action_class, scope_json, expires_at, revoked_at, source, epoch, created_at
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
		if err := rows.Scan(&g.GrantID, &g.ActionClass, &g.ScopeJSON, &g.ExpiresAt, &g.RevokedAt, &g.Source, &g.Epoch, &g.CreatedAt); err != nil {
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
	Epoch        int64  `json:"epoch,omitempty"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
}

// CommitmentLedger tracks external commitments so nothing binds the user silently.
type CommitmentLedger struct {
	db    *sql.DB
	now   func() time.Time
	epoch int64
}

func NewCommitmentLedger(db *sql.DB) *CommitmentLedger {
	return &CommitmentLedger{db: db, now: time.Now}
}

// WithEpoch returns a shallow copy of this ledger handle pinned to a brain lease epoch fence.
func (l *CommitmentLedger) WithEpoch(epoch int64) *CommitmentLedger {
	if l == nil {
		return nil
	}
	cp := *l
	cp.epoch = epoch
	return &cp
}

func (l *CommitmentLedger) RecordDraft(ctx context.Context, counterparty, summary, actionClass string, dueAt int64) (Commitment, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return Commitment{}, err
	}
	defer func() { _ = tx.Rollback() }()
	effEpoch, err := checkBrainEpochFenceQ(ctx, tx, l.epoch)
	if err != nil {
		return Commitment{}, err
	}
	now := l.now().Unix()
	c := Commitment{
		CommitmentID: uuid.NewString(),
		Counterparty: strings.TrimSpace(counterparty),
		Summary:      strings.TrimSpace(summary),
		ActionClass:  strings.TrimSpace(actionClass),
		Status:       "draft",
		DueAt:        dueAt,
		Epoch:        effEpoch,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO commitment_ledger(commitment_id, counterparty, summary, action_class, grant_id, status, due_at, epoch, created_at, updated_at)
		 VALUES(?, ?, ?, ?, '', ?, ?, ?, ?, ?)`,
		c.CommitmentID, c.Counterparty, c.Summary, c.ActionClass, c.Status, c.DueAt, c.Epoch, c.CreatedAt, c.UpdatedAt,
	); err != nil {
		return Commitment{}, err
	}
	if err := tx.Commit(); err != nil {
		return Commitment{}, err
	}
	return c, nil
}

func (l *CommitmentLedger) Confirm(ctx context.Context, commitmentID, grantID string) error {
	commitmentID = strings.TrimSpace(commitmentID)
	grantID = strings.TrimSpace(grantID)
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := checkBrainEpochFenceQ(ctx, tx, l.epoch); err != nil {
		return err
	}
	now := l.now().Unix()
	var actionClass, status string
	err = tx.QueryRowContext(ctx,
		`SELECT action_class, status FROM commitment_ledger WHERE commitment_id = ?`,
		commitmentID,
	).Scan(&actionClass, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrCommitmentNotFound
	}
	if err != nil {
		return err
	}
	if status != "draft" {
		return ErrCommitmentNotFound
	}
	if grantID != "" {
		var grantClass string
		var revokedAt, expiresAt int64
		err = tx.QueryRowContext(ctx,
			`SELECT action_class, revoked_at, expires_at FROM action_grants WHERE grant_id = ?`,
			grantID,
		).Scan(&grantClass, &revokedAt, &expiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrGrantMismatch
		}
		if err != nil {
			return err
		}
		if revokedAt != 0 || (expiresAt != 0 && expiresAt <= now) || grantClass != actionClass {
			return ErrGrantMismatch
		}
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE commitment_ledger SET status = 'confirmed', grant_id = ?, updated_at = ?
		 WHERE commitment_id = ? AND status = 'draft'`,
		grantID, now, commitmentID,
	)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrCommitmentNotFound
	}
	return tx.Commit()
}

func (l *CommitmentLedger) UpdateStatus(ctx context.Context, commitmentID, status string) error {
	status = strings.ToLower(strings.TrimSpace(status))
	switch status {
	case "draft", "confirmed", "cancelled", "fulfilled":
	default:
		return errors.New("defense: invalid commitment status")
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := checkBrainEpochFenceQ(ctx, tx, l.epoch); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE commitment_ledger SET status = ?, updated_at = ? WHERE commitment_id = ?`,
		status, l.now().Unix(), strings.TrimSpace(commitmentID),
	); err != nil {
		return err
	}
	return tx.Commit()
}

func escapeLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// CancelByMatch cancels every open commitment whose counterparty or summary
// contains needle. It is the deterministic half of "the user cancelled this";
// what the user meant is decided upstream, never by a keyword here.
func (l *CommitmentLedger) CancelByMatch(ctx context.Context, needle string) (int, error) {
	needle = strings.TrimSpace(needle)
	if needle == "" {
		return 0, nil
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := checkBrainEpochFenceQ(ctx, tx, l.epoch); err != nil {
		return 0, err
	}
	pat := "%" + escapeLikePattern(needle) + "%"
	res, err := tx.ExecContext(ctx,
		`UPDATE commitment_ledger SET status = 'cancelled', updated_at = ?
		 WHERE status IN ('draft', 'confirmed') AND (counterparty LIKE ? ESCAPE '\' OR summary LIKE ? ESCAPE '\')`,
		l.now().Unix(), pat, pat)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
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

// MatchGrantScope reports whether params satisfy the restrictions encoded in
// scopeJSON. An empty string or "{}" imposes no scope restriction. Non-empty
// malformed JSON, non-object JSON, or unrecognized restriction keys fail closed
// (return false).
//
// Supported restriction keys:
//   - "domains" / "allowed_domains": string or []string matched against
//     params["domain"], params["host"], or the hostname of params["url"].
//   - "recipients" / "allowed_recipients": string or []string matched against
//     params["recipient"], params["to"], or comma/semicolon-separated
//     params["recipients"] (every recipient must match an entry or "@domain").
//   - "max_amount": non-negative number (or numeric string) bounding params["amount"].
//   - "task_types": string or []string matched against params["task_type"].
//   - "projects": string or []string matched against params["project"].
//   - "paths": string or []string clean slash-prefix match against params["path"]
//     (rejects ".." traversal).
func MatchGrantScope(scopeJSON string, params map[string]string) bool {
	raw := strings.TrimSpace(scopeJSON)
	if raw == "" || raw == "{}" {
		return true
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &obj); err != nil || obj == nil {
		return false
	}
	if len(obj) == 0 {
		return true
	}
	for k, v := range obj {
		switch k {
		case "domains", "allowed_domains":
			allowed, ok := parseScopeStringList(v)
			if !ok || !matchScopeDomain(allowed, params) {
				return false
			}
		case "recipients", "allowed_recipients":
			allowed, ok := parseScopeStringList(v)
			if !ok || !matchScopeRecipients(allowed, params) {
				return false
			}
		case "max_amount":
			limit, ok := parseScopeAmount(v)
			if !ok || !matchScopeAmount(limit, params["amount"]) {
				return false
			}
		case "task_types":
			allowed, ok := parseScopeStringList(v)
			if !ok || !matchScopeExact(allowed, params["task_type"]) {
				return false
			}
		case "projects":
			allowed, ok := parseScopeStringList(v)
			if !ok || !matchScopeExact(allowed, params["project"]) {
				return false
			}
		case "paths":
			allowed, ok := parseScopeStringList(v)
			if !ok || !matchScopePath(allowed, params["path"]) {
				return false
			}
		default:
			// Fail closed on unrecognized restriction keys.
			return false
		}
	}
	return true
}

func parseScopeStringList(raw json.RawMessage) ([]string, bool) {
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		single = strings.TrimSpace(single)
		if single == "" {
			return nil, false
		}
		return []string{single}, true
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil || len(list) == 0 {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, false
		}
		out = append(out, s)
	}
	return out, len(out) > 0
}

func parseScopeAmount(raw json.RawMessage) (float64, bool) {
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
			return 0, false
		}
		return f, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return 0, false
		}
		return v, true
	}
	return 0, false
}

func matchScopeDomain(allowed []string, params map[string]string) bool {
	target := strings.TrimSpace(params["domain"])
	if target == "" {
		target = strings.TrimSpace(params["host"])
	}
	if target == "" {
		if rawURL := strings.TrimSpace(params["url"]); rawURL != "" {
			u, err := url.Parse(rawURL)
			if err != nil {
				return false
			}
			target = u.Hostname()
		}
	}
	target = strings.TrimRight(strings.ToLower(target), ".")
	if target == "" {
		return false
	}
	for _, a := range allowed {
		a = strings.TrimRight(strings.ToLower(strings.TrimSpace(a)), ".")
		if strings.HasPrefix(a, "*.") {
			suffix := strings.TrimPrefix(a, "*.")
			if suffix != "" && strings.HasSuffix(target, "."+suffix) {
				return true
			}
			continue
		}
		if a != "" && (target == a || strings.HasSuffix(target, "."+a)) {
			return true
		}
	}
	return false
}

func matchScopeRecipients(allowed []string, params map[string]string) bool {
	raw := strings.TrimSpace(params["recipients"])
	if raw == "" {
		raw = strings.TrimSpace(params["to"])
	}
	if raw == "" {
		raw = strings.TrimSpace(params["recipient"])
	}
	if raw == "" {
		return false
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' })
	if len(parts) == 0 {
		return false
	}
	for _, p := range parts {
		rcpt := strings.ToLower(strings.TrimSpace(p))
		if rcpt == "" {
			continue
		}
		matched := false
		for _, a := range allowed {
			a = strings.ToLower(strings.TrimSpace(a))
			if strings.HasPrefix(a, "@") {
				if strings.HasSuffix(rcpt, a) && len(rcpt) > len(a) {
					matched = true
					break
				}
			} else if rcpt == a {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func matchScopeAmount(limit float64, raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return false
	}
	return v <= limit
}

func matchScopeExact(allowed []string, val string) bool {
	val = strings.ToLower(strings.TrimSpace(val))
	if val == "" {
		return false
	}
	for _, a := range allowed {
		if val == strings.ToLower(strings.TrimSpace(a)) {
			return true
		}
	}
	return false
}

func matchScopePath(allowed []string, raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	norm := strings.ReplaceAll(raw, "\\", "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return false
		}
	}
	clean := path.Clean(norm)
	for _, a := range allowed {
		anorm := strings.ReplaceAll(strings.TrimSpace(a), "\\", "/")
		if anorm == "" {
			continue
		}
		aclean := strings.TrimSuffix(path.Clean(anorm), "/")
		if aclean == "" {
			aclean = "/"
		}
		if clean == aclean || (aclean != "/" && strings.HasPrefix(clean, aclean+"/")) || (aclean == "/" && strings.HasPrefix(clean, "/")) {
			return true
		}
	}
	return false
}
