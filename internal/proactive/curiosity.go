// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"errors"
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
	db      *sql.DB
	gate    *TempoGate
	fetcher func(ctx context.Context, topic string) (note string, tokens int64, err error)
	now     func() time.Time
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
		for _, extra := range active[CuriosityMaxThreads:] {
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
		rep.TokensSpent += spent
		rep.VisitedThreads++
		merged := strings.TrimSpace(th.Notes)
		if merged != "" {
			merged += "\n"
		}
		merged += strings.TrimSpace(note)
		_, _ = c.db.ExecContext(ctx,
			`UPDATE curiosity_threads SET notes = ?, last_visited_at = ? WHERE thread_id = ?`,
			merged, now, th.ThreadID)
	}
	return rep, nil
}

// ShouldShare reports whether a curiosity note collides with an unresolved user
// entry (token overlap >= 2 non-trivial tokens) so sharing is driven by genuine
// collision sparks rather than unprompted chatter.
func (c *CuriosityStore) ShouldShare(_ context.Context, note string, userEntry memory.Entry) (bool, string) {
	if strings.TrimSpace(note) == "" || strings.TrimSpace(userEntry.Content) == "" {
		return false, ""
	}
	noteTokens := tokenizeOverlap(note)
	entryTokens := tokenizeOverlap(userEntry.Content)
	matches := 0
	for tok := range entryTokens {
		if noteTokens[tok] {
			matches++
		}
	}
	if matches >= 2 {
		return true, "发现一条和你之前关注的问题相关的线索：" + strings.TrimSpace(note)
	}
	return false, ""
}

// curiosityStopRunes are the function characters a Chinese content bigram
// never carries. Without them every pair of sentences would "collide" on
// 的/了/是 and the sharing gate would fire on noise.
const curiosityStopRunes = "的了是在和就都也这那有我你他她它们个上下中大小为与及或把被让给说看想要会能可以于之其而且但却又还再更最很太真假吗呢吧啊哦嗯"

func tokenizeOverlap(s string) map[string]bool {
	out := make(map[string]bool)
	for _, f := range strings.Fields(strings.ToLower(s)) {
		clean := strings.Trim(f, ".,;:!?()[]{}\"'，。！？、")
		if len([]rune(clean)) >= 2 {
			out[clean] = true
		}
		// Chinese has no spaces, so a whole clause arrives as one field and
		// the word check above can never match. Its character bigrams are
		// what makes a collision detectable.
		for _, bg := range cjkBigrams(clean) {
			out[bg] = true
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
