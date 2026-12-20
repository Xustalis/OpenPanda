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
	"github.com/google/uuid"
)

const (
	CuriosityMinThreads = 2
	CuriosityMaxThreads = 3
)

// CuriosityThread is one read-only autonomous exploration topic maintained in
// the background slot budget. Notes never write to USER.md or escalate permissions.
type CuriosityThread struct {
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
			`INSERT INTO curiosity_threads(thread_id, topic, notes, last_visited_at, status, created_at)
			 VALUES(?, ?, '', 0, 'active', ?)`,
			"cur-"+uuid.NewString(), topic, now)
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
	rows, err := c.db.QueryContext(ctx,
		`SELECT thread_id, topic, notes, last_visited_at, status, created_at
		 FROM curiosity_threads WHERE status = 'active' ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CuriosityThread
	for rows.Next() {
		var t CuriosityThread
		var visited, created int64
		if err := rows.Scan(&t.ThreadID, &t.Topic, &t.Notes, &visited, &t.Status, &created); err != nil {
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

// Roam performs a bounded read-only pass over active curiosity threads within
// budget tokens. It stops immediately when tempo is off or budget is exhausted,
// never falling back to primary and never escalating execution permissions.
func (c *CuriosityStore) Roam(ctx context.Context, budget int64) (RoamReport, error) {
	if c.gate != nil && !c.gate.Allow("curiosity") {
		return RoamReport{}, ErrTempoOff
	}
	if budget <= 0 {
		return RoamReport{BudgetStopped: true}, ErrPoolBudgetExhausted
	}
	if c.fetcher == nil {
		return RoamReport{}, ErrCuriosityNoFetcher
	}
	active, err := c.ListActive(ctx)
	if err != nil {
		return RoamReport{}, err
	}
	var rep RoamReport
	now := c.now().UTC().Unix()
	for _, th := range active {
		if rep.TokensSpent >= budget {
			rep.BudgetStopped = true
			break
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
		merged := strings.TrimSpace(th.Notes)
		if merged != "" {
			merged += "\n"
		}
		merged += strings.TrimSpace(note)
		lines := strings.Split(merged, "\n")
		if len(lines) > 32 {
			merged = strings.Join(lines[len(lines)-32:], "\n")
		}
		if _, err := c.db.ExecContext(ctx,
			`UPDATE curiosity_threads SET notes = ?, last_visited_at = ? WHERE thread_id = ?`,
			merged, now, th.ThreadID); err != nil {
			return rep, err
		}
		rep.VisitedThreads++
	}
	return rep, nil
}

// RotateStale archives active curiosity threads that have outlived maxAge (and
// been visited at least once) or accumulated >= maxNotes lines, freeing slots
// so fresh questions can be seeded instead of freezing on the initial 3 topics.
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
		staleByAge := maxAge > 0 && !th.LastVisitedAt.IsZero() && !th.CreatedAt.IsZero() && now.Sub(th.CreatedAt) >= maxAge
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

	if c != nil && c.embedder != nil {
		v1, err1 := c.embedder.EmbedInt8(ctx, noteTrim)
		v2, err2 := c.embedder.EmbedInt8(ctx, entryTrim)
		if err1 == nil && err2 == nil && len(v1) > 0 && len(v1) == len(v2) {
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
