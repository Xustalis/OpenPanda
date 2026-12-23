// SPDX-License-Identifier: AGPL-3.0-or-later

// Package commitments turns conversation and mail text into commitment
// candidates, tracks the waiting/overdue state machine, and drafts local
// follow-ups without ever sending them.
package commitments

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/sessions"
)

const (
	maxSourceChars = 8000
	maxCandidates  = 20
)

var (
	// ErrNoSources is returned when no session/mail source is configured.
	ErrNoSources = errors.New("commitments: no sources to extract from")

	ioOweRe = []*regexp.Regexp{
		regexp.MustCompile(`(?:我|本人)(?:会|将|答应|同意|承诺).{0,40}?(?:给|向|帮|提交|发送|回复|发给|交|准备|确认|联系|处理|安排)`),
		regexp.MustCompile(`(?i)\bI\s+(?:will|shall|promise to|agree to|am going to|need to|have to)\s+.+`),
		regexp.MustCompile(`(?:答应|承诺)\s*(?:给|向|帮|把|要)`),
	}
	theyOweRe = []*regexp.Regexp{
		regexp.MustCompile(`(?:你|对方|他|她|老师|老板|客户)(?:会|要|答应|同意|承诺|应该).{0,40}?(?:给|向|帮|提交|发送|回复|发给|交|准备|确认|联系|处理|安排)`),
		regexp.MustCompile(`(?:请|让|麻烦|帮忙)(?:你|您)?[^。；;\n]{0,30}?(?:回信|回复|确认|提交|发送|准备|处理|安排)`),
		regexp.MustCompile(`(?i)\b(?:please|can you|could you|would you)\s+(?:send|reply|confirm|submit|review|share|provide)\b.*`),
	}
	dueDateRe = regexp.MustCompile(`(\d{4})[-/](\d{1,2})[-/](\d{1,2})`)
	dueCNRe   = regexp.MustCompile(`(\d{1,2})\s*月\s*(\d{1,2})\s*(?:日|号)`)
	clockRe   = regexp.MustCompile(`(\d{1,2})[:：](\d{2})`)
	emailRe   = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	phoneRe   = regexp.MustCompile(`\b1[3-9]\d{9}\b`)
)

// Extracted is one proposed commitment derived from a conversation or mail
// message. Tainted marks content that came from external sources (mail/IM);
// Tainted candidates are always stored in the proposed state and never
// auto-confirmed.
type Extracted struct {
	Counterparty string
	Summary      string
	Direction    string // i_owe | they_owe
	ActionClass  string
	DueAt        int64
	SourceKind   string // chat | imap_readonly | ...
	SourceRef    string
	EvidenceRef  string
	Confidence   float64
	Tainted      bool
}

// ExtractOptions bounds one extraction sweep.
type ExtractOptions struct {
	Now     time.Time
	MaxText int // default 8000
	// Hostile marks text spoken by the user to the assistant (chat). In that
	// register, "你/您" refers to the assistant, so a sentence like "请你周五
	// 前回复" is the USER's own obligation (i_owe), not a promise by the other
	// party. Mail/IM keep the default false because "你" there addresses the
	// sender's counterpart.
	Hostile bool
}

// ExtractCommitments scans text for first-person promises and requests from
// the other party. It is deterministic and zero-token: a sentence is returned
// only when an explicit commitment cue and a concrete deliverable are present.
func ExtractCommitments(text string, opts ExtractOptions) []Extracted {
	text = strings.TrimSpace(text)
	if text == "" || security.ClassifySensitivity(text) == security.SensitivityS0 {
		return nil
	}
	limit := opts.MaxText
	if limit <= 0 {
		limit = maxSourceChars
	}
	if len([]rune(text)) > limit {
		text = string([]rune(text)[:limit])
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	var out []Extracted
	seen := map[string]bool{}
	for _, raw := range splitSentences(text) {
		sent := strings.TrimSpace(raw)
		if len([]rune(sent)) < 6 {
			continue
		}
		if security.ClassifySensitivity(sent) == security.SensitivityS0 {
			continue
		}
		dir := ""
		conf := 0.6
		if opts.Hostile {
			dir, conf = directionForChat(sent)
		} else {
			if matchesAny(sent, theyOweRe) {
				dir = defense.DirectionTheyOwe
				conf = 0.55
			} else if matchesAny(sent, ioOweRe) {
				dir = defense.DirectionIOwe
				conf = 0.65
			}
		}
		if dir == "" {
			continue
		}
		summary := sanitizeSummary(sent)
		if summary == "" || seen[dir+"\x00"+strings.ToLower(summary)] {
			continue
		}
		seen[dir+"\x00"+strings.ToLower(summary)] = true
		out = append(out, Extracted{
			Counterparty: counterpartyFor(sent),
			Summary:      summary,
			Direction:    dir,
			ActionClass:  "commitment.accept",
			DueAt:        parseDue(sent, now),
			Confidence:   conf,
		})
		if len(out) >= maxCandidates {
			break
		}
	}
	return out
}

func matchesAny(s string, res []*regexp.Regexp) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func splitSentences(text string) []string {
	var out []string
	start := 0
	for i, r := range text {
		switch r {
		case '.', '。', '!', '！', '?', '？', '\n', ';', '；':
			if seg := strings.TrimSpace(text[start:i]); seg != "" {
				out = append(out, seg)
			}
			start = i + 1
		}
	}
	if seg := strings.TrimSpace(text[start:]); seg != "" {
		out = append(out, seg)
	}
	return out
}

// sanitizeSummary removes PII from a stored summary while keeping the promise
// readable. Email/phone numbers are replaced with local placeholders.
func sanitizeSummary(s string) string {
	s = emailRe.ReplaceAllString(s, "〈邮箱〉")
	s = phoneRe.ReplaceAllString(s, "〈电话〉")
	s = strings.Join(strings.Fields(s), " ")
	if len([]rune(s)) > 240 {
		s = string([]rune(s)[:240])
	}
	if security.ClassifySensitivity(s) == security.SensitivityS0 {
		return ""
	}
	return s
}

// chatSecondPersonOrThirdOwe matches a sentence where the OTHER party owes the
// user in a chat transcript: a third-person party (对方/他/她) or an assistant
// promise (assistant: 我会…) is a real they_owe. "你/您" is excluded here
// because in chat it addresses the assistant, which means the user owes.
var chatThirdPartyOweRe = []*regexp.Regexp{
	regexp.MustCompile(`(?:对方|他|她|老师|老板|客户)(?:会|要|答应|同意|承诺|应该).{0,40}?(?:给|向|帮|提交|发送|回复|发给|交|准备|确认|联系|处理|安排)`),
}

// assistantPromiseRe is a sentence the assistant itself promised to do
// ("我会帮你…"). In a user-authored chat turn that sentence is the user quoting
// or relaying the assistant, not a first-party obligation.
var assistantPromiseRe = regexp.MustCompile(`^(?:好的?[，,]?|没问题[，,]?)?我(?:会|将|来|可以).{0,40}?(?:帮你|给你|为你)`)

// directionForChat resolves the direction of a sentence in a user chat turn.
// Rules: an explicit assistant-addressed request ("请你…"/"麻烦你…") is the user
// asking the assistant, so it is i_owe (the user must act/confirm); a
// third-person party promise is they_owe; a first-person promise is i_owe.
func directionForChat(sent string) (string, float64) {
	if assistantPromiseRe.MatchString(strings.TrimSpace(sent)) {
		return "", 0
	}
	if matchesAny(sent, chatThirdPartyOweRe) {
		return defense.DirectionTheyOwe, 0.55
	}
	if matchesAny(sent, ioOweRe) {
		return defense.DirectionIOwe, 0.65
	}
	// "请你/麻烦你/帮我…" addressed to the assistant is still the user's own
	// commitment to follow up (the user is the one owed by nobody else).
	if strings.HasPrefix(strings.TrimSpace(sent), "请") || strings.HasPrefix(strings.TrimSpace(sent), "麻烦") || strings.HasPrefix(strings.TrimSpace(sent), "让") {
		if containsAnyAction(sent) {
			return defense.DirectionIOwe, 0.5
		}
	}
	return "", 0
}

var actionCueRe = regexp.MustCompile(`(?:回信|回复|确认|提交|发送|准备|处理|安排|审阅|看看|发给|交|准备)`)

func containsAnyAction(s string) bool { return actionCueRe.MatchString(s) }

// counterpartyFor picks a short party label from the sentence: an explicit
// name after 给/向/请/让/找, otherwise a generic placeholder.
func counterpartyFor(s string) string {
	// Prefer a named recipient right before the verb: 发给张教授 / 向王老师提交.
	if m := regexp.MustCompile(`(?:发给|向|给|找|和|与)([\p{Han}A-Za-z0-9]{1,16}?)\s*(?:发|写|交|提交|准备|确认|回复|联系|处理|安排|提供|审阅|看|回信)`).FindStringSubmatch(s); len(m) > 1 {
		if name := strings.TrimSpace(m[1]); name != "" && name != "你" && name != "我" {
			return name
		}
	}
	for _, re := range []*regexp.Regexp{
		regexp.MustCompile(`发给([\p{Han}A-Za-z0-9]{1,16})`),
		regexp.MustCompile(`(?:请教|请|让|麻烦)([\p{Han}A-Za-z0-9]{1,12}?)(?:回信|回复|确认|提交|发送|准备|处理|安排|审阅|看看)`),
		regexp.MustCompile(`(?i)\b(?:to|for|with)\s+([A-Za-z][A-Za-z .'-]{0,24}?)\s+(?:send|submit|prepare|confirm|reply|share|review|the|by)\b`),
	} {
		if m := re.FindStringSubmatch(s); len(m) > 1 {
			name := strings.TrimSpace(m[1])
			if name != "" && name != "你" && name != "我" {
				return name
			}
		}
	}
	return "对方"
}

// parseDue finds a date and optional clock in the sentence. Missing year or
// month rolls forward from now. It returns 0 when no due date is present.
func parseDue(s string, now time.Time) int64 {
	t := time.Time{}
	if m := dueDateRe.FindStringSubmatch(s); len(m) == 4 {
		y, mo, d := atoi(m[1]), atoi(m[2]), atoi(m[3])
		if y >= 2000 && mo >= 1 && mo <= 12 && d >= 1 && d <= 31 {
			t = time.Date(y, time.Month(mo), d, 0, 0, 0, 0, now.Location())
		}
	}
	if t.IsZero() {
		if m := dueCNRe.FindStringSubmatch(s); len(m) == 3 {
			mo, d := atoi(m[1]), atoi(m[2])
			if mo >= 1 && mo <= 12 && d >= 1 && d <= 31 {
				t = time.Date(now.Year(), time.Month(mo), d, 0, 0, 0, 0, now.Location())
				if t.Before(now.AddDate(0, 0, -1)) {
					t = t.AddDate(1, 0, 0)
				}
			}
		}
	}
	if !t.IsZero() {
		if m := clockRe.FindStringSubmatch(s); len(m) == 3 {
			hh, mm := atoi(m[1]), atoi(m[2])
			if hh >= 0 && hh < 24 && mm >= 0 && mm < 60 {
				t = t.Add(time.Duration(hh)*time.Hour + time.Duration(mm)*time.Minute)
			}
		}
		return t.Unix()
	}
	// Relative deadlines in the same sentence.
	low := strings.ToLower(s)
	for _, rel := range []struct {
		re  string
		dur time.Duration
	}{
		{"今天", 0}, {"今日", 0}, {"today", 0},
		{"明天", 24 * time.Hour}, {"明日", 24 * time.Hour}, {"tomorrow", 24 * time.Hour},
		{"后天", 48 * time.Hour}, {"两天内", 48 * time.Hour},
		{"本周", 5 * 24 * time.Hour}, {"this week", 5 * 24 * time.Hour},
		{"下周", 7 * 24 * time.Hour}, {"next week", 7 * 24 * time.Hour},
	} {
		if strings.Contains(low, rel.re) {
			return now.Add(rel.dur).Unix()
		}
	}
	return 0
}

func atoi(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// Source is one unit of text to scan: a conversation session or a mail
// message summary.
type Source struct {
	Kind         string // chat | imap_readonly
	Ref          string // session id or message id
	Counterparty string
	Text         string
	Tainted      bool
	Timestamp    time.Time
}

// SourcesFromSessions collects user and assistant turns from the most recent
// sessions as extraction sources.
func SourcesFromSessions(store *sessions.Store, now time.Time, maxSessions int) []Source {
	if store == nil {
		return nil
	}
	if maxSessions <= 0 {
		maxSessions = 40
	}
	list, err := store.List()
	if err != nil {
		return nil
	}
	var out []Source
	for i, sess := range list {
		if i >= maxSessions {
			break
		}
		// Only the user's own turns count: the assistant says "我会..." in
		// almost every reply, and collecting those would flood the ledger with
		// the assistant's own promises echoed back as if the user made them.
		// User turns still address the assistant as "你" in chat, so the
		// extractor treats 你 as the assistant (not a they_owe counterparty).
		var b strings.Builder
		for _, turn := range sess.Turns {
			if turn.Role != "user" {
				continue
			}
			if strings.TrimSpace(turn.Text) == "" {
				continue
			}
			b.WriteString(turn.Text)
			b.WriteString("\n")
		}
		text := strings.TrimSpace(b.String())
		if text == "" {
			continue
		}
		out = append(out, Source{
			Kind:         "chat",
			Ref:          sess.ID,
			Counterparty: firstNonEmpty(sess.Title, "对话"),
			Text:         text,
			Tainted:      false,
			Timestamp:    sess.UpdatedAt,
		})
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return b
}

// ExtractAndStore runs extraction over every source and records the results
// as proposed commitments. Re-running over the same source is idempotent.
func ExtractAndStore(ctx context.Context, db *sql.DB, ledger *defense.CommitmentLedger, sources []Source, now time.Time) ([]defense.Commitment, error) {
	if ledger == nil {
		return nil, errors.New("commitments: ledger is nil")
	}
	if len(sources) == 0 {
		return nil, ErrNoSources
	}
	var out []defense.Commitment
	for _, src := range sources {
		if src.Kind == "imap_readonly" && db != nil {
			if security.NewEgressPolicy(db, nil).PausedForSource(ctx, "imap_readonly") {
				continue
			}
		}
		cands := ExtractCommitments(src.Text, ExtractOptions{Now: now, Hostile: src.Kind == "chat"})
		for _, cand := range cands {
			cp := cand.Counterparty
			if strings.TrimSpace(src.Counterparty) != "" && (cp == "对方" || cp == "") {
				cp = sanitizeSummary(src.Counterparty)
			}
			rec, err := ledger.RecordExtracted(ctx, defense.Commitment{
				Counterparty: cp,
				Summary:      cand.Summary,
				ActionClass:  cand.ActionClass,
				Direction:    cand.Direction,
				SourceKind:   src.Kind,
				SourceRef:    src.Ref,
				EvidenceRef:  src.Ref,
				Confidence:   cand.Confidence,
				DueAt:        cand.DueAt,
			})
			if err != nil {
				return out, err
			}
			out = append(out, rec)
		}
	}
	return out, nil
}

// FollowupPlan is one local follow-up draft for an overdue/waiting commitment.
type FollowupPlan struct {
	Commitment defense.Commitment
	Draft      string
}

// DraftFollowups marks overdue commitments and produces local draft text for
// overdue or long-waiting commitments. It never sends anything and never
// touches mail; the draft is written into the local journal path returned by
// the caller.
func DraftFollowups(ctx context.Context, db *sql.DB, ledger *defense.CommitmentLedger, now time.Time, translate ...DraftTranslator) ([]FollowupPlan, error) {
	var tr DraftTranslator
	if len(translate) > 0 {
		tr = translate[0]
	}
	if ledger == nil {
		return nil, errors.New("commitments: ledger is nil")
	}
	if now.IsZero() {
		now = time.Now()
	}
	_, err := ledger.MarkOverdue(ctx, now.Unix())
	if err != nil {
		return nil, err
	}
	due, err := ledger.ListDueFollowups(ctx, now.Unix(), 10)
	if err != nil {
		return nil, err
	}
	var out []FollowupPlan
	for _, c := range due {
		draft := draftText(c, now, tr)
		out = append(out, FollowupPlan{Commitment: c, Draft: draft})
		if err := ledger.RecordFollowup(ctx, c.CommitmentID, now.Unix()); err != nil {
			return out, err
		}
	}
	return out, nil
}

// DraftTranslator turns one i18n key plus substitution pairs into text. The
// daemon wires it to i18n.Tf over the configured locale; nil falls back to a
// locale-neutral shape (used in unit tests and headless helpers).
type DraftTranslator func(key string, pairs ...string) string

// draftText renders one follow-up line with a real trailing newline (the old
// template emitted a literal backslash-n through a double escape). The prose
// comes from the caller's translator so all five locales are honoured, not a
// hard-coded Chinese sentence.
func draftText(c defense.Commitment, now time.Time, translate DraftTranslator) string {
	due := ""
	if c.DueAt > 0 {
		due = time.Unix(c.DueAt, 0).Format("2006-01-02 15:04")
	}
	waiting := c.Status == defense.CommitmentStatusWaitingOther || c.Direction == defense.DirectionTheyOwe
	key := "commitments.followup.overdueLine"
	if waiting {
		key = "commitments.followup.waitingLine"
	}
	if translate == nil {
		if waiting {
			return "Follow-up: " + c.Counterparty + " - waiting for reply on \"" + c.Summary + "\"" + dueClause(due) + "\n"
		}
		return "Follow-up: " + c.Counterparty + " - overdue \"" + c.Summary + "\"" + dueClause(due) + "\n"
	}
	return translate(key, "counterparty", c.Counterparty, "summary", c.Summary, "due", due) + "\n"
}

func dueClause(due string) string {
	if strings.TrimSpace(due) == "" {
		return ""
	}
	return " (was due " + due + ")"
}

// WriteDraftFile appends one followup draft to the local journal day file
// under root/daily/<day>.md. It never sends or touches external services.
func WriteDraftFile(ctx context.Context, root string, plan FollowupPlan, now time.Time) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", nil
	}
	day := now.Format("2006-01-02")
	js := memory.NewJournalStore(root)
	body := strings.TrimSpace(plan.Draft)
	if body == "" {
		return "", nil
	}
	return js.WriteDaily(ctx, day, body)
}

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// SortedSources is a deterministic ordering helper for callers/tests.
func SortedSources(in []Source) []Source {
	out := append([]Source(nil), in...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Ref < out[j].Ref
	})
	return out
}

var _ = sha256Hex
