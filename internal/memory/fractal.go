// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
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

// FractalReport summarizes one fractal compaction run across day/week/month/year tiers.
type FractalReport struct {
	DailyBuilt    int `json:"daily_built"`
	WeeklyBuilt   int `json:"weekly_built"`
	MonthlyBuilt  int `json:"monthly_built"`
	YearlyBuilt   int `json:"yearly_built"`
	ArchivedFiles int `json:"archived_files"`
}

// FractalCompactor implements the 10-year lossless fractal memory pyramid:
// immutable memory_events -> daily -> weekly -> monthly -> yearly chronicles.
// Every summary is a rebuildable derived artifact carrying source_event_ids and
// generator_model, while old daily Markdown files (>30d) are gzip-archived
// rather than deleted.
type FractalCompactor struct {
	db        *sql.DB
	store     *LongTermStore
	vault     *Vault
	completer PromptCompleter
	modelTag  string
	now       func() time.Time
}

// NewFractalCompactor builds a fractal compactor over SQLite and the local Vault.
// completer may be nil for zero-token deterministic timeline compaction.
func NewFractalCompactor(db *sql.DB, vault *Vault, completer PromptCompleter, modelTag string) *FractalCompactor {
	if strings.TrimSpace(modelTag) == "" {
		if completer != nil {
			modelTag = "llm"
		} else {
			modelTag = "deterministic"
		}
	}
	return &FractalCompactor{
		db:        db,
		store:     NewLongTermStore(db),
		vault:     vault,
		completer: completer,
		modelTag:  modelTag,
		now:       time.Now,
	}
}

// Compact executes one full fractal compaction sweep:
//  1. Past days with immutable memory_events -> daily episode + vault file.
//  2. Completed ISO weeks with daily episodes -> weekly chronicle.
//  3. Completed months with weekly/daily episodes -> monthly chronicle.
//  4. Completed years with monthly episodes -> yearly chronicle.
//  5. Raw daily vault files older than 30 days -> gzip archive (never deleted).
func (f *FractalCompactor) Compact(ctx context.Context) (FractalReport, error) {
	if f == nil || f.db == nil {
		return FractalReport{}, nil
	}
	if f.vault != nil {
		if err := f.vault.EnsureScaffold(); err != nil {
			return FractalReport{}, err
		}
	}
	now := f.now().UTC()
	var rep FractalReport

	n, err := f.compactDailyFromEvents(ctx, now)
	if err != nil {
		return rep, err
	}
	rep.DailyBuilt = n

	n, err = f.compactTier(ctx, "daily", "weekly", func(periodKey string) (string, bool) {
		t, err := time.Parse("2006-01-02", periodKey)
		if err != nil {
			return "", false
		}
		y, w := t.ISOWeek()
		curY, curW := now.ISOWeek()
		if y > curY || (y == curY && w >= curW) {
			return "", false
		}
		return fmt.Sprintf("%04d-W%02d", y, w), true
	})
	if err != nil {
		return rep, err
	}
	rep.WeeklyBuilt = n

	n, err = f.compactTier(ctx, "weekly", "monthly", func(periodKey string) (string, bool) {
		t, ok := parseISOWeekStart(periodKey)
		if !ok {
			return "", false
		}
		monthKey := t.Format("2006-01")
		if monthKey >= now.Format("2006-01") {
			return "", false
		}
		return monthKey, true
	})
	if err != nil {
		return rep, err
	}
	rep.MonthlyBuilt = n

	n, err = f.compactTier(ctx, "monthly", "yearly", func(periodKey string) (string, bool) {
		if len(periodKey) < 4 {
			return "", false
		}
		yearKey := periodKey[:4]
		if yearKey >= now.Format("2006") {
			return "", false
		}
		return yearKey, true
	})
	if err != nil {
		return rep, err
	}
	rep.YearlyBuilt = n

	if f.vault != nil {
		archived, err := f.archiveOldDailyFiles(now, 30)
		if err != nil {
			return rep, err
		}
		rep.ArchivedFiles = archived
	}
	return rep, nil
}

func validateFractalPeriodKey(granularity, periodKey string) error {
	switch granularity {
	case "daily":
		if _, err := time.Parse("2006-01-02", periodKey); err != nil || len(periodKey) != len("2006-01-02") {
			return fmt.Errorf("memory/fractal: invalid daily period key %q", periodKey)
		}
	case "weekly":
		if t, ok := parseISOWeekStart(periodKey); !ok {
			return fmt.Errorf("memory/fractal: invalid weekly period key %q", periodKey)
		} else {
			y, w := t.ISOWeek()
			if periodKey != fmt.Sprintf("%04d-W%02d", y, w) {
				return fmt.Errorf("memory/fractal: invalid weekly period key %q", periodKey)
			}
		}
	case "monthly":
		if _, err := time.Parse("2006-01", periodKey); err != nil || len(periodKey) != len("2006-01") {
			return fmt.Errorf("memory/fractal: invalid monthly period key %q", periodKey)
		}
	case "yearly":
		if _, err := time.Parse("2006", periodKey); err != nil || len(periodKey) != len("2006") {
			return fmt.Errorf("memory/fractal: invalid yearly period key %q", periodKey)
		}
	default:
		return fmt.Errorf("memory/fractal: unsupported granularity %q", granularity)
	}
	return nil
}

// RebuildPeriod regenerates a derived daily/weekly/monthly/yearly episode from its
// lower-tier sources (e.g. after upgrading to a stronger LLM or after true event
// deletion cascade ), preventing multi-year telephone-game drift or lingering data.
func (f *FractalCompactor) RebuildPeriod(ctx context.Context, granularity, periodKey string) (Episode, error) {
	if err := validateFractalPeriodKey(granularity, periodKey); err != nil {
		return Episode{}, err
	}
	if granularity == "daily" {
		dayStart, err := time.Parse("2006-01-02", periodKey)
		if err != nil {
			return Episode{}, err
		}
		dayEnd := dayStart.AddDate(0, 0, 1)
		rows, err := f.db.QueryContext(ctx,
			`SELECT event_id, kind, scope, payload_json, created_at
			 FROM memory_events
			 WHERE deleted_at = 0 AND visibility != 'private' AND created_at >= ? AND created_at < ?
			 ORDER BY created_at ASC`,
			dayStart.UTC().Unix(), dayEnd.UTC().Unix(),
		)
		if err != nil {
			return Episode{}, err
		}
		defer rows.Close()
		var ids, lines []string
		for rows.Next() {
			var id, kind, scope, payload string
			var ts int64
			if err := rows.Scan(&id, &kind, &scope, &payload, &ts); err != nil {
				return Episode{}, err
			}
			ids = append(ids, id)
			lines = append(lines, formatEventSnippet(kind, scope, payload))
		}
		if err := rows.Err(); err != nil {
			return Episode{}, err
		}
		if len(lines) == 0 {
			tx, err := f.db.BeginTx(ctx, nil)
			if err != nil {
				return Episode{}, err
			}
			defer tx.Rollback()
			if err := deleteEpisodesForPeriodTx(ctx, tx, "daily", periodKey); err != nil {
				return Episode{}, err
			}
			return Episode{}, tx.Commit()
		}
		return f.replacePeriodEpisode(ctx, "daily", periodKey, ids, lines)
	}

	childGran := ""
	switch granularity {
	case "weekly":
		childGran = "daily"
	case "monthly":
		childGran = "weekly"
	case "yearly":
		childGran = "monthly"
	default:
		return Episode{}, fmt.Errorf("memory/fractal: unsupported rebuild granularity %q", granularity)
	}
	rows, err := f.db.QueryContext(ctx,
		`SELECT episode_id, period_key, summary FROM memory_episodes WHERE granularity = ? AND visibility != 'private' ORDER BY period_key ASC`,
		childGran,
	)
	if err != nil {
		return Episode{}, err
	}
	defer rows.Close()

	var sourceIDs []string
	var parts []string
	for rows.Next() {
		var id, pk, summary string
		if err := rows.Scan(&id, &pk, &summary); err != nil {
			return Episode{}, err
		}
		if matchesParentPeriod(childGran, pk, granularity, periodKey) {
			sourceIDs = append(sourceIDs, id)
			parts = append(parts, fmt.Sprintf("[%s] %s", pk, strings.TrimSpace(summary)))
		}
	}
	if err := rows.Err(); err != nil {
		return Episode{}, err
	}
	if len(parts) == 0 {
		return Episode{}, fmt.Errorf("memory/fractal: no %s sources found for %s %s", childGran, granularity, periodKey)
	}
	return f.replacePeriodEpisode(ctx, granularity, periodKey, sourceIDs, parts)
}

func deleteEpisodesForPeriodTx(ctx context.Context, tx *sql.Tx, granularity, periodKey string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id IN (SELECT episode_id FROM memory_episodes WHERE granularity = ? AND period_key = ?)`, granularity, periodKey); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id IN (SELECT episode_id FROM memory_episodes WHERE granularity = ? AND period_key = ?)`, granularity, periodKey); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_episodes WHERE granularity = ? AND period_key = ?`, granularity, periodKey); err != nil {
		return err
	}
	return nil
}

func (f *FractalCompactor) replacePeriodEpisode(ctx context.Context, granularity, periodKey string, sourceIDs, parts []string) (Episode, error) {
	ep, vaultPath, doc, err := f.prepareEpisode(ctx, granularity, periodKey, sourceIDs, parts)
	if err != nil {
		return Episode{}, err
	}
	if security.ClassifySensitivity(ep.Summary) == security.SensitivityS0 {
		return Episode{}, security.ErrS0Blocked
	}
	epVec := f.store.precomputeEpisodeVec(ctx, ep)
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		return Episode{}, err
	}
	defer tx.Rollback()
	if err := deleteEpisodesForPeriodTx(ctx, tx, granularity, periodKey); err != nil {
		return Episode{}, err
	}
	ep, err = f.store.recordEpisodeTx(ctx, tx, ep, epVec)
	if err != nil {
		return Episode{}, err
	}
	if vaultPath != "" {
		if err := os.MkdirAll(filepath.Dir(vaultPath), 0o700); err != nil {
			return Episode{}, err
		}
		if !isRealPathConfined(vaultPath, f.vault.Root()) {
			return Episode{}, fmt.Errorf("memory/fractal: episode path escapes vault root")
		}
		if err := util.WriteFileAtomic(vaultPath, []byte(doc), 0o600); err != nil {
			return Episode{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Episode{}, err
	}
	return ep, nil
}

func (f *FractalCompactor) compactDailyFromEvents(ctx context.Context, now time.Time) (int, error) {
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	rows, err := f.db.QueryContext(ctx,
		`SELECT event_id, kind, scope, payload_json, created_at
		 FROM memory_events
		 WHERE deleted_at = 0 AND visibility != 'private' AND created_at < ?
		 ORDER BY created_at ASC`,
		todayStart.Unix(),
	)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	type dayBucket struct {
		ids   []string
		lines []string
	}
	buckets := make(map[string]*dayBucket)
	for rows.Next() {
		var id, kind, scope, payload string
		var ts int64
		if err := rows.Scan(&id, &kind, &scope, &payload, &ts); err != nil {
			return 0, err
		}
		dayKey := time.Unix(ts, 0).UTC().Format("2006-01-02")
		b := buckets[dayKey]
		if b == nil {
			b = &dayBucket{}
			buckets[dayKey] = b
		}
		b.ids = append(b.ids, id)
		b.lines = append(b.lines, formatEventSnippet(kind, scope, payload))
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	keys := make([]string, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	built := 0
	for _, dayKey := range keys {
		exists, err := f.episodeExists(ctx, "daily", dayKey)
		if err != nil {
			return built, err
		}
		if exists {
			continue
		}
		b := buckets[dayKey]
		if _, err := f.buildAndPersistEpisode(ctx, "daily", dayKey, b.ids, b.lines); err != nil {
			return built, err
		}
		built++
	}
	return built, nil
}

func (f *FractalCompactor) compactTier(
	ctx context.Context,
	fromGran, toGran string,
	parentKeyFn func(periodKey string) (string, bool),
) (int, error) {
	rows, err := f.db.QueryContext(ctx,
		`SELECT episode_id, period_key, summary FROM memory_episodes WHERE granularity = ? AND visibility != 'private' ORDER BY period_key ASC`,
		fromGran,
	)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	type group struct {
		ids   []string
		parts []string
	}
	groups := make(map[string]*group)
	for rows.Next() {
		var id, pk, summary string
		if err := rows.Scan(&id, &pk, &summary); err != nil {
			return 0, err
		}
		parentKey, ready := parentKeyFn(pk)
		if !ready {
			continue
		}
		g := groups[parentKey]
		if g == nil {
			g = &group{}
			groups[parentKey] = g
		}
		g.ids = append(g.ids, id)
		g.parts = append(g.parts, fmt.Sprintf("[%s] %s", pk, strings.TrimSpace(summary)))
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	built := 0
	for _, pk := range keys {
		exists, err := f.episodeExists(ctx, toGran, pk)
		if err != nil {
			return built, err
		}
		if exists {
			continue
		}
		g := groups[pk]
		if _, err := f.buildAndPersistEpisode(ctx, toGran, pk, g.ids, g.parts); err != nil {
			return built, err
		}
		built++
	}
	return built, nil
}

func (f *FractalCompactor) episodeExists(ctx context.Context, granularity, periodKey string) (bool, error) {
	var cnt int
	err := f.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memory_episodes WHERE granularity = ? AND period_key = ?`,
		granularity, periodKey,
	).Scan(&cnt)
	return cnt > 0, err
}

func (f *FractalCompactor) prepareEpisode(
	ctx context.Context,
	granularity, periodKey string,
	sourceIDs, parts []string,
) (Episode, string, string, error) {
	if err := validateFractalPeriodKey(granularity, periodKey); err != nil {
		return Episode{}, "", "", err
	}
	summary := f.synthesize(ctx, granularity, periodKey, parts)
	srcJSON, _ := json.Marshal(sourceIDs)

	vaultRel := ""
	vaultPath := ""
	doc := ""
	if f.vault != nil {
		dir := filepath.Join(f.vault.Root(), "episodes", granularity)
		filePath := filepath.Join(dir, periodKey+".md")
		if !isRealPathConfined(filePath, f.vault.Root()) {
			return Episode{}, "", "", fmt.Errorf("memory/fractal: episode path escapes vault root")
		}
		doc = fmt.Sprintf(
			"---\nkind: episode/%s\nperiod: %s\ngenerator: %s\nsource_count: %d\n---\n# %s (%s)\n\n%s\n",
			granularity, periodKey, f.modelTag, len(sourceIDs), periodKey, granularity, summary,
		)
		vaultPath = filePath
		vaultRel = filepath.Join("episodes", granularity, periodKey+".md")
	}

	ep := Episode{
		Granularity:    granularity,
		PeriodKey:      periodKey,
		VaultPath:      vaultRel,
		Summary:        summary,
		SourceEventIDs: string(srcJSON),
		GeneratorModel: f.modelTag,
		Visibility:     VisibilityPersonalCircle,
		CreatedAt:      f.now().UTC().Unix(),
	}
	return ep, vaultPath, doc, nil
}

func (f *FractalCompactor) buildAndPersistEpisode(
	ctx context.Context,
	granularity, periodKey string,
	sourceIDs, parts []string,
) (Episode, error) {
	ep, vaultPath, doc, err := f.prepareEpisode(ctx, granularity, periodKey, sourceIDs, parts)
	if err != nil {
		return Episode{}, err
	}
	if vaultPath != "" {
		if err := os.MkdirAll(filepath.Dir(vaultPath), 0o700); err != nil {
			return Episode{}, err
		}
		if !isRealPathConfined(vaultPath, f.vault.Root()) {
			return Episode{}, fmt.Errorf("memory/fractal: episode path escapes vault root")
		}
		if err := util.WriteFileAtomic(vaultPath, []byte(doc), 0o600); err != nil {
			return Episode{}, err
		}
	}
	return f.store.RecordEpisode(ctx, ep)
}

func (f *FractalCompactor) synthesize(ctx context.Context, granularity, periodKey string, parts []string) string {
	joined := strings.Join(parts, "\n")
	if r := []rune(joined); len(r) > 6000 {
		joined = string(r[:6000]) + "\n..."
	}
	if f.completer != nil && security.ClassifySensitivity(joined) != security.SensitivityS0 {
		ctx = security.WithEgressSourceIfAbsent(ctx, security.EgressSource{Kind: "dream", ID: granularity})
		redacted := security.Redact(joined)
		sys := fmt.Sprintf(
			"You are OpenPanda's 10-year fractal memory chronicler. Compress the following %s records for %s into a faithful, concise Chinese chronicle preserving key decisions, milestones, preference shifts, unfinished threads, and emotional highlights. Never invent facts not present in the source records.",
			granularity, periodKey,
		)
		if out, err := f.completer.Complete(ctx, sys, redacted); err == nil && strings.TrimSpace(out) != "" {
			return strings.TrimSpace(out)
		}
	}
	// Deterministic lossless fallback when offline or no LLM configured.
	maxItems := 12
	if len(parts) < maxItems {
		maxItems = len(parts)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s 纪事摘要（共归并 %d 条记录）：\n", periodKey, len(parts))
	for _, p := range parts[:maxItems] {
		line := strings.ReplaceAll(strings.TrimSpace(p), "\n", " ")
		if len([]rune(line)) > 160 {
			line = string([]rune(line)[:160]) + "…"
		}
		fmt.Fprintf(&b, "- %s\n", line)
	}
	return strings.TrimSpace(b.String())
}

func (f *FractalCompactor) archiveOldDailyFiles(now time.Time, retainDays int) (int, error) {
	dailyDir := filepath.Join(f.vault.Root(), "episodes", "daily")
	entries, err := os.ReadDir(dailyDir)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	archiveDir := filepath.Join(dailyDir, "archive")
	cutoff := now.AddDate(0, 0, -retainDays)
	archived := 0
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".md") {
			continue
		}
		stem := strings.TrimSuffix(ent.Name(), ".md")
		dt, err := time.Parse("2006-01-02", stem)
		if err != nil || !dt.Before(cutoff) {
			continue
		}
		if err := os.MkdirAll(archiveDir, 0o700); err != nil {
			return archived, err
		}
		srcPath := filepath.Join(dailyDir, ent.Name())
		dstPath := filepath.Join(archiveDir, ent.Name()+".gz")
		if err := gzipFile(srcPath, dstPath); err != nil {
			return archived, err
		}
		_ = os.Remove(srcPath)
		archived++
	}
	return archived, nil
}

func gzipFile(srcPath, dstPath string) error {
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dstPath), ".tmp-"+filepath.Base(dstPath)+"-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	defer os.Remove(tmp)
	gz := gzip.NewWriter(out)
	if _, err := io.Copy(gz, in); err != nil {
		_ = gz.Close()
		_ = out.Close()
		return err
	}
	if err := gz.Close(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dstPath)
}

func formatEventSnippet(kind, scope, payload string) string {
	var m map[string]any
	if json.Unmarshal([]byte(payload), &m) == nil {
		if p, ok := m["prompt"].(string); ok && strings.TrimSpace(p) != "" {
			return fmt.Sprintf("[%s/%s] %s", kind, scope, strings.TrimSpace(p))
		}
		if s, ok := m["summary"].(string); ok && strings.TrimSpace(s) != "" {
			return fmt.Sprintf("[%s/%s] %s", kind, scope, strings.TrimSpace(s))
		}
	}
	return fmt.Sprintf("[%s/%s] %s", kind, scope, strings.TrimSpace(payload))
}

func parseISOWeekStart(weekKey string) (time.Time, bool) {
	var y, w int
	if _, err := fmt.Sscanf(weekKey, "%d-W%d", &y, &w); err != nil || y < 1970 || w < 1 || w > 53 {
		return time.Time{}, false
	}
	// ISO week 1 always contains Jan 4.
	jan4 := time.Date(y, time.January, 4, 0, 0, 0, 0, time.UTC)
	offset := int(jan4.Weekday()+6) % 7 // Monday = 0
	week1Mon := jan4.AddDate(0, 0, -offset)
	return week1Mon.AddDate(0, 0, (w-1)*7), true
}

func matchesParentPeriod(childGran, childKey, parentGran, parentKey string) bool {
	switch parentGran {
	case "weekly":
		t, err := time.Parse("2006-01-02", childKey)
		if err != nil {
			return false
		}
		y, w := t.ISOWeek()
		return fmt.Sprintf("%04d-W%02d", y, w) == parentKey
	case "monthly":
		t, ok := parseISOWeekStart(childKey)
		if !ok {
			return false
		}
		return t.Format("2006-01") == parentKey
	case "yearly":
		return len(childKey) >= 4 && childKey[:4] == parentKey
	default:
		return false
	}
}
