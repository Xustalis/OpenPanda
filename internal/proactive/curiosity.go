// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"time"
	"unicode"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/google/uuid"
)

const (
	CuriosityMinThreads = 2
	CuriosityMaxThreads = 3
)

// CuriosityThread is one read-only autonomous exploration topic maintained in
// the background slot budget. Notes never write to USER.md or escalate permissions.
type CuriosityThread struct {
	SourceEntryID string    `json:"-"`
	ThreadID      string    `json:"thread_id"`
	Topic         string    `json:"topic"`
	Notes         string    `json:"notes"`
	LastVisitedAt time.Time `json:"last_visited_at"`
	Status        string    `json:"status"` // active | archived
	CreatedAt     time.Time `json:"created_at"`
}

// RoamReport summarizes one bounded read-only roaming cycle.
type RoamReport struct {
	VisitedThreads int   `json:"visited_threads"`
	TokensSpent    int64 `json:"tokens_spent"`
	BudgetStopped  bool  `json:"budget_stopped"`
	// FetchErrors counts threads whose read-only fetch failed. They are
	// counted rather than swallowed so a cycle that visited nothing is not
	// indistinguishable from one that ran cleanly.
	FetchErrors int `json:"fetch_errors"`
}

// ErrCuriosityNoFetcher is returned when Roam is asked to run without a
// read-only fetcher. There is no default: inventing a note would put
// something that never happened into the thread's record.
var ErrCuriosityNoFetcher = errors.New("proactive/curiosity: no read-only fetcher configured")

// CuriosityStore manages local curiosity_threads behind a TempoGate and a
// background token budget.
type CuriosityStore struct {
	db       *sql.DB
	gate     *TempoGate
	fetcher  func(ctx context.Context, topic string) (note string, tokens int64, err error)
	embedder memory.Embedder
	now      func() time.Time
}

func NewCuriosityStore(db *sql.DB) *CuriosityStore {
	return &CuriosityStore{db: db, now: time.Now}
}

func (c *CuriosityStore) WithTempoGate(g *TempoGate) *CuriosityStore {
	c.gate = g
	return c
}

func (c *CuriosityStore) WithReadOnlyFetcher(fn func(ctx context.Context, topic string) (string, int64, error)) *CuriosityStore {
	c.fetcher = fn
	return c
}

// WithEmbedder attaches an optional vector embedder so collision detection uses
// semantic cosine similarity instead of lexical bigrams alone.
func (c *CuriosityStore) WithEmbedder(e memory.Embedder) *CuriosityStore {
	c.embedder = e
	return c
}

// Seed ensures between 2 and 3 active curiosity threads exist, archiving excess
// older threads if more than CuriosityMaxThreads are active.
func (c *CuriosityStore) Seed(ctx context.Context, topics []string) error {
	return c.seed(ctx, topics, nil)
}

func (c *CuriosityStore) seed(ctx context.Context, topics []string, sources map[string]string) error {
	now := c.now().UTC().Unix()
	for _, raw := range topics {
		topic := strings.TrimSpace(raw)
		if topic == "" {
			continue
		}
		var exists int
		_ = c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM curiosity_threads WHERE topic = ? AND status = 'active'`, topic).Scan(&exists)
		if exists > 0 {
			continue
		}
		_, err := c.db.ExecContext(ctx,
			`INSERT INTO curiosity_threads(thread_id, topic, notes, last_visited_at, status, created_at,source_entry_id)
			 VALUES(?, ?, '', 0, 'active', ?,?)`,
			"cur-"+uuid.NewString(), topic, now, sources[topic])
		if err != nil {
			return err
		}
	}
	// Cap active threads at CuriosityMaxThreads (3).
	active, err := c.ListActive(ctx)
	if err != nil {
		return err
	}
	if len(active) > CuriosityMaxThreads {
		// ListActive orders created_at ASC, so excess *older* threads are the prefix.
		for _, extra := range active[:len(active)-CuriosityMaxThreads] {
			_, _ = c.db.ExecContext(ctx, `UPDATE curiosity_threads SET status = 'archived' WHERE thread_id = ?`, extra.ThreadID)
		}
	}
	return nil
}

// ListActive returns all active curiosity threads ordered by created_at ASC.
func (c *CuriosityStore) ListActive(ctx context.Context) ([]CuriosityThread, error) {
	threads, err := c.listThreads(ctx)
	if err != nil {
		return nil, err
	}
	visible := threads[:0]
	for _, th := range threads {
		if c.topicAllowed(ctx, th, false) {
			visible = append(visible, th)
		}
	}
	return visible, nil
}

// Finish scanning before consulting memory, including on single-connection stores.
func (c *CuriosityStore) listThreads(ctx context.Context) ([]CuriosityThread, error) {
	rows, err := c.db.QueryContext(ctx,
		`SELECT thread_id, topic, notes, last_visited_at, status, created_at,source_entry_id
		 FROM curiosity_threads WHERE status = 'active' AND source_entry_id IS NOT NULL ORDER BY created_at ASC,rowid ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CuriosityThread
	for rows.Next() {
		var t CuriosityThread
		var visited, created int64
		if err := rows.Scan(&t.ThreadID, &t.Topic, &t.Notes, &visited, &t.Status, &created, &t.SourceEntryID); err != nil {
			return nil, err
		}
		if visited > 0 {
			t.LastVisitedAt = time.Unix(visited, 0).UTC()
		}
		if created > 0 {
			t.CreatedAt = time.Unix(created, 0).UTC()
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// The source can be revoked, edited or deleted between sweeps. Never
// infer continued consent from an archived copy of the topic itself.
func (c *CuriosityStore) topicAllowed(ctx context.Context, th CuriosityThread, archive bool) bool {
	if th.SourceEntryID == "" {
		return true
	}
	e, err := memory.NewLongTermStore(c.db).GetEntry(ctx, th.SourceEntryID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err == nil && e.Status == memory.EntryStatusActive && e.Subject == "user" && e.Category == "interest" && e.Visibility == memory.VisibilityShared && strings.TrimSpace(e.Content) == th.Topic {
		return true
	}
	if !archive {
		return false
	}
	_, _ = c.db.ExecContext(ctx, "UPDATE curiosity_threads SET status='archived' WHERE thread_id=? AND source_entry_id=?", th.ThreadID, th.SourceEntryID)
	return false
}

const observationLabel = "Evidence (unverified snippet): "

func lastObservation(notes string) string {
	obs, _ := latestEvidence(notes)
	return obs
}

// A hypothesis only belongs to the immediately preceding fetched observation.
// Ignore legacy free text and standalone model output.
func latestEvidence(notes string) (string, string) {
	lines := strings.Split(notes, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if obs, ok := strings.CutPrefix(lines[i], observationLabel); ok {
			var hypothesis string
			if i+1 < len(lines) {
				hypothesis, _ = strings.CutPrefix(lines[i+1], "Hypothesis: ")
			}
			return strings.TrimSpace(obs), strings.TrimSpace(hypothesis)
		}
	}
	return "", ""
}

// ObservationFragments excludes model-generated hypotheses from the inputs
// to future idea generation. Even a true observation remains untrusted.
func (c *CuriosityStore) ObservationFragments(ctx context.Context) []string {
	if !NewLoopStore(c.db).SourceAllowed(ctx, "curiosity") {
		return nil
	}
	threads, err := c.ListActive(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, th := range threads {
		obs := lastObservation(th.Notes)
		if obs != "" && security.ClassifySensitivity(obs) == security.SensitivityS2 {
			out = append(out, memory.FenceData(observationLabel+obs))
		}
		if len(out) >= CuriosityMaxThreads {
			break
		}
	}
	return out
}

func (c *CuriosityStore) updateTopicVisit(ctx context.Context, th CuriosityThread, notes string, at int64) (bool, error) {
	result, err := c.db.ExecContext(ctx, `UPDATE curiosity_threads SET notes=?, last_visited_at=?
		WHERE thread_id=? AND status='active' AND (
			source_entry_id='' OR EXISTS(
				SELECT 1 FROM memory_entries WHERE entry_id=curiosity_threads.source_entry_id
				AND subject='user' AND category='interest' AND status='active' AND visibility='shared' AND trim(content)=curiosity_threads.topic
			)
		)`, notes, at, th.ThreadID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// Roam performs a bounded read-only pass over active curiosity threads within
// budget tokens. It stops immediately when tempo is off or budget is exhausted,
// never falling back to primary and never escalating execution permissions.
func (c *CuriosityStore) Roam(ctx context.Context, budget int64) (RoamReport, error) {
	return c.roam(ctx, budget, 0)
}

// RoamDue visits only topics whose last successful observation is older than
// maxAge. This keeps one stale thread from causing every fresh thread to fetch
// again on the same sweep.
func (c *CuriosityStore) RoamDue(ctx context.Context, budget int64, maxAge time.Duration) (RoamReport, error) {
	if maxAge <= 0 {
		return c.Roam(ctx, budget)
	}
	return c.roam(ctx, budget, int64(maxAge.Seconds()))
}

func (c *CuriosityStore) roam(ctx context.Context, budget int64, dueAfter int64) (RoamReport, error) {
	if c.gate != nil && !c.gate.Allow("curiosity") {
		return RoamReport{}, ErrTempoOff
	}
	if budget <= 0 {
		return RoamReport{BudgetStopped: true}, ErrPoolBudgetExhausted
	}
	if c.fetcher == nil {
		return RoamReport{}, ErrCuriosityNoFetcher
	}
	active, err := c.listThreads(ctx)
	if err != nil {
		return RoamReport{}, err
	}
	var rep RoamReport
	now := c.now().UTC().Unix()
	for _, th := range active {
		if !c.topicAllowed(ctx, th, true) {
			continue
		}
		if dueAfter > 0 && !th.LastVisitedAt.IsZero() && now-th.LastVisitedAt.Unix() < dueAfter {
			continue
		}
		if rep.TokensSpent >= budget {
			rep.BudgetStopped = true
			break
		}
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		if c.gate != nil && !c.gate.Allow("curiosity") {
			return rep, ErrTempoOff
		}
		note, spent, ferr := c.fetcher(ctx, th.Topic)
		if ferr != nil {
			rep.FetchErrors++
			continue
		}
		if rep.TokensSpent+spent > budget {
			rep.BudgetStopped = true
			break
		}
		if strings.TrimSpace(note) == "" || spent < 0 {
			continue
		}
		rep.TokensSpent += spent
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		if !c.topicAllowed(ctx, th, true) {
			continue
		}
		// Rewriting a hypothesis about the same fetched snippet is not a
		// second observation. Advance the visit clock without growing notes.
		if obs := lastObservation(note); obs != "" && strings.Contains("\n"+th.Notes+"\n", "\n"+observationLabel+obs+"\n") {
			updated, err := c.updateTopicVisit(ctx, th, th.Notes, now)
			if err != nil {
				return rep, err
			}
			if updated {
				rep.VisitedThreads++
			}
			continue
		}
		merged := strings.TrimSpace(th.Notes)
		if merged != "" {
			merged += "\n"
		}
		merged += strings.TrimSpace(note)
		lines := strings.Split(merged, "\n")
		if len(lines) > 32 {
			merged = strings.Join(lines[len(lines)-32:], "\n")
		}
		updated, err := c.updateTopicVisit(ctx, th, merged, now)
		if err != nil {
			return rep, err
		}
		if updated {
			rep.VisitedThreads++
		}
	}
	return rep, nil
}

// RotateStale archives inactive or oversized topics so fresh questions can
// enter the bounded exploration set.
func (c *CuriosityStore) RotateStale(ctx context.Context, maxAge time.Duration, maxNotes int) (int, error) {
	active, err := c.ListActive(ctx)
	if err != nil {
		return 0, err
	}
	now := c.now().UTC()
	archived := 0
	for _, th := range active {
		lines := 0
		for _, l := range strings.Split(strings.TrimSpace(th.Notes), "\n") {
			if strings.TrimSpace(l) != "" {
				lines++
			}
		}
		lastActivity := th.LastVisitedAt
		if lastActivity.IsZero() {
			lastActivity = th.CreatedAt
		}
		staleByAge := maxAge > 0 && !lastActivity.IsZero() && now.Sub(lastActivity) >= maxAge
		staleByVolume := maxNotes > 0 && lines >= maxNotes
		if !staleByAge && !staleByVolume {
			continue
		}
		if _, err := c.db.ExecContext(ctx, `UPDATE curiosity_threads SET status = 'archived' WHERE thread_id = ?`, th.ThreadID); err != nil {
			return archived, err
		}
		archived++
	}
	return archived, nil
}

// ShouldShare reports whether a curiosity note genuinely collides with an
// active user entry while bringing novel information (never echoing the entry
// verbatim). When an embedder is attached, cosine similarity >= 0.72 is used;
// otherwise non-stopword lexical overlap >= 2 is required.
func (c *CuriosityStore) ShouldShare(ctx context.Context, note string, userEntry memory.Entry) (bool, string) {
	score := c.CollisionScore(ctx, note, userEntry)
	if score > 0 {
		return true, "发现一条和你之前关注的问题相关的线索：" + strings.TrimSpace(note)
	}
	return false, ""
}

// CollisionScore returns a positive relevance score when note collides with
// userEntry and contributes novel content, or 0 when unrelated or redundant.
func (c *CuriosityStore) CollisionScore(ctx context.Context, note string, userEntry memory.Entry) float64 {
	return c.collisionScoreWithVecs(ctx, note, nil, userEntry, nil, true)
}

func (c *CuriosityStore) collisionScoreWithVecs(ctx context.Context, note string, noteVec []byte, userEntry memory.Entry, entryVec []byte, allowEmbed bool) float64 {
	noteTrim := strings.TrimSpace(note)
	entryTrim := strings.TrimSpace(userEntry.Content)
	if noteTrim == "" || entryTrim == "" {
		return 0
	}
	if strings.EqualFold(noteTrim, entryTrim) {
		return 0
	}
	noteTokens := tokenizeOverlap(noteTrim)
	entryTokens := tokenizeOverlap(entryTrim)
	if len(noteTokens) == 0 || len(entryTokens) == 0 {
		return 0
	}
	// Require genuinely novel information in the note, not just an echo.
	novel := 0
	for tok := range noteTokens {
		if !entryTokens[tok] {
			novel++
		}
	}
	if novel == 0 {
		return 0
	}

	// Privacy boundary: private entries and non-S2 text are never sent to the embedder.
	canEmbed := c != nil && c.embedder != nil &&
		memory.NormalizeVisibility(userEntry.Visibility) != memory.VisibilityPrivate &&
		security.ClassifySensitivity(noteTrim) == security.SensitivityS2 &&
		security.ClassifySensitivity(entryTrim) == security.SensitivityS2
	if canEmbed {
		v1, v2 := noteVec, entryVec
		if len(v1) == 0 && allowEmbed {
			if v, err := c.embedder.EmbedInt8(ctx, noteTrim); err == nil {
				v1 = v
			}
		}
		if len(v2) == 0 && allowEmbed {
			if v, err := c.embedder.EmbedInt8(ctx, entryTrim); err == nil {
				v2 = v
			}
		}
		if len(v1) > 0 && len(v1) == len(v2) {
			if sim := cosineSimilarityInt8(v1, v2); sim >= 0.72 {
				return sim
			}
			return 0
		}
	}

	matches := 0
	for tok := range entryTokens {
		if noteTokens[tok] {
			matches++
		}
	}
	if matches >= 2 {
		return float64(matches) / float64(len(entryTokens))
	}
	return 0
}

func (c *CuriosityStore) loadEntryVectors(ctx context.Context, entryIDs []string, tag string, dims int) map[string][]byte {
	out := make(map[string][]byte)
	if c == nil || c.db == nil || len(entryIDs) == 0 || tag == "" || dims <= 0 {
		return out
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(entryIDs)), ",")
	args := make([]any, 0, len(entryIDs)+2)
	args = append(args, tag, dims)
	for _, id := range entryIDs {
		args = append(args, id)
	}
	rows, err := c.db.QueryContext(ctx,
		`SELECT doc_id, vec FROM memory_vectors WHERE model_tag = ? AND dims = ? AND doc_id IN (`+placeholders+`)`,
		args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var vec []byte
		if rows.Scan(&id, &vec) == nil && len(vec) == dims {
			out[id] = vec
		}
	}
	return out
}

func cosineSimilarityInt8(a, b []byte) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		fa, fb := float64(int8(a[i])), float64(int8(b[i]))
		dot += fa * fb
		normA += fa * fa
		normB += fb * fb
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

// curiosityStopRunes are the function characters a Chinese content bigram
// never carries. Without them every pair of sentences would "collide" on
// 的/了/是 and the sharing gate would fire on noise.
const curiosityStopRunes = "的了是在和就都也这那有我你他她它们个上下中大小为与及或把被让给说看想要会能可以于之其而且但却又还再更最很太真假吗呢吧啊哦嗯"

// curiosityStopTokens filters high-frequency generic nouns/words that cause
// false-positive collisions across unrelated notes.
var curiosityStopTokens = map[string]bool{
	"问题": true, "工作": true, "时间": true, "项目": true, "内容": true,
	"信息": true, "方案": true, "系统": true, "功能": true, "需求": true,
	"最近": true, "现在": true, "已经": true, "进行": true, "使用": true,
	"通过": true, "关于": true, "需要": true, "相关": true, "一些": true,
	"the": true, "and": true, "for": true, "with": true, "from": true,
	"this": true, "that": true, "about": true, "into": true, "using": true,
	"new": true, "article": true, "note": true, "update": true, "work": true,
	"project": true, "time": true, "issue": true, "problem": true,
}

func tokenizeOverlap(s string) map[string]bool {
	out := make(map[string]bool)
	for _, f := range strings.Fields(strings.ToLower(s)) {
		clean := strings.Trim(f, ".,;:!?()[]{}\"'，。！？、（）「」【】")
		if len([]rune(clean)) >= 2 && !curiosityStopTokens[clean] {
			out[clean] = true
		}
		// Chinese has no spaces, so a whole clause arrives as one field and
		// the word check above can never match. Its character bigrams are
		// what makes a collision detectable.
		for _, bg := range cjkBigrams(clean) {
			if !curiosityStopTokens[bg] {
				out[bg] = true
			}
		}
	}
	return out
}

func cjkBigrams(s string) []string {
	runes := []rune(s)
	var out []string
	for i := 0; i+1 < len(runes); i++ {
		if !unicode.Is(unicode.Han, runes[i]) || !unicode.Is(unicode.Han, runes[i+1]) {
			continue
		}
		if strings.ContainsRune(curiosityStopRunes, runes[i]) || strings.ContainsRune(curiosityStopRunes, runes[i+1]) {
			continue
		}
		out = append(out, string(runes[i:i+2]))
	}
	return out
}

// ErrCuriosityReadOnly guards against any attempt to write curiosity notes into
// curated USER.md.
var ErrCuriosityReadOnly = errors.New("proactive/curiosity: curiosity threads are strictly read-only")
