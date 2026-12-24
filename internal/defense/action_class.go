// SPDX-License-Identifier: AGPL-3.0-or-later

package defense

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/mail"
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
	matchedCount := 0
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		addr, err := mail.ParseAddress(trimmed)
		if err != nil {
			return false
		}
		rcpt := strings.ToLower(strings.TrimSpace(addr.Address))
		if rcpt == "" {
			return false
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
		matchedCount++
	}
	return matchedCount > 0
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
