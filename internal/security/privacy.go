// SPDX-License-Identifier: AGPL-3.0-or-later

package security

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Sensitivity classifies data before it crosses local memory or cloud-model boundaries.
type Sensitivity string

const (
	SensitivityS0 Sensitivity = "S0" // Secrets, OTPs, cookies, private keys, ID/card numbers — NEVER leave host or enter memory/vectors.
	SensitivityS1 Sensitivity = "S1" // Personal PII, health/financial details — reversible local placeholder redaction before cloud egress; no cloud embeddings.
	SensitivityS2 Sensitivity = "S2" // Ordinary work notes, schedules, trimmed snippets — allowed after deterministic noise trim.
)

// ErrS0Blocked is returned when S0 secret material attempts to cross a cloud or memory boundary.
var ErrS0Blocked = errors.New("security: S0 secret material blocked from egress or memory")

var (
	s0Patterns = []*regexp.Regexp{
		regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`),
		regexp.MustCompile(`\bghp_[A-Za-z0-9]{20,}\b`),
		regexp.MustCompile(`(?i)\b(?:bearer|cookie|session_id)\s*[:=]\s*[A-Za-z0-9._-]{12,}`),
		regexp.MustCompile(`(?i)(?:verification code|验证码|otp)[^\d]{0,16}\b\d{6}\b`),
		regexp.MustCompile(`-----BEGIN [A-Z ]+ PRIVATE KEY-----`),
		regexp.MustCompile(`\b[1-9]\d{5}(?:19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[\dXx]\b`), // 18-digit CN ID
	}
	s1PhoneRe = regexp.MustCompile(`\b1[3-9]\d{9}\b`)
	s1EmailRe = regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`)
)

// ClassifySensitivity deterministically assigns S0, S1, or S2 to text.
func ClassifySensitivity(text string) Sensitivity {
	for _, re := range s0Patterns {
		if re.MatchString(text) {
			return SensitivityS0
		}
	}
	if s1PhoneRe.MatchString(text) || s1EmailRe.MatchString(text) {
		return SensitivityS1
	}
	return SensitivityS2
}

// RedactForCloud enforces S0/S1/S2 egress rules.
// S0 returns ErrS0Blocked; S1 replaces PII with reversible local placeholders;
// S2 returns trimmed text unchanged.
func RedactForCloud(text string) (redacted string, level Sensitivity, mapping map[string]string, err error) {
	level = ClassifySensitivity(text)
	if level == SensitivityS0 {
		return "", SensitivityS0, nil, ErrS0Blocked
	}
	if level == SensitivityS2 {
		return strings.TrimSpace(text), SensitivityS2, nil, nil
	}
	mapping = make(map[string]string)
	out := text
	idx := 0
	replaceWith := func(re *regexp.Regexp, label string) {
		out = re.ReplaceAllStringFunc(out, func(match string) string {
			for k, v := range mapping {
				if v == match {
					return k
				}
			}
			idx++
			token := fmt.Sprintf("〈%s%d〉", label, idx)
			mapping[token] = match
			return token
		})
	}
	replaceWith(s1PhoneRe, "电话")
	replaceWith(s1EmailRe, "邮箱")
	return strings.TrimSpace(out), SensitivityS1, mapping, nil
}

// RestorePlaceholders restores local S1 placeholders in a cloud response.
func RestorePlaceholders(text string, mapping map[string]string) string {
	out := text
	for token, orig := range mapping {
		out = strings.ReplaceAll(out, token, orig)
	}
	return out
}

// EgressEntry is one auditable cloud-model transmission row in egress_ledger.
type EgressEntry struct {
	ID               string      `json:"id"`
	Source           string      `json:"source"`
	Sensitivity      Sensitivity `json:"sensitivity"`
	ModelSlot        string      `json:"model_slot"`
	Provider         string      `json:"provider"`
	Tokens           int64       `json:"tokens"`
	RedactionApplied bool        `json:"redaction_applied"`
	Purpose          string      `json:"purpose"`
	At               int64       `json:"at"`
}

// EgressProviderSummary aggregates egress over a time window per provider.
type EgressProviderSummary struct {
	Provider      string `json:"provider"`
	Calls         int    `json:"calls"`
	TotalTokens   int64  `json:"total_tokens"`
	RedactedCalls int    `json:"redacted_calls"`
}

// EgressLedger persists auditable cloud egress records in SQLite.
type EgressLedger struct {
	db  *sql.DB
	now func() time.Time
}

func NewEgressLedger(db *sql.DB) *EgressLedger {
	return &EgressLedger{db: db, now: time.Now}
}

func (l *EgressLedger) Record(ctx context.Context, e EgressEntry) error {
	if l == nil || l.db == nil {
		return nil
	}
	if e.ID == "" {
		e.ID = uuid.NewString()
	}
	if e.At == 0 {
		e.At = l.now().Unix()
	}
	redacted := 0
	if e.RedactionApplied {
		redacted = 1
	}
	_, err := l.db.ExecContext(ctx,
		`INSERT INTO egress_ledger(id, source, sensitivity, model_slot, provider, tokens, redaction_applied, purpose, at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.Source, string(e.Sensitivity), e.ModelSlot, e.Provider, e.Tokens, redacted, e.Purpose, e.At,
	)
	return err
}

func (l *EgressLedger) SummaryLastDays(ctx context.Context, days int) ([]EgressProviderSummary, error) {
	if l == nil || l.db == nil {
		return nil, nil
	}
	if days <= 0 {
		days = 30
	}
	since := l.now().AddDate(0, 0, -days).Unix()
	rows, err := l.db.QueryContext(ctx,
		`SELECT provider, COUNT(*), COALESCE(SUM(tokens), 0), COALESCE(SUM(redaction_applied), 0)
		 FROM egress_ledger WHERE at >= ? GROUP BY provider ORDER BY SUM(tokens) DESC`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EgressProviderSummary
	for rows.Next() {
		var s EgressProviderSummary
		if err := rows.Scan(&s.Provider, &s.Calls, &s.TotalTokens, &s.RedactedCalls); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (l *EgressLedger) Recent(ctx context.Context, limit int) ([]EgressEntry, error) {
	if l == nil || l.db == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := l.db.QueryContext(ctx,
		`SELECT id, source, sensitivity, model_slot, provider, tokens, redaction_applied, purpose, at
		 FROM egress_ledger ORDER BY at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EgressEntry
	for rows.Next() {
		var e EgressEntry
		var sens string
		var red int
		if err := rows.Scan(&e.ID, &e.Source, &sens, &e.ModelSlot, &e.Provider, &e.Tokens, &red, &e.Purpose, &e.At); err != nil {
			return nil, err
		}
		e.Sensitivity = Sensitivity(sens)
		e.RedactionApplied = red != 0
		out = append(out, e)
	}
	return out, rows.Err()
}
