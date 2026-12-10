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
		regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`),
		regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{22,}\b`),
		regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
		regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
		regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`),
		regexp.MustCompile(`\b[rs]k_(?:live|test)_[0-9A-Za-z]{16,}\b`),
		regexp.MustCompile(`(?i)\b(?:bearer|cookie|session_id)\s*[:=]\s*[A-Za-z0-9._-]{12,}`),
		regexp.MustCompile(`(?i)(?:verification code|验证码|otp)[^\d]{0,16}\b\d{6}\b`),
		regexp.MustCompile(`-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----`),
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

// RedactForCloud enforces S0/S1/S2 egress rules on a single string.
// S0 returns ErrS0Blocked; S1 replaces PII with reversible local placeholders;
// S2 returns trimmed text unchanged.
func RedactForCloud(text string) (redacted string, level Sensitivity, mapping map[string]string, err error) {
	sess := NewRedactionSession()
	redacted, level, err = sess.RedactStrict(text)
	if err != nil {
		return "", level, nil, err
	}
	return redacted, level, sess.Mapping(), nil
}

// RedactionSession maintains a monotonic placeholder counter across an entire
// multi-turn LLM request (system prompt + all turns + all structured blocks)
// so distinct PII values in different turns never collide on the same token.
type RedactionSession struct {
	nextIdx     int
	origToToken map[string]string
	tokenToOrig map[string]string
	highestSens Sensitivity
	redacted    bool
}

// NewRedactionSession creates a fresh per-request reversible redactor.
func NewRedactionSession() *RedactionSession {
	return &RedactionSession{
		origToToken: make(map[string]string),
		tokenToOrig: make(map[string]string),
		highestSens: SensitivityS2,
	}
}

// RedactStrict rejects S0 secrets with ErrS0Blocked and replaces S1 PII using
// session-unique placeholders.
func (s *RedactionSession) RedactStrict(text string) (string, Sensitivity, error) {
	if ClassifySensitivity(text) == SensitivityS0 {
		return "", SensitivityS0, ErrS0Blocked
	}
	out, lvl := s.redactS1(text)
	if lvl == SensitivityS1 {
		s.highestSens = SensitivityS1
	}
	return strings.TrimSpace(out), lvl, nil
}

// SanitizeOutbound scrubs any S0 secrets (never leaving raw keys/OTPs/cookies
// on the wire) and replaces S1 PII with session-unique reversible placeholders.
func (s *RedactionSession) SanitizeOutbound(text string) string {
	if text == "" {
		return ""
	}
	cur := text
	if ClassifySensitivity(cur) == SensitivityS0 {
		cur = Redact(cur)
		s.redacted = true
		s.highestSens = SensitivityS1
		if ClassifySensitivity(cur) == SensitivityS0 {
			for _, re := range s0Patterns {
				cur = re.ReplaceAllString(cur, "[REDACTED_S0]")
			}
		}
	}
	out, lvl := s.redactS1(cur)
	if lvl == SensitivityS1 {
		s.highestSens = SensitivityS1
	}
	return out
}

func (s *RedactionSession) redactS1(text string) (string, Sensitivity) {
	if !s1PhoneRe.MatchString(text) && !s1EmailRe.MatchString(text) {
		return text, SensitivityS2
	}
	out := text
	replaceWith := func(re *regexp.Regexp, label string) {
		out = re.ReplaceAllStringFunc(out, func(match string) string {
			if tok, ok := s.origToToken[match]; ok {
				s.redacted = true
				return tok
			}
			s.nextIdx++
			tok := fmt.Sprintf("〈%s%d〉", label, s.nextIdx)
			s.origToToken[match] = tok
			s.tokenToOrig[tok] = match
			s.redacted = true
			return tok
		})
	}
	replaceWith(s1PhoneRe, "电话")
	replaceWith(s1EmailRe, "邮箱")
	return out, SensitivityS1
}

// Mapping returns a snapshot of placeholder -> original PII mappings for this request.
func (s *RedactionSession) Mapping() map[string]string {
	if len(s.tokenToOrig) == 0 {
		return nil
	}
	cp := make(map[string]string, len(s.tokenToOrig))
	for k, v := range s.tokenToOrig {
		cp[k] = v
	}
	return cp
}

// HighestSensitivity returns S1 if any S0/S1 material was sanitized in this session, else S2.
func (s *RedactionSession) HighestSensitivity() Sensitivity { return s.highestSens }

// Redacted reports whether any S0/S1 substitution occurred in this session.
func (s *RedactionSession) Redacted() bool { return s.redacted }

// RestorePlaceholders restores local S1 placeholders in a cloud response.
func RestorePlaceholders(text string, mapping map[string]string) string {
	if len(mapping) == 0 || text == "" {
		return text
	}
	out := text
	for token, orig := range mapping {
		out = strings.ReplaceAll(out, token, orig)
	}
	return out
}

// StreamRestorer incrementally restores S1 placeholders (〈...〉) across
// arbitrary chunk boundaries during live streaming so users never see raw
// placeholder tokens flash in the UI.
type StreamRestorer struct {
	mapping map[string]string
	emit    func(string)
	pending string
}

func NewStreamRestorer(mapping map[string]string, emit func(string)) *StreamRestorer {
	return &StreamRestorer{mapping: mapping, emit: emit}
}

func (sr *StreamRestorer) Write(delta string) {
	if sr == nil || sr.emit == nil || delta == "" {
		return
	}
	if len(sr.mapping) == 0 {
		sr.emit(delta)
		return
	}
	buf := sr.pending + delta
	sr.pending = ""
	buf = RestorePlaceholders(buf, sr.mapping)

	// If buf ends with an unclosed '〈' within placeholder length, hold just that tail.
	if openIdx := strings.LastIndex(buf, "〈"); openIdx != -1 {
		tail := buf[openIdx:]
		if !strings.Contains(tail, "〉") && len([]rune(tail)) <= 16 {
			if openIdx > 0 {
				sr.emit(buf[:openIdx])
			}
			sr.pending = tail
			return
		}
	}
	sr.emit(buf)
}

func (sr *StreamRestorer) Flush() {
	if sr == nil || sr.emit == nil || sr.pending == "" {
		return
	}
	out := RestorePlaceholders(sr.pending, sr.mapping)
	sr.pending = ""
	sr.emit(out)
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
