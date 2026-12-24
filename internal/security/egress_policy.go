// SPDX-License-Identifier: AGPL-3.0-or-later

package security

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Pause scopes and privacy tiers as they are stored in egress_pauses and
// source_privacy_tiers (migration V101). The literals are duplicated in
// internal/config/privacy.go because neither package may import the other;
// webui/panel guards the pair with a cross-package test.
const (
	ScopeSource      = "source"
	ScopeProvider    = "provider"
	ScopeGlobal      = "global"
	ScopeGlobalValue = "*"
)

const (
	TierStandard  = "standard"
	TierStrict    = "strict"
	TierLocalOnly = "local_only"
)

// LocalOnlyCapabilityNote is the honest capability-downgrade note a caller
// must surface when a source is pinned to local models. It is deliberately
// blunt: the cloud capability is gone for that source, not merely degraded.
const LocalOnlyCapabilityNote = "This source is limited to local models; cloud models are refused for it, so cloud-only capabilities are unavailable."

var (
	// ErrEgressPaused is the sentinel behind a refusal caused by a pause row.
	ErrEgressPaused = errors.New("security: egress paused for this scope")
	// ErrEgressLocalOnly is the sentinel behind a local_only source reaching
	// for a model that is not local.
	ErrEgressLocalOnly = errors.New("security: source is local_only and the target model is not local")
	// ErrStrictRequiresRedaction is the sentinel behind a strict-tier source
	// whose S1 payload reached egress without redaction being applied.
	ErrStrictRequiresRedaction = errors.New("security: strict source requires redaction before egress")
	// ErrNoEgressDB is returned when the policy has no database to read.
	ErrNoEgressDB = errors.New("security: egress policy has no database")
)

// AllPrivacyTiers lists every tier the store accepts, in ascending strictness.
func AllPrivacyTiers() []string { return []string{TierStandard, TierStrict, TierLocalOnly} }

func validTier(tier string) bool {
	switch tier {
	case TierStandard, TierStrict, TierLocalOnly:
		return true
	default:
		return false
	}
}

func validScope(kind string) bool {
	switch kind {
	case ScopeSource, ScopeProvider, ScopeGlobal:
		return true
	default:
		return false
	}
}

// EgressPause is one row of the pause list.
type EgressPause struct {
	ScopeKind  string `json:"scope_kind"`
	ScopeValue string `json:"scope_value"`
	Paused     bool   `json:"paused"`
	Reason     string `json:"reason"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`
}

// EgressScopeSummary aggregates egress_ledger rows for one provider or one
// source inside the summary window.
type EgressScopeSummary struct {
	Name             string `json:"name"`
	Rows             int    `json:"rows"`
	Tokens           int64  `json:"tokens"`
	RedactedRows     int    `json:"redacted_rows"`
	RedactionApplied bool   `json:"redaction_applied"`
}

// EgressSummary is the windowed read model behind the console's egress page:
// per-provider and per-source totals over the same rows.
type EgressSummary struct {
	Days      int                  `json:"days"`
	Since     int64                `json:"since"`
	Providers []EgressScopeSummary `json:"providers"`
	Sources   []EgressScopeSummary `json:"sources"`
}

// EgressCall describes one outbound model call the caller is about to make.
type EgressCall struct {
	Source      string
	Provider    string
	ModelSlot   string
	Purpose     string
	LocalModel  bool
	Sensitivity Sensitivity // S0/S1/S2 of the outbound payload; strict refuses S1+
}

// EgressDecision is the verdict. A refusal always carries the scope that
// refused it, a human reason, and a sentinel from Err.
type EgressDecision struct {
	Allowed bool   `json:"allowed"`
	Scope   string `json:"scope,omitempty"`
	Tier    string `json:"tier"`
	Reason  string `json:"reason,omitempty"`
	Note    string `json:"note,omitempty"`

	err error
}

// Err returns the sentinel behind a refusal, or nil when the call may proceed.
func (d EgressDecision) Err() error { return d.err }

// EgressPolicy reads and writes the pause list and the per-source privacy
// tier, and decides whether one outbound call may proceed.
type EgressPolicy struct {
	db    *sql.DB
	audit *Audit
	now   func() time.Time
}

// NewEgressPolicy wraps a migrated database. audit may be nil, in which case a
// refusal is still refused but no audit row is written — callers that need the
// trail must pass one.
func NewEgressPolicy(db *sql.DB, audit *Audit) *EgressPolicy {
	return &EgressPolicy{db: db, audit: audit, now: time.Now}
}

// SetPause writes one pause row. A global pause ignores the value and always
// stores the wildcard, so the one-click switch has exactly one row.
func (p *EgressPolicy) SetPause(ctx context.Context, kind, value string, paused bool, reason string) error {
	if p == nil || p.db == nil {
		return ErrNoEgressDB
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	value = strings.TrimSpace(value)
	if !validScope(kind) {
		return fmt.Errorf("security: unknown pause scope %q", kind)
	}
	if kind == ScopeGlobal {
		value = ScopeGlobalValue
	}
	if kind == ScopeSource {
		// Fold the source name so a pause written as "conversation" and a
		// lookup for "chat" (or the reverse) meet on one row.
		value = CanonicalSource(value)
	}
	if value == "" {
		return errors.New("security: pause scope value is required")
	}
	flag := 0
	if paused {
		flag = 1
	}
	now := p.now().Unix()
	_, err := p.db.ExecContext(ctx,
		`INSERT INTO egress_pauses(scope_kind, scope_value, paused, reason, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?)
		 ON CONFLICT(scope_kind, scope_value) DO UPDATE SET
		   paused = excluded.paused, reason = excluded.reason, updated_at = excluded.updated_at`,
		kind, value, flag, strings.TrimSpace(reason), now, now)
	return err
}

// Pauses returns every pause row, paused or not, newest scope first is not
// promised — the caller sorts for display.
func (p *EgressPolicy) Pauses(ctx context.Context) ([]EgressPause, error) {
	if p == nil || p.db == nil {
		return nil, ErrNoEgressDB
	}
	rows, err := p.db.QueryContext(ctx,
		`SELECT scope_kind, scope_value, paused, reason, created_at, updated_at
		 FROM egress_pauses ORDER BY scope_kind, scope_value`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EgressPause{}
	for rows.Next() {
		var e EgressPause
		var paused int
		if err := rows.Scan(&e.ScopeKind, &e.ScopeValue, &paused, &e.Reason, &e.CreatedAt, &e.UpdatedAt); err != nil {
			return nil, err
		}
		e.Paused = paused != 0
		out = append(out, e)
	}
	return out, rows.Err()
}

func (p *EgressPolicy) activePauses(ctx context.Context) (map[string]string, error) {
	rows, err := p.db.QueryContext(ctx,
		`SELECT scope_kind, scope_value, reason FROM egress_pauses WHERE paused = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var kind, value, reason string
		if err := rows.Scan(&kind, &value, &reason); err != nil {
			return nil, err
		}
		if kind == ScopeGlobal {
			// A global row refuses regardless of the value it was written with.
			out[pauseKey(ScopeGlobal, ScopeGlobalValue)] = reason
			continue
		}
		out[pauseKey(kind, value)] = reason
	}
	return out, rows.Err()
}

func pauseKey(kind, value string) string { return kind + "\x00" + value }

// SetTier raises or lowers one source's privacy tier.
func (p *EgressPolicy) SetTier(ctx context.Context, source, tier string) error {
	if p == nil || p.db == nil {
		return ErrNoEgressDB
	}
	source = CanonicalSource(source)
	if source == "" {
		return errors.New("security: source is required")
	}
	tier = strings.ToLower(strings.TrimSpace(tier))
	if !validTier(tier) {
		return fmt.Errorf("security: unknown privacy tier %q", tier)
	}
	_, err := p.db.ExecContext(ctx,
		`INSERT INTO source_privacy_tiers(source, tier, updated_at) VALUES(?, ?, ?)
		 ON CONFLICT(source) DO UPDATE SET tier = excluded.tier, updated_at = excluded.updated_at`,
		source, tier, p.now().Unix())
	return err
}

// TierOf returns the source's tier, defaulting to standard when no row exists.
// On a DB error or invalid stored tier it fails closed to TierLocalOnly so a
// transient error never downgrades a restricted source.
func (p *EgressPolicy) TierOf(ctx context.Context, source string) string {
	tier, err := p.tierOfErr(ctx, source)
	if err != nil {
		return TierLocalOnly
	}
	return tier
}

func (p *EgressPolicy) tierOfErr(ctx context.Context, source string) (string, error) {
	if p == nil || p.db == nil {
		return TierLocalOnly, ErrNoEgressDB
	}
	var tier string
	key := CanonicalSource(source)
	err := p.db.QueryRowContext(ctx,
		`SELECT tier FROM source_privacy_tiers WHERE source = ?`, key).Scan(&tier)
	if errors.Is(err, sql.ErrNoRows) {
		return TierStandard, nil
	}
	if err != nil {
		return TierLocalOnly, err
	}
	if !validTier(tier) {
		return TierLocalOnly, fmt.Errorf("security: invalid privacy tier %q for source %q", tier, key)
	}
	return tier, nil
}

// Tiers returns every explicit tier row keyed by source.
func (p *EgressPolicy) Tiers(ctx context.Context) (map[string]string, error) {
	if p == nil || p.db == nil {
		return nil, ErrNoEgressDB
	}
	rows, err := p.db.QueryContext(ctx, `SELECT source, tier FROM source_privacy_tiers ORDER BY source`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var source, tier string
		if err := rows.Scan(&source, &tier); err != nil {
			return nil, err
		}
		out[source] = tier
	}
	return out, rows.Err()
}

// Decide is the gate every outbound model call must pass. It never silently
// downgrades: a paused scope or a local_only source aimed at a cloud model is
// refused, and every refusal writes an audit row.
func (p *EgressPolicy) Decide(ctx context.Context, call EgressCall) (EgressDecision, error) {
	if p == nil || p.db == nil {
		return EgressDecision{}, ErrNoEgressDB
	}
	tier, err := p.tierOfErr(ctx, call.Source)
	if err != nil {
		// Fail closed: an unreadable tier must not downgrade to standard.
		return EgressDecision{Allowed: false, Tier: tier}, err
	}
	dec := EgressDecision{Allowed: true, Tier: tier}
	if tier == TierLocalOnly {
		dec.Note = LocalOnlyCapabilityNote
	}
	pauses, err := p.activePauses(ctx)
	if err != nil {
		// Fail closed: an unreadable pause list is not a licence to send.
		return EgressDecision{Allowed: false, Tier: tier}, err
	}
	source := strings.TrimSpace(call.Source)
	provider := strings.TrimSpace(call.Provider)
	for _, check := range []struct{ kind, value string }{
		{ScopeGlobal, ScopeGlobalValue},
		{ScopeSource, CanonicalSource(source)},
		{ScopeProvider, provider},
	} {
		if reason, ok := pauses[pauseKey(check.kind, check.value)]; ok {
			return p.refuse(ctx, call, dec, check.kind,
				fmt.Sprintf("egress paused for %s %q%s", check.kind, check.value, pauseReasonSuffix(reason)),
				ErrEgressPaused)
		}
	}
	// S0 secrets never cross a cloud egress boundary under any tier, and
	// under strict tier they are refused even for local models. Local model
	// calls under standard/local_only stay on the host.
	if call.Sensitivity == SensitivityS0 && (tier == TierStrict || !call.LocalModel) {
		return p.refuse(ctx, call, dec, "sensitivity",
			fmt.Sprintf("source %q payload contains S0 secrets", source),
			ErrS0Blocked)
	}
	if tier == TierLocalOnly && !call.LocalModel {
		return p.refuse(ctx, call, dec, "tier",
			fmt.Sprintf("source %q is local_only and the target model is not local", source),
			ErrEgressLocalOnly)
	}
	// strict means "leaves the machine with redaction applied". An S1 payload
	// whose PII was not replaced must not be sent.
	if tier == TierStrict && call.Sensitivity == SensitivityS1 {
		return p.refuse(ctx, call, dec, "tier",
			fmt.Sprintf("source %q is strict and the payload was not redacted before egress", source),
			ErrStrictRequiresRedaction)
	}
	return dec, nil
}

// PausedForSource reports whether source (or the global switch) is currently
// paused, so sensory loops can stop reading a source before any model call is
// attempted. An unreadable pause list fails closed.
func (p *EgressPolicy) PausedForSource(ctx context.Context, source string) bool {
	if p == nil || p.db == nil {
		return false
	}
	pauses, err := p.activePauses(ctx)
	if err != nil {
		return true
	}
	if _, ok := pauses[pauseKey(ScopeGlobal, ScopeGlobalValue)]; ok {
		return true
	}
	if strings.TrimSpace(source) != "" {
		if _, ok := pauses[pauseKey(ScopeSource, CanonicalSource(source))]; ok {
			return true
		}
	}
	return false
}

func pauseReasonSuffix(reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ""
	}
	return ": " + reason
}

func (p *EgressPolicy) refuse(ctx context.Context, call EgressCall, dec EgressDecision, scope, reason string, sentinel error) (EgressDecision, error) {
	dec.Allowed = false
	dec.Scope = scope
	dec.Reason = reason
	dec.err = sentinel
	if p.audit == nil {
		return dec, nil
	}
	if err := p.audit.Record(ctx, Entry{
		Who:    "egress-policy",
		What:   "egress:refused",
		Target: strings.TrimSpace(call.Source) + "->" + strings.TrimSpace(call.Provider),
		Result: "denied",
		Detail: reason,
	}); err != nil {
		return dec, fmt.Errorf("security: record egress refusal: %w", err)
	}
	return dec, nil
}

// Summary aggregates egress_ledger over the last days (30 when unset), per
// provider and per source, with rows outside the window excluded.
func (p *EgressPolicy) Summary(ctx context.Context, days int) (EgressSummary, error) {
	if p == nil || p.db == nil {
		return EgressSummary{}, ErrNoEgressDB
	}
	if days <= 0 {
		days = 30
	}
	since := p.now().AddDate(0, 0, -days).Unix()
	out := EgressSummary{Days: days, Since: since, Providers: []EgressScopeSummary{}, Sources: []EgressScopeSummary{}}

	providers, err := p.scopeSummary(ctx,
		`SELECT provider, COUNT(*), COALESCE(SUM(tokens), 0), COALESCE(SUM(redaction_applied), 0)
		 FROM egress_ledger WHERE at >= ? GROUP BY provider ORDER BY SUM(tokens) DESC`, since)
	if err != nil {
		return EgressSummary{}, err
	}
	out.Providers = providers

	sources, err := p.scopeSummary(ctx,
		`SELECT source, COUNT(*), COALESCE(SUM(tokens), 0), COALESCE(SUM(redaction_applied), 0)
		 FROM egress_ledger WHERE at >= ? GROUP BY source ORDER BY SUM(tokens) DESC`, since)
	if err != nil {
		return EgressSummary{}, err
	}
	out.Sources = sources
	return out, nil
}

func (p *EgressPolicy) scopeSummary(ctx context.Context, query string, since int64) ([]EgressScopeSummary, error) {
	rows, err := p.db.QueryContext(ctx, query, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EgressScopeSummary{}
	for rows.Next() {
		var s EgressScopeSummary
		if err := rows.Scan(&s.Name, &s.Rows, &s.Tokens, &s.RedactedRows); err != nil {
			return nil, err
		}
		s.RedactionApplied = s.RedactedRows > 0
		out = append(out, s)
	}
	return out, rows.Err()
}
