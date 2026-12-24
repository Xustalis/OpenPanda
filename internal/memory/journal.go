// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/util"
)

// JournalRetentionPolicies are the supported daily-file retention strategies
// once a month has been distilled into a monthly journal.
var JournalRetentionPolicies = []string{"compress", "prune", "keep"}

// JournalEntry represents one daily, monthly, or yearly journal markdown file.
type JournalEntry struct {
	Granularity string `json:"granularity"` // daily | monthly | yearly
	PeriodKey   string `json:"period_key"`  // YYYY-MM-DD | YYYY-MM | YYYY
	Path        string `json:"path"`
	Content     string `json:"content"`
	ModTime     int64  `json:"mod_time"`
}

// JournalStore persists a node's independent first-person journal under
// data/journal/ (outside Open Vault so individual journals never P2P-replicate).
type JournalStore struct {
	root      string
	retention string
	completer PromptCompleter
	now       func() time.Time
}

// NewJournalStore creates a local journal store rooted at root (e.g. data/journal).
func NewJournalStore(root string) *JournalStore {
	if strings.TrimSpace(root) == "" {
		root = filepath.Join("data", "journal")
	}
	return &JournalStore{
		root:      filepath.Clean(root),
		retention: "compress",
		now:       time.Now,
	}
}

// WithRetention sets the post-rollup daily retention policy (compress|prune|keep).
func (j *JournalStore) WithRetention(policy string) *JournalStore {
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "compress", "prune", "keep":
		j.retention = strings.ToLower(strings.TrimSpace(policy))
	}
	return j
}

// WithCompleter configures the consolidator/background model used to compose or
// roll up journals. When nil, deterministic local summarization is used.
func (j *JournalStore) WithCompleter(c PromptCompleter) *JournalStore {
	j.completer = c
	return j
}

// Root returns the filesystem root of the local journal store.
func (j *JournalStore) Root() string {
	return j.root
}

// Retention returns the active post-rollup daily retention policy.
func (j *JournalStore) Retention() string {
	return j.retention
}

// WriteDaily atomically writes a daily journal entry to <root>/daily/<day>.md.
func (j *JournalStore) WriteDaily(_ context.Context, day string, body string) (string, error) {
	day = strings.TrimSpace(day)
	if day == "" || strings.ContainsAny(day, `/\`) || strings.Contains(day, "..") {
		return "", fmt.Errorf("memory/journal: invalid day %q", day)
	}
	if strings.TrimSpace(body) == "" {
		return "", errors.New("memory/journal: daily body must not be empty")
	}
	dir := filepath.Join(j.root, "daily")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	target := filepath.Join(dir, day+".md")
	if err := util.WriteFileAtomic(target, []byte(body), 0o600); err != nil {
		return "", err
	}
	return target, nil
}

func validateJournalKey(granularity, periodKey string) (string, string, error) {
	gran := strings.ToLower(strings.TrimSpace(granularity))
	switch gran {
	case "daily", "monthly", "yearly":
	default:
		return "", "", fmt.Errorf("memory/journal: invalid granularity %q", granularity)
	}
	key := strings.TrimSpace(periodKey)
	if key == "" || strings.ContainsAny(key, `/\`) || strings.Contains(key, "..") {
		return "", "", fmt.Errorf("memory/journal: invalid period key %q", periodKey)
	}
	return gran, key, nil
}

// UpdateEntry overwrites an existing local journal entry on the user's audit
// panel so biased or mistaken observations are corrected before the next dream
// consolidation sweep reads them.
func (j *JournalStore) UpdateEntry(granularity, periodKey, body string) error {
	gran, key, err := validateJournalKey(granularity, periodKey)
	if err != nil {
		return err
	}
	if strings.TrimSpace(body) == "" {
		return errors.New("memory/journal: journal body must not be empty")
	}
	dir := filepath.Join(j.root, gran)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	target := filepath.Join(dir, key+".md")
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return util.WriteFileAtomic(target, []byte(body), 0o600)
}

// DeleteEntry removes a journal entry from disk so deleted observations never
// feed subsequent dream consolidation or recall.
func (j *JournalStore) DeleteEntry(granularity, periodKey string) error {
	gran, key, err := validateJournalKey(granularity, periodKey)
	if err != nil {
		return err
	}
	target := filepath.Join(j.root, gran, key+".md")
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// RollUpCompletedBefore rolls up any completed months strictly prior to
// now's YYYY-MM and any completed years strictly prior to now's YYYY, leaving
// the in-progress current month and year untouched.
func (j *JournalStore) RollUpCompletedBefore(ctx context.Context, now time.Time) (rolledMonths int, rolledYears int, err error) {
	curMonth := now.Format("2006-01")
	if dailies, lerr := j.List("daily"); lerr == nil && len(dailies) > 0 {
		months := map[string]bool{}
		var monthKeys []string
		for _, d := range dailies {
			if len(d.PeriodKey) < 7 {
				continue
			}
			mk := d.PeriodKey[:7]
			if mk >= curMonth || months[mk] {
				continue
			}
			months[mk] = true
			monthKeys = append(monthKeys, mk)
		}
		sort.Strings(monthKeys)
		for _, mk := range monthKeys {
			monthTarget := filepath.Join(j.root, "monthly", mk+".md")
			if _, serr := os.Stat(monthTarget); serr == nil {
				continue
			}
			if _, rerr := j.rollUpMonthFor(ctx, mk, dailies); rerr != nil {
				return rolledMonths, rolledYears, rerr
			}
			rolledMonths++
		}
	}

	curYear := now.Format("2006")
	if monthlies, lerr := j.List("monthly"); lerr == nil && len(monthlies) > 0 {
		years := map[string]bool{}
		var yearKeys []string
		for _, m := range monthlies {
			if len(m.PeriodKey) < 4 {
				continue
			}
			yk := m.PeriodKey[:4]
			if yk >= curYear || years[yk] {
				continue
			}
			years[yk] = true
			yearKeys = append(yearKeys, yk)
		}
		sort.Strings(yearKeys)
		for _, yk := range yearKeys {
			yearTarget := filepath.Join(j.root, "yearly", yk+".md")
			if _, serr := os.Stat(yearTarget); serr == nil {
				continue
			}
			if _, rerr := j.rollUpYearFor(ctx, yk, monthlies); rerr != nil {
				return rolledMonths, rolledYears, rerr
			}
			rolledYears++
		}
	}
	return rolledMonths, rolledYears, nil
}

// RollUp distills daily journals into a monthly journal (period="month") or
// monthly journals into a yearly journal (period="year").
func (j *JournalStore) RollUp(ctx context.Context, period string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(period)) {
	case "month":
		return j.rollUpMonth(ctx)
	case "year":
		return j.rollUpYear(ctx)
	default:
		return "", fmt.Errorf("memory/journal: unknown rollup period %q (want month or year)", period)
	}
}

func (j *JournalStore) rollUpMonth(ctx context.Context) (string, error) {
	dailies, err := j.List("daily")
	if err != nil {
		return "", err
	}
	if len(dailies) == 0 {
		return "", errors.New("memory/journal: no daily entries to roll up")
	}
	// List is newest-first; the oldest month goes first and stays idempotent
	// once rolled up. Multi-month catch-up uses RollUpCompletedBefore.
	monthKey := dailies[len(dailies)-1].PeriodKey
	if len(monthKey) >= 7 {
		monthKey = monthKey[:7]
	}
	return j.rollUpMonthFor(ctx, monthKey, dailies)
}

func (j *JournalStore) rollUpMonthFor(ctx context.Context, monthKey string, dailies []JournalEntry) (string, error) {
	dir := filepath.Join(j.root, "monthly")
	target := filepath.Join(dir, monthKey+".md")
	if _, err := os.Stat(target); err == nil {
		return target, nil
	}
	var matching []JournalEntry
	for _, d := range dailies {
		if strings.HasPrefix(d.PeriodKey, monthKey) {
			matching = append(matching, d)
		}
	}
	sort.Slice(matching, func(i, k int) bool { return matching[i].PeriodKey < matching[k].PeriodKey })

	distilled := j.distillEntries(ctx, "monthly", monthKey, matching)

	// Archive before publishing the monthly file, and drop the dailies only
	// after it landed: a failure at any step leaves the days readable.
	if j.retention == "compress" {
		if err := j.compressEntries(monthKey, matching); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := util.WriteFileAtomic(target, []byte(distilled), 0o600); err != nil {
		return "", err
	}
	if j.retention == "compress" || j.retention == "prune" {
		for _, m := range matching {
			_ = os.Remove(m.Path)
		}
	}
	return target, nil
}

func (j *JournalStore) rollUpYear(ctx context.Context) (string, error) {
	monthlies, err := j.List("monthly")
	if err != nil {
		return "", err
	}
	if len(monthlies) == 0 {
		return "", errors.New("memory/journal: no monthly entries to roll up")
	}
	yearKey := monthlies[len(monthlies)-1].PeriodKey
	if len(yearKey) >= 4 {
		yearKey = yearKey[:4]
	}
	return j.rollUpYearFor(ctx, yearKey, monthlies)
}

func (j *JournalStore) rollUpYearFor(ctx context.Context, yearKey string, monthlies []JournalEntry) (string, error) {
	dir := filepath.Join(j.root, "yearly")
	target := filepath.Join(dir, yearKey+".md")
	if _, err := os.Stat(target); err == nil {
		return target, nil
	}
	var matching []JournalEntry
	for _, m := range monthlies {
		if strings.HasPrefix(m.PeriodKey, yearKey) {
			matching = append(matching, m)
		}
	}
	sort.Slice(matching, func(i, k int) bool { return matching[i].PeriodKey < matching[k].PeriodKey })

	distilled := j.distillEntries(ctx, "yearly", yearKey, matching)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := util.WriteFileAtomic(target, []byte(distilled), 0o600); err != nil {
		return "", err
	}
	return target, nil
}

// distillEntryLine reduces one entry to the line a roll-up carries. A daily
// entry is one long first-person paragraph, so the first line alone would
// copy the whole entry into the monthly file and defeat the point of rolling
// up; the first sentence is what a month is made of.
func distillEntryLine(content string) string {
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
		if idx := strings.Index(trimmed, "。"); idx >= 0 && idx > 0 {
			return trimmed[:idx+len("。")]
		}
		runes := []rune(trimmed)
		if len(runes) > 80 {
			return string(runes[:80]) + "…"
		}
		return trimmed
	}
	return ""
}

func (j *JournalStore) distillEntries(ctx context.Context, kind, periodKey string, entries []JournalEntry) string {
	var raw strings.Builder
	fmt.Fprintf(&raw, "# %s (%s)\n\n", periodKey, kind)
	for _, e := range entries {
		fmt.Fprintf(&raw, "- %s: %s\n", e.PeriodKey, distillEntryLine(e.Content))
	}
	if j.completer != nil {
		ctx = security.WithEgressSourceIfAbsent(ctx, security.EgressSource{Kind: "dream", ID: "journal_rollup"})
		if out, err := j.completer.Complete(ctx, "Distill these first-person journal entries concisely.", raw.String()); err == nil && strings.TrimSpace(out) != "" {
			return strings.TrimSpace(out) + "\n"
		}
	}
	return raw.String()
}

// compressEntries appends entries to the month's archive. A month can be
// archived more than once — a retry after a failed monthly write, or days
// written after an earlier roll-up — so the archive already on disk is carried
// forward instead of being truncated away.
func (j *JournalStore) compressEntries(monthKey string, entries []JournalEntry) error {
	archDir := filepath.Join(j.root, "archive")
	if err := os.MkdirAll(archDir, 0o700); err != nil {
		return err
	}
	archPath := filepath.Join(archDir, monthKey+".tar.gz")
	existing, err := readArchiveEntries(archPath)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(existing))
	for _, e := range existing {
		seen[e.PeriodKey] = true
	}
	all := existing
	for _, e := range entries {
		if !seen[e.PeriodKey] {
			all = append(all, e)
		}
	}

	tmpPath := archPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, e := range all {
		data := []byte(e.Content)
		hdr := &tar.Header{
			Name:    e.PeriodKey + ".md",
			Mode:    0o600,
			Size:    int64(len(data)),
			ModTime: time.Unix(e.ModTime, 0).UTC(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			_ = os.Remove(tmpPath)
			return err
		}
		if _, err := tw.Write(data); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			_ = os.Remove(tmpPath)
			return err
		}
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := gz.Close(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, archPath)
}

// readArchiveEntries reads back a month archive. A missing archive is not an
// error — it is the first roll-up for that month.
func readArchiveEntries(path string) ([]JournalEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var out []JournalEntry
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		out = append(out, JournalEntry{
			Granularity: "daily",
			PeriodKey:   strings.TrimSuffix(hdr.Name, ".md"),
			Content:     string(data),
			ModTime:     hdr.ModTime.UTC().Unix(),
		})
	}
	return out, nil
}

// List returns all journal entries for granularity (daily|monthly|yearly),
// sorted newest first.
func (j *JournalStore) List(granularity string) ([]JournalEntry, error) {
	granularity = strings.ToLower(strings.TrimSpace(granularity))
	switch granularity {
	case "daily", "monthly", "yearly":
	default:
		return nil, fmt.Errorf("memory/journal: invalid granularity %q", granularity)
	}
	dir := filepath.Join(j.root, granularity)
	items, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []JournalEntry
	for _, item := range items {
		if item.IsDir() || !strings.HasSuffix(item.Name(), ".md") {
			continue
		}
		p := filepath.Join(dir, item.Name())
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			continue
		}
		fi, _ := item.Info()
		var mod int64
		if fi != nil {
			mod = fi.ModTime().UTC().Unix()
		}
		out = append(out, JournalEntry{
			Granularity: granularity,
			PeriodKey:   strings.TrimSuffix(item.Name(), ".md"),
			Path:        p,
			Content:     string(raw),
			ModTime:     mod,
		})
	}
	sort.Slice(out, func(i, k int) bool { return out[i].PeriodKey > out[k].PeriodKey })
	return out, nil
}

// ErrExternalOriginPromotion is returned when an external/untrusted roaming
// observation attempts to promote into the curated memory tier.
var ErrExternalOriginPromotion = errors.New("external_origin: external roaming entries cannot promote to curated memory")

// JournalInput is one daily highlight or security interception fed into ComposeDaily.
type JournalInput struct {
	Kind                string      `json:"kind"`
	Summary             string      `json:"summary"`
	SecurityIntercepted bool        `json:"security_intercepted,omitempty"`
	Origin              OriginClass `json:"origin,omitempty"`
}

// ComposeDaily builds a first-person daily journal recording companionship
// highlights, roaming observations, and any security interceptions, then
// writes it to data/journal/daily/<day>.md. With a completer attached the
// model is asked for 200-400 characters; without one the entry states only
// what actually happened.
func (j *JournalStore) ComposeDaily(ctx context.Context, day string, events []JournalInput) (string, error) {
	if len(events) == 0 {
		return "", errors.New("memory/journal: no events to compose daily journal")
	}
	var highlights []string
	var interceptions []string
	for _, ev := range events {
		s := strings.TrimSpace(ev.Summary)
		if s == "" {
			continue
		}
		if ev.SecurityIntercepted {
			interceptions = append(interceptions, s)
		} else {
			highlights = append(highlights, s)
		}
	}

	var body string
	if j.completer != nil {
		var prompt strings.Builder
		fmt.Fprintf(&prompt, "日期：%s\n请以第一人称（“我”）写一篇 200-400 字的今日日记。\n", day)
		for _, h := range highlights {
			fmt.Fprintf(&prompt, "- 经历：%s\n", h)
		}
		for _, ic := range interceptions {
			fmt.Fprintf(&prompt, "- 安全拦截：%s\n", ic)
		}
		ctx = security.WithEgressSourceIfAbsent(ctx, security.EgressSource{Kind: "journal", ID: day})
		if out, err := j.completer.Complete(ctx, "Write a concise first-person daily journal (200-400 characters).", prompt.String()); err == nil && strings.TrimSpace(out) != "" {
			body = strings.TrimSpace(out)
		}
	}
	if body == "" {
		// The deterministic fallback records only what happened. A diary the
		// user reads as an audit panel must not be padded to a word count with
		// things that did not happen, and a day with nothing to report is
		// written as a short entry rather than a long invented one.
		var sb strings.Builder
		if len(highlights) == 0 && len(interceptions) == 0 {
			fmt.Fprintf(&sb, "%s：今天没有值得记下的事，我安静地陪着你。", day)
		} else {
			fmt.Fprintf(&sb, "%s，我陪在用户身边，留意到这些：", day)
			for _, h := range highlights {
				fmt.Fprintf(&sb, "%s。", h)
			}
			if len(interceptions) > 0 {
				fmt.Fprintf(&sb, "安全与隔离记录：我拦截并隔离了 %d 项高风险或不可信动作（%s），没有让外部内容越权写入长期记忆。",
					len(interceptions), strings.Join(interceptions, "；"))
			}
		}
		body = sb.String()
	}
	if _, err := j.WriteDaily(ctx, day, body+"\n"); err != nil {
		return "", err
	}
	return body, nil
}

// Promote promotes an entry into the active curated tier. External and
// system-origin content is refused so roaming notes and runtime instruction
// never pollute USER.md. The entry's `asserted` flag is left exactly as it
// was: promoting a journal observation does not turn it into something the
// user stated, and claiming otherwise would let the promotion gate trust it.
// JournalPromoteEventKind is the memory_events kind a promotion leaves behind.
// It is what makes "已晋升长期记忆（可撤回）" an exact list instead of "every
// active memory" — and it is the audit trail for a promotion the user may
// later withdraw.
const JournalPromoteEventKind = "journal.promote"

func (j *JournalStore) Promote(ctx context.Context, st *LongTermStore, entryID string) error {
	if st == nil {
		return errors.New("memory/journal: nil LongTermStore")
	}
	e, err := st.GetEntry(ctx, entryID)
	if err != nil {
		return err
	}
	switch OriginClass(strings.ToLower(strings.TrimSpace(e.OriginClass))) {
	case OriginUntrusted, OriginSystem:
		return ErrExternalOriginPromotion
	case "external", "roam":
		return ErrExternalOriginPromotion
	}
	id := strings.TrimSpace(entryID)
	now := j.now().UTC().Unix()
	if _, err := st.db.ExecContext(ctx,
		`UPDATE memory_entries SET status = ?, updated_at = ? WHERE entry_id = ?`,
		EntryStatusActive, now, id); err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{"entry_id": id, "at": now})
	if err != nil {
		return err
	}
	_, err = st.AppendEvent(ctx, JournalPromoteEventKind, "personal", "user_confirmed", string(payload))
	return err
}

// PromotedEntries lists the entries this journal promoted that are still
// active, newest promotion first. Withdrawn or deleted entries drop out, so
// the journal page's "已晋升长期记忆（可撤回）" shows exactly what can still be
// withdrawn.
func (j *JournalStore) PromotedEntries(ctx context.Context, st *LongTermStore, limit int) ([]Entry, error) {
	if st == nil {
		return nil, errors.New("memory/journal: nil LongTermStore")
	}
	if limit <= 0 {
		limit = 30
	}
	rows, err := st.db.QueryContext(ctx,
		`SELECT payload_json FROM memory_events WHERE kind = ? ORDER BY seq DESC LIMIT ?`,
		JournalPromoteEventKind, limit*4)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]bool)
	var ids []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var p struct {
			EntryID string `json:"entry_id"`
		}
		if json.Unmarshal([]byte(raw), &p) != nil || strings.TrimSpace(p.EntryID) == "" {
			continue
		}
		if seen[p.EntryID] {
			continue
		}
		seen[p.EntryID] = true
		ids = append(ids, p.EntryID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(ids))
	for _, id := range ids {
		if len(out) >= limit {
			break
		}
		e, err := st.GetEntry(ctx, id)
		if err != nil || e.Status != EntryStatusActive {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// RevokePromotion withdraws a previously promoted entry from active curated
// memory. The `asserted` flag is left alone for the same reason Promote leaves
// it: a withdrawal is not a retraction of something the user said.
func (j *JournalStore) RevokePromotion(ctx context.Context, st *LongTermStore, entryID string) error {
	return j.RevokePromotionWithVault(ctx, st, nil, entryID)
}

// RevokePromotionWithVault withdraws a previously promoted entry from SQLite,
// FTS, vectors (including trigger vector), and the backing Vault file so
// subsequent SyncEntriesFromVault sweeps cannot resurrect it.
func (j *JournalStore) RevokePromotionWithVault(ctx context.Context, st *LongTermStore, vault *Vault, entryID string) error {
	if st == nil {
		return errors.New("memory/journal: nil LongTermStore")
	}
	now := j.now().UTC().Unix()
	id := strings.TrimSpace(entryID)
	entry, _ := st.GetEntry(ctx, id)
	if _, err := st.db.ExecContext(ctx,
		`UPDATE memory_entries SET status = ?, valid_to = ?, updated_at = ? WHERE entry_id = ?`,
		EntryStatusSuperseded, now, now, id); err != nil {
		return err
	}
	_, _ = st.db.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, id)
	_, _ = st.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id IN (?, ?)`, id, triggerVectorDocID(id))
	if vault != nil && entry.EntryID != "" {
		RemoveEntryFromVault(vault, entry)
	}
	return nil
}

// FormatDreamJournalInput renders recent local journal entries as high-SNR
// context for dream consolidation.
func FormatDreamJournalInput(entries []JournalEntry) string {
	var sb strings.Builder
	for _, e := range entries {
		body := strings.TrimSpace(e.Content)
		if body == "" {
			continue
		}
		fmt.Fprintf(&sb, "## %s (%s)\n%s\n\n", e.PeriodKey, e.Granularity, body)
	}
	return sb.String()
}

// RecentDreamEntries collects up to maxDaily recent daily entries and
// maxMonthly recent monthly entries for Dream Consolidation context.
func (j *JournalStore) RecentDreamEntries(maxDaily, maxMonthly int) []JournalEntry {
	if j == nil {
		return nil
	}
	var out []JournalEntry
	if maxDaily > 0 {
		if dailies, err := j.List("daily"); err == nil {
			if len(dailies) > maxDaily {
				dailies = dailies[:maxDaily]
			}
			out = append(out, dailies...)
		}
	}
	if maxMonthly > 0 {
		if monthlies, err := j.List("monthly"); err == nil {
			if len(monthlies) > maxMonthly {
				monthlies = monthlies[:maxMonthly]
			}
			out = append(out, monthlies...)
		}
	}
	return out
}

// SearchArchive searches local journals for long-horizon recall, strictly
// prioritizing yearly -> monthly -> daily summaries.
func (j *JournalStore) SearchArchive(query string, limit int) []JournalEntry {
	if j == nil {
		return nil
	}
	if limit <= 0 {
		limit = 3
	}
	qTokens := bigramTokenSet(query)
	rawLower := strings.ToLower(strings.TrimSpace(query))
	if len(qTokens) == 0 && rawLower == "" {
		return nil
	}

	var hits []JournalEntry
	for _, gran := range []string{"yearly", "monthly", "daily"} {
		entries, err := j.List(gran)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if journalMatchesQuery(e, rawLower, qTokens) {
				hits = append(hits, e)
				if len(hits) >= limit {
					return hits
				}
			}
		}
	}
	return hits
}

func journalMatchesQuery(e JournalEntry, rawLower string, qTokens map[string]struct{}) bool {
	hay := strings.ToLower(e.PeriodKey + "\n" + e.Content)
	if rawLower != "" && len([]rune(rawLower)) >= 2 && strings.Contains(hay, rawLower) {
		return true
	}
	if len(qTokens) == 0 {
		return false
	}
	eTokens := bigramTokenSet(hay)
	matched := 0
	for tok := range qTokens {
		if _, ok := eTokens[tok]; ok {
			matched++
		}
	}
	return matched > 0
}
