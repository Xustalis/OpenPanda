// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/util"
)

const (
	// maxCuratedFileBytes bounds one curated file. A rewrite that exceeds it is
	// refused; the sweep falls back to appending so memory never grows unbounded.
	maxCuratedFileBytes = 32 << 10
	// minRetainedFraction is the retention floor for a whole-file rewrite: a
	// rewrite that loses more than half of the active entries is rejected.
	minRetainedFraction = 0.5
	// consolidationCursorKey names the memory_meta row holding the highest event
	// seq a sweep has already considered.
	consolidationCursorKey = "consolidation_cursor"
	consolidationMinCount  = 3
	consolidationMinDays   = 3
	consolidationMinScore  = 0.8
	recallLoopJaccard      = 0.9
	recallLoopWindow       = 30 * 24 * time.Hour
	// consolidationLookback is how far back a sweep counts sightings of a
	// candidate. Recurrence is a property of the record, not of one sweep: a
	// candidate seen once a day reaches the three-day gate on its third day.
	consolidationLookback = 90 * 24 * time.Hour
)

// candidateKinds are the event kinds the consolidator reads. Raw conversation
// turns are evidence for the semantic distiller, not consolidation input. A
// card outcome is the user acting on unattended work, so it is both a
// candidate and the evidence another candidate may need. Downgraded memory.add
// writes also enter here so the consolidator can promote repeated observations.
var candidateKinds = []string{"work.observation", "distill.candidate", "work.card_outcome", "memory.add"}

// ConsolidationReport summarizes one sweep for the scheduler, the diary and the
// console.
type ConsolidationReport struct {
	Candidates int
	Promoted   []string
	Rejected   map[string]string
	Rewritten  []string
	Appended   []string
	Themes     map[string]int
}

// Consolidator is the only regular writer of the curated tier. It reads the
// episodic event log, applies two gates in sequence, and rewrites the Vault
// files under a content-hash guard.
type Consolidator struct {
	db         *sql.DB
	vault      *Vault
	completer  PromptCompleter
	embedder   Embedder
	modelTag   string
	diary      *DreamDiary
	journal    *JournalStore
	unresolved *UnresolvedStore
	now        func() time.Time
	// primaryCheck overrides the process-wide primary-brain role for this
	// consolidator; nil follows the process default.
	primaryCheck func() bool
}

// WithEmbedder attaches the configured embedder used when re-indexing Vault
// entries after a consolidation sweep.
func (c *Consolidator) WithEmbedder(e Embedder) *Consolidator {
	if c != nil {
		c.embedder = e
	}
	return c
}

// lazyCompleter resolves the model at call time, so a node that starts before
// its model is configured (or hot-swaps it later) still consolidates once one
// is available.
type lazyCompleter struct {
	resolve func() PromptCompleter
}

// NewLazyCompleter wraps a resolver into a PromptCompleter. A resolver that
// returns nil fails the call with an error instead of panicking.
func NewLazyCompleter(resolve func() PromptCompleter) PromptCompleter {
	return lazyCompleter{resolve: resolve}
}

func (l lazyCompleter) Complete(ctx context.Context, system, user string) (string, error) {
	if l.resolve == nil {
		return "", errors.New("memory: no model resolver configured")
	}
	c := l.resolve()
	if c == nil {
		return "", errors.New("memory: no model configured")
	}
	return c.Complete(ctx, system, user)
}

// NewConsolidator builds a consolidator. A nil completer disables promotion:
// the sweep still advances its cursor and reports every eligible candidate as
// rejected for lack of a model.
func NewConsolidator(db *sql.DB, vault *Vault, completer PromptCompleter, modelTag string) *Consolidator {
	return &Consolidator{db: db, vault: vault, completer: completer, modelTag: modelTag, now: time.Now}
}

// WithDiary attaches the DREAMS.md diary so an accepted sweep records itself.
func (c *Consolidator) WithDiary(d *DreamDiary) *Consolidator {
	c.diary = d
	return c
}

// WithJournal attaches the local first-person JournalStore so recent user-audited
// daily/monthly journals accompany Dream Consolidation as high-SNR context.
func (c *Consolidator) WithJournal(j *JournalStore) *Consolidator {
	c.journal = j
	return c
}

// SetPrimaryFunc overrides the primary-brain check for this consolidator.
func (c *Consolidator) SetPrimaryFunc(f func() bool) *Consolidator {
	c.primaryCheck = f
	return c
}

func (c *Consolidator) isPrimary() bool {
	if c.primaryCheck != nil {
		return c.primaryCheck()
	}
	return NewLongTermStore(c.db).isPrimary()
}

// WithUnresolved attaches the unresolved list. A sweep then records the two
// things it notices but must not decide: a theme that keeps coming back, and
// two values for one key observed on the same day.
func (c *Consolidator) WithUnresolved(u *UnresolvedStore) *Consolidator {
	c.unresolved = u
	return c
}

// StateDir is where the consolidator keeps pre-images and its lock.
func (c *Consolidator) StateDir() string {
	if c.vault == nil {
		return ""
	}
	return filepath.Join(c.vault.Root(), ".dreams")
}

type candidate struct {
	Text      string
	Count     int
	Days      map[string]bool
	First     time.Time
	Last      time.Time
	Origins   map[OriginClass]bool
	Sessions  map[SessionKind]bool
	SourceIDs []string
	MaxSeq    int64
	// UserActed is set when one of the candidate's events records the user
	// acting on its result (accepted or edited a card).
	UserActed bool
	// Explicit is set when the owner stated this in a clean turn; it skips
	// the recurrence and score gates while keeping every structural gate.
	Explicit bool
}

type fileSnapshot struct {
	rel         string
	content     string
	hash        string
	activeCount int
	activeKeys  map[string]bool
}

// Sweep runs one Light → REM → Deep consolidation pass.
func (c *Consolidator) Sweep(ctx context.Context) (ConsolidationReport, error) {
	rep := ConsolidationReport{Rejected: map[string]string{}, Themes: map[string]int{}}
	if c.db == nil || c.vault == nil {
		return rep, errors.New("memory: consolidator needs a database and a vault")
	}
	if !c.isPrimary() {
		// A replica holds a read-only copy of the curated tier: the sweep
		// would have nothing to write, so it does not read or call a model.
		return rep, ErrNotPrimaryBrain
	}
	if err := c.vault.EnsureScaffold(); err != nil {
		return rep, err
	}
	c.recordContradictions(ctx)
	cursor := c.cursor(ctx)
	cands, maxSeq, err := c.light(ctx, c.readFloor(ctx, cursor))
	if err != nil {
		return rep, err
	}
	rep.Candidates = len(cands)

	recalled, err := c.recentlyRecalled(ctx)
	if err != nil {
		return rep, err
	}
	existing, err := c.activeEntryTexts(ctx)
	if err != nil {
		return rep, err
	}
	anchors, err := c.activeEntryAnchors(ctx)
	if err != nil {
		return rep, err
	}

	var eligible []*candidate
	cleanThemes := map[string]int{}
	for _, cand := range cands {
		theme := dominantTheme(cand.Text)
		rep.Themes[theme]++
		if !structurallyExcluded(cand) {
			cleanThemes[theme]++
		}
		if reason := c.gateOne(cand, recalled, existing); reason != "" {
			rep.Rejected[cand.Text] = reason
			continue
		}
		if alreadyCurated(cand, anchors, existing) {
			rep.Rejected[cand.Text] = "already_curated"
			continue
		}
		eligible = append(eligible, cand)
	}
	// REM: a theme that keeps coming back is an open question, not a memory.
	// Untrusted and system content never gets to pose one.
	for theme, count := range cleanThemes {
		_ = AddFromRecurringTheme(ctx, c.unresolved, theme, count)
	}
	if len(eligible) == 0 {
		return rep, c.saveCursor(ctx, maxSeq)
	}
	if c.completer == nil {
		for _, cand := range eligible {
			rep.Rejected[cand.Text] = "no_model"
		}
		return rep, c.saveCursor(ctx, maxSeq)
	}

	snapshot, err := c.snapshot()
	if err != nil {
		return rep, err
	}
	journalBlock := ""
	if c.journal != nil {
		journalBlock = FormatDreamJournalInput(c.journal.RecentDreamEntries(7, 2))
	}
	sys, user := consolidationPrompt(snapshot, eligible, journalBlock)
	ctx = security.WithEgressSourceIfAbsent(ctx, security.EgressSource{Kind: "dream", ID: "consolidate"})
	raw, err := c.completer.Complete(ctx, sys, user)
	if err != nil {
		return rep, err
	}
	plan, err := parseConsolidationPlan(raw)
	if err != nil {
		for _, cand := range eligible {
			rep.Rejected[cand.Text] = "rewrite_unparseable"
		}
		return rep, c.saveCursor(ctx, maxSeq)
	}

	for _, f := range plan.Files {
		rel := filepath.ToSlash(strings.TrimSpace(f.Path))
		snap, ok := snapshot[rel]
		if !ok {
			rep.Rejected["file:"+rel] = "unknown_path"
			continue
		}
		if security.ClassifySensitivity(f.Content) == security.SensitivityS0 {
			rep.Rejected["file:"+rel] = "s0_secret_blocked"
			continue
		}
		newActive := activeEntriesIn(f.Content)
		retained := 0
		for _, e := range newActive {
			if snap.activeKeys[entryKey(e)] {
				retained++
			}
		}
		if len(f.Content) > maxCuratedFileBytes || float64(retained) < float64(snap.activeCount)*minRetainedFraction {
			c.appendFallback(snap, newActive, &rep)
			continue
		}
		path := filepath.Join(c.vault.Root(), filepath.FromSlash(rel))
		if cur, rerr := os.ReadFile(path); rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				// User deleted the file while the model was thinking: never resurrect it.
				rep.Rejected["file:"+rel] = "file_deleted"
				continue
			}
			return rep, rerr
		} else if sha256Hex(cur) != snap.hash {
			// Someone edited the file while the model was thinking: never
			// overwrite it; append the new entries instead.
			c.appendFallback(snap, newActive, &rep)
			continue
		}
		c.writePreimage(snap)
		if err := util.WriteFileAtomic(path, []byte(f.Content), 0o600); err != nil {
			return rep, err
		}
		rep.Rewritten = append(rep.Rewritten, rel)
		for _, e := range newActive {
			if !snap.activeKeys[entryKey(e)] {
				rep.Promoted = append(rep.Promoted, entryKey(e))
			}
		}
	}

	lt := NewLongTermStore(c.db)
	if c.embedder != nil {
		lt.WithEmbedder(c.embedder)
	}
	if _, err := lt.SyncEntriesFromVault(ctx, c.vault); err != nil {
		return rep, err
	}
	if c.diary != nil {
		_ = c.diary.AppendSweep(rep, c.now())
	}
	return rep, c.saveCursor(ctx, maxSeq)
}

// readFloor is the lowest event seq one sweep reads: the cursor, or the start
// of the trailing lookback window when the cursor is older than that. Reading
// from the cursor alone makes recurrence impossible to accumulate, because a
// sweep that rejects a candidate for insufficient recurrence advances the
// cursor past its events and the next sweep counts it from zero again.
func (c *Consolidator) readFloor(ctx context.Context, cursor int64) int64 {
	var floor int64
	err := c.db.QueryRowContext(ctx,
		`SELECT MIN(seq) FROM memory_events WHERE created_at >= ?`, c.now().Add(-consolidationLookback).Unix()).Scan(&floor)
	if err != nil || floor <= 0 || floor > cursor {
		return cursor
	}
	return floor - 1
}

// alreadyCurated reports whether the curated tier already holds what a
// candidate says: an active entry cites one of its events, or restates its
// text. A candidate inside the lookback window comes back every sweep, and
// without this the consolidation model would be asked to merge it again each
// time.
func alreadyCurated(cand *candidate, anchors map[string]bool, existing []string) bool {
	for _, id := range cand.SourceIDs {
		if anchors[id] {
			return true
		}
	}
	for _, text := range existing {
		if tokenJaccard(cand.Text, text) >= recallLoopJaccard {
			return true
		}
	}
	return false
}

// light reads the events after the floor and dedupes them into candidates.
func (c *Consolidator) light(ctx context.Context, cursor int64) ([]*candidate, int64, error) {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(candidateKinds)), ",")
	args := make([]any, 0, len(candidateKinds)+1)
	args = append(args, cursor)
	for _, k := range candidateKinds {
		args = append(args, k)
	}
	rows, err := c.db.QueryContext(ctx,
		`SELECT seq, origin_class, session_kind, payload_json, created_at FROM memory_events
		 WHERE seq > ? AND deleted_at = 0 AND visibility!='private' AND kind IN (`+placeholders+`) ORDER BY seq ASC`, args...)
	if err != nil {
		return nil, cursor, err
	}
	defer rows.Close()

	byText := map[string]*candidate{}
	var order []string
	maxSeq := cursor
	for rows.Next() {
		var seq, createdAt int64
		var origin, session, payload string
		if err := rows.Scan(&seq, &origin, &session, &payload, &createdAt); err != nil {
			return nil, cursor, err
		}
		if seq > maxSeq {
			maxSeq = seq
		}
		text := sanitizeEntry(observationText(payload))
		if text == "" {
			continue
		}
		groupKey := canonicalCandidateKey(text)
		cand := byText[groupKey]
		if cand == nil {
			cand = &candidate{
				Text:     text,
				Days:     map[string]bool{},
				Origins:  map[OriginClass]bool{},
				Sessions: map[SessionKind]bool{},
			}
			byText[groupKey] = cand
			order = append(order, groupKey)
		}
		day := time.Unix(createdAt, 0).UTC().Format("2006-01-02")
		seen := time.Unix(createdAt, 0).UTC()
		cand.Count++
		cand.Days[day] = true
		cand.SourceIDs = append(cand.SourceIDs, "ev-"+strconv.FormatInt(seq, 10))
		if cand.Origins[OriginClass(origin)] {
			// already recorded
		} else {
			cand.Origins[OriginClass(origin)] = true
		}
		cand.Sessions[SessionKind(session)] = true
		if payloadUserActed(payload) {
			cand.UserActed = true
		}
		if payloadExplicit(payload) {
			cand.Explicit = true
		}
		if cand.Count == 1 || seen.Before(cand.First) {
			cand.First = seen
		}
		if seen.After(cand.Last) {
			cand.Last = seen
		}
		if seq > cand.MaxSeq {
			cand.MaxSeq = seq
		}
	}
	if err := rows.Err(); err != nil {
		return nil, cursor, err
	}

	out := make([]*candidate, 0, len(order))
	for _, text := range order {
		out = append(out, byText[text])
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Count > out[j].Count })
	return out, maxSeq, nil
}

// structurallyExcluded reports whether a candidate carries an origin or a
// session kind that can never reach the curated tier, whatever its score:
// untrusted and system content, heartbeat and cron runs, and imported history.
func structurallyExcluded(cand *candidate) bool {
	for origin := range cand.Origins {
		if origin == OriginUntrusted || origin == OriginSystem {
			return true
		}
	}
	for session := range cand.Sessions {
		if session == SessionHeartbeat || session == SessionCron || session == SessionImported {
			return true
		}
	}
	return false
}

// onlyUnattended reports whether every run behind a candidate was one the
// user took no part in.
func onlyUnattended(sessions map[SessionKind]bool) bool {
	if len(sessions) == 0 {
		return false
	}
	for session := range sessions {
		if session != SessionBackground && session != SessionSubagent {
			return false
		}
	}
	return true
}

// payloadUserActed reports whether an event payload records the user acting
// on the result of unattended work.
func payloadUserActed(payload string) bool {
	var fields map[string]any
	if json.Unmarshal([]byte(payload), &fields) != nil {
		return false
	}
	acted, _ := fields["user_acted"].(bool)
	return acted
}

func payloadExplicit(payload string) bool {
	var fields map[string]any
	if json.Unmarshal([]byte(payload), &fields) != nil {
		return false
	}
	explicit, _ := fields["explicit"].(bool)
	return explicit
}

// recordContradictions opens a question for every pair of active curated
// entries that share a key and an observed day but disagree on the value.
// The sweep never picks one: the two lines stay until a person decides.
func (c *Consolidator) recordContradictions(ctx context.Context) {
	if c.unresolved == nil {
		return
	}
	files, err := c.vault.CuratedFiles()
	if err != nil {
		return
	}
	for _, rel := range files {
		raw, rerr := os.ReadFile(filepath.Join(c.vault.Root(), filepath.FromSlash(rel)))
		if rerr != nil {
			continue
		}
		// key -> observed day -> the first value seen for it that day.
		values := map[string]map[string]string{}
		for _, line := range strings.Split(string(raw), "\n") {
			e, ok := ParseEntryLine(line)
			if !ok || e.Status != EntryStatusActive || e.AttrKey == "" || e.ObservedAt == 0 {
				continue
			}
			key := entryKey(e)
			day := time.Unix(e.ObservedAt, 0).UTC().Format("2006-01-02")
			if values[key] == nil {
				values[key] = map[string]string{}
			}
			if prior, seen := values[key][day]; seen {
				if prior != e.Content {
					_ = AddFromContradiction(ctx, c.unresolved, prior, e.Content)
				}
				continue
			}
			values[key][day] = e.Content
		}
	}
}

// gateOne is the rule-based gate. It returns the rejection reason, or "" when
// the candidate may go to the consolidation model. Untrusted and system origins
// and heartbeat, cron and imported runs are removed structurally, before any
// prompt is built; they are not a score penalty.
func (c *Consolidator) gateOne(cand *candidate, recalled, existing []string) string {
	if len(cand.Origins) == 0 {
		return "untrusted_origin"
	}
	for origin := range cand.Origins {
		if origin == "" || !ValidOrigin(origin) || origin == OriginUntrusted || origin == OriginSystem {
			return "untrusted_origin"
		}
	}
	for session := range cand.Sessions {
		if session == SessionHeartbeat || session == SessionCron || session == SessionImported {
			return "session_kind"
		}
	}
	// Work done without the user present is not evidence of what the user
	// wants; it needs an event showing the user acted on the result.
	if !cand.UserActed && onlyUnattended(cand.Sessions) {
		return "background_without_user_action"
	}
	for _, r := range recalled {
		if tokenJaccard(cand.Text, r) >= recallLoopJaccard {
			return "recall_loop"
		}
	}
	if !cand.Explicit {
		if cand.Count < consolidationMinCount || len(cand.Days) < consolidationMinDays {
			return "insufficient_recurrence"
		}
		score := scoreCandidate(
			noveltySignal(cand.Text, existing),
			frequencySignal(cand.Count),
			queryDiversitySignal(len(cand.Days)),
			recencySignal(cand.Last, c.now()),
			consolidationSignal(cand.First, cand.Last),
			conceptualSignal(cand.Text),
		)
		if score < consolidationMinScore {
			return "low_score"
		}
	}
	return ""
}

// activeEntryAnchors returns every source anchor the active curated entries
// cite, so a candidate whose events are already curated can be recognized.
func (c *Consolidator) activeEntryAnchors(ctx context.Context) (map[string]bool, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT source_ids FROM memory_entries WHERE status = 'active'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		for _, id := range decodeStringList(raw) {
			if id = strings.TrimSpace(id); id != "" {
				out[id] = true
			}
		}
	}
	return out, rows.Err()
}

func (c *Consolidator) cursor(ctx context.Context) int64 {
	var raw string
	if err := c.db.QueryRowContext(ctx, `SELECT meta_value FROM memory_meta WHERE meta_key = ?`, consolidationCursorKey).Scan(&raw); err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func (c *Consolidator) saveCursor(ctx context.Context, seq int64) error {
	if cur := c.cursor(ctx); seq < cur {
		seq = cur
	}
	_, err := c.db.ExecContext(ctx,
		`INSERT INTO memory_meta(meta_key, meta_value, updated_at) VALUES(?, ?, ?)
		 ON CONFLICT(meta_key) DO UPDATE SET meta_value = excluded.meta_value, updated_at = excluded.updated_at`,
		consolidationCursorKey, strconv.FormatInt(seq, 10), c.now().Unix())
	return err
}

func (c *Consolidator) recentlyRecalled(ctx context.Context) ([]string, error) {
	since := c.now().Add(-recallLoopWindow).Unix()
	rows, err := c.db.QueryContext(ctx,
		`SELECT content FROM memory_entries WHERE status = 'active' AND visibility!='private' AND last_recalled_at >= ?`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			return nil, err
		}
		out = append(out, content)
	}
	return out, rows.Err()
}

func (c *Consolidator) activeEntryTexts(ctx context.Context) ([]string, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT content FROM memory_entries WHERE status = 'active' AND visibility!='private'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			return nil, err
		}
		out = append(out, content)
	}
	return out, rows.Err()
}

func (c *Consolidator) snapshot() (map[string]fileSnapshot, error) {
	files, err := c.vault.CuratedFiles()
	if err != nil {
		return nil, err
	}
	out := make(map[string]fileSnapshot, len(files))
	for _, rel := range files {
		raw, rerr := os.ReadFile(filepath.Join(c.vault.Root(), filepath.FromSlash(rel)))
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				continue
			}
			return nil, rerr
		}
		active := activeEntriesIn(string(raw))
		keys := make(map[string]bool, len(active))
		for _, e := range active {
			keys[entryKey(e)] = true
		}
		out[rel] = fileSnapshot{
			rel:         rel,
			content:     string(raw),
			hash:        sha256Hex(raw),
			activeCount: len(active),
			activeKeys:  keys,
		}
	}
	return out, nil
}

// appendFallback adds only the entries a rejected rewrite introduced, leaving
// every existing line (including a concurrent human edit) untouched.
func (c *Consolidator) appendFallback(snap fileSnapshot, entries []Entry, rep *ConsolidationReport) {
	var fresh []Entry
	for _, e := range entries {
		if !ValidSubject(e.Subject) || !Promotable(OriginClass(e.OriginClass), SessionKind(e.SessionKind)) {
			continue
		}
		if !snap.activeKeys[entryKey(e)] {
			fresh = append(fresh, e)
		}
	}
	if len(fresh) == 0 {
		rep.Rejected["file:"+snap.rel] = "rewrite_invalid"
		return
	}
	path := filepath.Join(c.vault.Root(), filepath.FromSlash(snap.rel))
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			rep.Rejected["file:"+snap.rel] = "file_deleted"
			return
		}
		rep.Rejected["file:"+snap.rel] = "append_failed"
		return
	}
	body := strings.TrimRight(string(raw), "\n")
	for _, e := range fresh {
		body += "\n" + FormatEntryLine(e)
		rep.Promoted = append(rep.Promoted, entryKey(e))
	}
	if err := util.WriteFileAtomic(path, []byte(body+"\n"), 0o600); err != nil {
		rep.Rejected["file:"+snap.rel] = "append_failed"
		return
	}
	rep.Appended = append(rep.Appended, snap.rel)
}

func (c *Consolidator) writePreimage(snap fileSnapshot) {
	dir := filepath.Join(c.StateDir(), "preimages")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	name := filepath.Base(snap.rel) + "." + strconv.FormatInt(c.now().Unix(), 10) + ".md"
	_ = os.WriteFile(filepath.Join(dir, name), []byte(snap.content), 0o600)
}

// activeEntriesIn returns the active curated entries a file body contains.
func activeEntriesIn(content string) []Entry {
	var out []Entry
	for _, line := range strings.Split(content, "\n") {
		e, ok := ParseEntryLine(line)
		if !ok || e.Status != EntryStatusActive {
			continue
		}
		out = append(out, e)
	}
	return out
}

func entryKey(e Entry) string {
	return e.Subject + "/" + e.AttrKey
}

func tokenJaccard(a, b string) float64 {
	ta, tb := tokenize(a), tokenize(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	inter := 0
	for w := range ta {
		if _, ok := tb[w]; ok {
			inter++
		}
	}
	union := len(ta) + len(tb) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

type consolidationPlan struct {
	Files []struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	} `json:"files"`
}

func parseConsolidationPlan(raw string) (consolidationPlan, error) {
	var plan consolidationPlan
	cleaned := strings.TrimSpace(raw)
	start := strings.Index(cleaned, "{")
	end := strings.LastIndex(cleaned, "}")
	if start < 0 || end <= start {
		return plan, errors.New("memory: consolidation output is not JSON")
	}
	if err := json.Unmarshal([]byte(cleaned[start:end+1]), &plan); err != nil {
		return plan, err
	}
	return plan, nil
}

func consolidationPrompt(snapshot map[string]fileSnapshot, eligible []*candidate, journalBlock ...string) (string, string) {
	const sys = `You are OpenPanda's memory consolidator. You receive the current curated memory files and a list of candidate observations that already passed the promotion gates. Produce a revised version of each file that needs to change.
Rules:
- Merge duplicates, retire superseded entries by key, keep entries compact, preserve source anchors.
- Every entry is one line: "- <text> <!-- subject:user|self|world|project:<id> category:<c> key:<stable.key> status:active observed:YYYY-MM-DD importance:1-10 trigger:<a,b> source:<ids> -->".
- For profile/WORLDVIEW.md use subject:self category:belief; for profile/TASTE.md use subject:self category:taste; for profile/RELATIONSHIP.md use subject:self category:milestone.
- Never invent facts beyond the candidates. Never drop more than half of the existing active entries.
- If an <audited_local_journal> section is present, use it only as user-audited narrative context; never promote facts absent from Candidates or removed from the journal.
- Return STRICT JSON only: {"files":[{"path":"<one of the given paths>","content":"<full file content>"}]}.`

	var b strings.Builder
	b.WriteString("Current curated files:\n")
	rels := make([]string, 0, len(snapshot))
	for rel := range snapshot {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	for _, rel := range rels {
		b.WriteString("\n=== " + rel + " ===\n")
		b.WriteString(snapshot[rel].content)
		if !strings.HasSuffix(snapshot[rel].content, "\n") {
			b.WriteString("\n")
		}
	}
	if len(journalBlock) > 0 && strings.TrimSpace(journalBlock[0]) != "" {
		b.WriteString("\n<audited_local_journal>\n")
		b.WriteString(strings.TrimSpace(journalBlock[0]))
		b.WriteString("\n</audited_local_journal>\n")
	}
	b.WriteString("\nCandidates (each with its source event ids):\n")
	for _, cand := range eligible {
		b.WriteString("- " + cand.Text + " [source: " + strings.Join(cand.SourceIDs, ",") + "]\n")
	}
	return sys, b.String()
}

// dominantTheme returns a deterministic concept token to group a candidate
// under, or the "general" bucket when it has none.
func dominantTheme(text string) string {
	best := ""
	for w := range tokenize(text) {
		if isConceptToken(w) && (best == "" || w < best) {
			best = w
		}
	}
	if best == "" {
		return "general"
	}
	return best
}

var candidateDateStampRe = regexp.MustCompile(`[（(]?\s*\d{4}-\d{2}-\d{2}\s*[）)]?`)

// canonicalCandidateKey normalizes candidate text for multi-day recurrence
// grouping so embedded date stamps (such as milestones) or minor casing and
// whitespace differences do not prevent recurrence from accumulating.
func canonicalCandidateKey(text string) string {
	s := candidateDateStampRe.ReplaceAllString(text, "")
	s = strings.ToLower(strings.Join(strings.Fields(s), " "))
	if s == "" {
		return strings.TrimSpace(text)
	}
	return s
}
