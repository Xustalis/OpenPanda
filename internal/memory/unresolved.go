// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// UnresolvedKind is the kind unresolved items carry in the shared memory
// index; unresolvedDocPrefix opens their document IDs.
const (
	UnresolvedKind      = "unresolved"
	unresolvedDocPrefix = "unresolved:"
)

const (
	unresolvedFileName  = "UNRESOLVED.md"
	unresolvedMinWeight = 0.15
	unresolvedMaxItems  = 64
)

// UnresolvedItem is one open question in the system's gravity field: failed
// tasks, contradictory memories, recurring corrections, or recurring dream
// themes. It is NOT a user todo list — it silently bends incoming fragments
// during the post-dream collision window and decays when never hit.
type UnresolvedItem struct {
	ID        string  `json:"id"`
	Question  string  `json:"question"`
	Source    string  `json:"source"` // failed_task | contradiction | correction | dream_theme
	Weight    float64 `json:"weight"`
	LastHit   int64   `json:"last_hit"`
	CreatedAt int64   `json:"created_at"`
}

// UnresolvedStore persists UNRESOLVED.md under the memory directory with 0600
// permissions and file locking.
type UnresolvedStore struct {
	dir   string
	now   func() time.Time
	index *LongTermStore
}

// NewUnresolvedStore opens (or lazily creates) UNRESOLVED.md inside dir.
func NewUnresolvedStore(dir string) *UnresolvedStore {
	return &UnresolvedStore{dir: dir, now: time.Now}
}

// WithIndex attaches the shared memory index: every item is searchable under
// the unresolved kind, and a search resolves an item against this list, so an
// index row whose item has since decayed away is never returned. Items
// already in the list are indexed on attach; from then on Add keeps the index
// current. Indexing is best-effort: a failure leaves the list itself intact.
func (s *UnresolvedStore) WithIndex(lt *LongTermStore) *UnresolvedStore {
	if s == nil || lt == nil {
		return s
	}
	s.index = lt
	lt.RegisterExternalResolver(UnresolvedKind, s.resolveForSearch)
	s.syncIndex(context.Background())
	return s
}

// Get returns one item by ID, whatever its weight.
func (s *UnresolvedStore) Get(id string) (UnresolvedItem, bool) {
	items, err := s.loadUnlocked()
	if err != nil {
		return UnresolvedItem{}, false
	}
	for _, it := range items {
		if it.ID == id {
			return it, true
		}
	}
	return UnresolvedItem{}, false
}

func unresolvedDocID(id string) string { return unresolvedDocPrefix + id }

// indexItem writes one item into the shared index.
func (s *UnresolvedStore) indexItem(ctx context.Context, it UnresolvedItem) {
	if s.index == nil {
		return
	}
	_ = s.index.IndexExternal(ctx, unresolvedDocID(it.ID), UnresolvedKind, it.Source, it.Question)
}

// syncIndex indexes the items the index does not have yet.
func (s *UnresolvedStore) syncIndex(ctx context.Context) {
	if s.index == nil {
		return
	}
	items, err := s.loadUnlocked()
	if err != nil {
		return
	}
	rows, err := s.index.db.QueryContext(ctx, `SELECT doc_id FROM memory_fts WHERE kind = ?`, UnresolvedKind)
	if err != nil {
		return
	}
	indexed := map[string]bool{}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			indexed[id] = true
		}
	}
	_ = rows.Close()
	for _, it := range items {
		if !indexed[unresolvedDocID(it.ID)] {
			s.indexItem(ctx, it)
		}
	}
}

// resolveForSearch is the index's way back to the list: an item that is gone
// or has decayed below the floor is not a result.
func (s *UnresolvedStore) resolveForSearch(_ context.Context, docID string) (string, string, int64, bool) {
	it, ok := s.Get(strings.TrimPrefix(docID, unresolvedDocPrefix))
	if !ok || it.Weight < unresolvedMinWeight {
		return "", "", 0, false
	}
	return it.Source, it.Question, it.LastHit, true
}

func (s *UnresolvedStore) path() string {
	return filepath.Join(s.dir, unresolvedFileName)
}

// Add records a new unresolved question, or reinforces the identical question
// from the same source by resetting its weight to 1.0. The same text raised by
// another source is a question of its own: a failing task and a recurring
// theme that happen to read alike are two open threads, not one.
func (s *UnresolvedStore) Add(question, source string) (UnresolvedItem, error) {
	question = strings.TrimSpace(question)
	if question == "" {
		return UnresolvedItem{}, fmt.Errorf("memory: unresolved question must not be empty")
	}
	if source == "" {
		source = "dream_theme"
	}
	release, err := lockRoot(s.dir)
	if err != nil {
		return UnresolvedItem{}, err
	}
	defer release()

	items, err := s.loadUnlocked()
	if err != nil {
		return UnresolvedItem{}, err
	}
	now := s.now().Unix()
	for i := range items {
		if strings.EqualFold(strings.TrimSpace(items[i].Question), question) && items[i].Source == source {
			items[i].Weight = 1.0
			items[i].LastHit = now
			if err := s.saveUnlocked(items); err != nil {
				return UnresolvedItem{}, err
			}
			s.indexItem(context.Background(), items[i])
			return items[i], nil
		}
	}
	item := UnresolvedItem{
		ID:        "unr_" + uuid.NewString()[:8],
		Question:  question,
		Source:    source,
		Weight:    1.0,
		LastHit:   now,
		CreatedAt: now,
	}
	items = append(items, item)
	if len(items) > unresolvedMaxItems {
		sort.Slice(items, func(i, j int) bool { return items[i].Weight > items[j].Weight })
		items = items[:unresolvedMaxItems]
	}
	if err := s.saveUnlocked(items); err != nil {
		return UnresolvedItem{}, err
	}
	s.indexItem(context.Background(), item)
	return item, nil
}

// ListActive returns items whose weight is at least minWeight (defaults to
// unresolvedMinWeight when <= 0), sorted by descending weight.
func (s *UnresolvedStore) ListActive(minWeight float64) ([]UnresolvedItem, error) {
	if minWeight <= 0 {
		minWeight = unresolvedMinWeight
	}
	release, err := lockRoot(s.dir)
	if err != nil {
		return nil, err
	}
	defer release()

	items, err := s.loadUnlocked()
	if err != nil {
		return nil, err
	}
	var active []UnresolvedItem
	for _, it := range items {
		if it.Weight >= minWeight {
			active = append(active, it)
		}
	}
	sort.Slice(active, func(i, j int) bool { return active[i].Weight > active[j].Weight })
	return active, nil
}

// Decay multiplies every item's weight by factor (e.g. 0.85 per dream cycle)
// and drops items that sink below unresolvedMinWeight.
func (s *UnresolvedStore) Decay(factor float64) (remaining int, err error) {
	return s.DecayExcept(factor, "")
}

// DecayExcept multiplies unhit items' weights by factor and drops those below
// unresolvedMinWeight, while preserving and gently reinforcing hitID (the item
// that just sparked a valid collision insight).
func (s *UnresolvedStore) DecayExcept(factor float64, hitID string) (remaining int, err error) {
	if factor <= 0 || factor >= 1 {
		factor = 0.85
	}
	hitID = strings.TrimSpace(hitID)
	release, err := lockRoot(s.dir)
	if err != nil {
		return 0, err
	}
	defer release()

	items, err := s.loadUnlocked()
	if err != nil {
		return 0, err
	}
	now := time.Now().Unix()
	if s.now != nil {
		now = s.now().Unix()
	}
	var kept []UnresolvedItem
	var dropped []string
	for _, it := range items {
		if hitID != "" && it.ID == hitID {
			it.Weight = min(1.0, it.Weight+0.10)
			it.LastHit = now
			kept = append(kept, it)
			continue
		}
		it.Weight *= factor
		if it.Weight >= unresolvedMinWeight {
			kept = append(kept, it)
		} else {
			dropped = append(dropped, it.ID)
		}
	}
	if err := s.saveUnlocked(kept); err != nil {
		return 0, err
	}
	if s.index != nil && len(dropped) > 0 {
		for _, id := range dropped {
			docID := unresolvedDocPrefix + id
			_, _ = s.index.db.Exec(`DELETE FROM memory_fts WHERE doc_id = ?`, docID)
			_, _ = s.index.db.Exec(`DELETE FROM memory_vectors WHERE doc_id = ?`, docID)
		}
	}
	return len(kept), nil
}

func (s *UnresolvedStore) loadUnlocked() ([]UnresolvedItem, error) {
	data, err := os.ReadFile(s.path())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var items []UnresolvedItem
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		// Each persisted line carries a human-readable bullet followed by an
		// HTML comment with the machine-readable JSON metadata.
		const marker = "<!-- "
		idx := strings.Index(line, marker)
		if idx < 0 {
			continue
		}
		end := strings.LastIndex(line, " -->")
		if end <= idx+len(marker) {
			continue
		}
		var it UnresolvedItem
		if json.Unmarshal([]byte(line[idx+len(marker):end]), &it) == nil && it.ID != "" {
			items = append(items, it)
		}
	}
	return items, nil
}

func (s *UnresolvedStore) saveUnlocked(items []UnresolvedItem) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("# UNRESOLVED\n\n")
	b.WriteString("<!-- OpenPanda gravity field: open questions that bend post-dream collisions. Not a user todo list. -->\n\n")
	for _, it := range items {
		meta, _ := json.Marshal(it)
		fmt.Fprintf(&b, "- [%.2f] (%s) %s <!-- %s -->\n", it.Weight, it.Source, it.Question, string(meta))
	}
	tmp := s.path() + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path())
}
