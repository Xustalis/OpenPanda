// SPDX-License-Identifier: AGPL-3.0-or-later

package skills

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// Tracker aggregates task execution history per class and, when a class clears
// the create gate, generates a pending skill (docs/design/execution-and-defense.md). It is the wiring
// that turns task history into procedural memory: the trigger (ShouldCreate)
// and generator (Generate) both feed off the history it accumulates.
type Tracker struct {
	store     *Store
	db        *sql.DB
	distiller func(ctx context.Context, system, user string) (string, error)
	mu        sync.Mutex
	history   map[string][]Record
	pending   map[string][]Record
	hydrated  bool
}

// NewTracker builds a tracker over a skill store. Call WithDB to persist and
// reload task history across restarts via skill_task_history (V105).
func NewTracker(store *Store) *Tracker {
	return &Tracker{
		store:   store,
		history: make(map[string][]Record),
		pending: make(map[string][]Record),
	}
}

// WithDB attaches a SQLite store so workflow clustering survives restarts.
func (t *Tracker) WithDB(db *sql.DB) *Tracker {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.db != db {
		t.db = db
		t.hydrated = false
		t.history = make(map[string][]Record)
		t.pending = make(map[string][]Record)
	}
	return t
}

// WithDistiller attaches an optional LLM callback that refines generated
// pending skill bodies into reusable steps and pitfalls (always StatusPending).
func (t *Tracker) WithDistiller(fn func(ctx context.Context, system, user string) (string, error)) *Tracker {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.distiller = fn
	return t
}

func (t *Tracker) hydrateLocked() {
	if t.hydrated || t.db == nil {
		return
	}
	rows, err := t.db.Query(
		`SELECT project, signature, title, outcome FROM (
		   SELECT id, project, signature, title, outcome, created_at
		   FROM skill_task_history
		   ORDER BY created_at DESC, id DESC
		   LIMIT 2000
		 ) ORDER BY created_at ASC, id ASC`)
	if err != nil {
		slog.Warn("skills tracker: hydrate query failed", "err", err)
		return
	}
	defer rows.Close()
	loaded := make(map[string][]Record)
	for rows.Next() {
		var project, sig, title, outcome string
		if scanErr := rows.Scan(&project, &sig, &title, &outcome); scanErr != nil {
			slog.Warn("skills tracker: hydrate scan failed", "err", scanErr)
			continue
		}
		if sig == "" {
			continue
		}
		loaded[sig] = append(loaded[sig], Record{
			Project: project,
			Title:   security.Redact(title),
			Success: outcome == "success",
		})
	}
	if err := rows.Err(); err != nil {
		slog.Warn("skills tracker: hydrate iteration failed", "err", err)
		return
	}
	t.history = loaded
	t.hydrated = true
}

// Record observes one task execution. When its class now clears the create gate,
// it generates and persists a pending skill and returns it (so the caller can
// log or report). Otherwise it returns (nil, nil).
func (t *Tracker) Record(project string, abilities []string, title string, success bool) (*Skill, error) {
	class := ClassKey(abilities)
	if class == "" {
		return nil, nil // no abilities to key a class on; nothing to learn
	}
	scope, key := ScopeGlobal, ""
	if project != "" {
		scope, key = ScopeProject, project
	}
	name := slug(class)
	safeTitle := security.Redact(title)

	t.mu.Lock()
	db := t.db
	store := t.store
	t.hydrateLocked()
	rec := Record{Project: project, Title: safeTitle, Success: success}
	persisted := false
	if db != nil {
		insertRow := func(proj, sig string, abil []string, ttl string, ok bool) error {
			rowOutcome := "failure"
			if ok {
				rowOutcome = "success"
			}
			evidenceJSON := "{}"
			if evBytes, evErr := json.Marshal(map[string]any{
				"abilities": abil,
				"outcome":   rowOutcome,
			}); evErr == nil {
				evidenceJSON = string(evBytes)
			}
			_, err := db.Exec(
				`INSERT INTO skill_task_history(project, signature, abilities, title, outcome, evidence_json, created_at) VALUES(?, ?, ?, ?, ?, ?, ?)`,
				proj, sig, strings.Join(abil, ","), ttl, rowOutcome, evidenceJSON, time.Now().Unix())
			return err
		}
		// Flush previously buffered pending records oldest-first; stop on the
		// first DB error so a broken DB only takes one failed write per call.
		flushOK := true
		for sig, recs := range t.pending {
			if len(recs) == 0 {
				delete(t.pending, sig)
				continue
			}
			abil := strings.Split(sig, "+")
			flushed := 0
			for _, pr := range recs {
				if err := insertRow(pr.Project, sig, abil, pr.Title, pr.Success); err != nil {
					slog.Warn("skills tracker: flush pending task history failed", "project", pr.Project, "signature", sig, "err", err)
					flushOK = false
					break
				}
				t.history[sig] = append(t.history[sig], pr)
				flushed++
			}
			if flushed == len(recs) {
				delete(t.pending, sig)
			} else if flushed > 0 {
				t.pending[sig] = append([]Record(nil), recs[flushed:]...)
			}
			if !flushOK {
				break
			}
		}
		if !flushOK {
			if t.pending == nil {
				t.pending = make(map[string][]Record)
			}
			t.pending[class] = append(t.pending[class], rec)
		} else if err := insertRow(project, class, abilities, safeTitle, success); err != nil {
			slog.Warn("skills tracker: persist task history failed", "project", project, "signature", class, "err", err)
			if t.pending == nil {
				t.pending = make(map[string][]Record)
			}
			t.pending[class] = append(t.pending[class], rec)
		} else {
			persisted = true
		}
	}
	if db == nil || persisted {
		t.history[class] = append(t.history[class], rec)
	}

	// Count stats within the target scope so tasks from another project never
	// contaminate a project-scoped or global skill candidate.
	allRecs := make([]Record, 0, len(t.history[class])+len(t.pending[class]))
	allRecs = append(allRecs, t.history[class]...)
	allRecs = append(allRecs, t.pending[class]...)
	var stats Stats
	var scopedRecs []Record
	for _, r := range allRecs {
		if r.Project != key {
			continue
		}
		scopedRecs = append(scopedRecs, r)
		stats.Attempts++
		if r.Success {
			stats.Successes++
		}
	}
	if store == nil || !ShouldCreate(stats, existsInStore(store, scope, key, name)) {
		t.mu.Unlock()
		return nil, nil
	}
	sk := Generate(scope, key, class, describe(scopedRecs), scopedRecs)
	distiller := t.distiller
	t.mu.Unlock()

	if distiller != nil && security.ClassifySensitivity(sk.Body) != security.SensitivityS0 {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		userPrompt := "Class: " + class + "\nHistory:\n" + security.Redact(sk.Body)
		if body, err := distiller(ctx, "Distill a concise reusable SOP skill markdown (steps, checks, common pitfalls) from this task class history. Do not invent commands or credentials. Output markdown body only.", userPrompt); err == nil {
			if trimmed := strings.TrimSpace(security.Redact(body)); trimmed != "" {
				sk.Body = trimmed
			}
		}
		cancel()
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if existsInStore(store, scope, key, name) {
		return nil, nil
	}
	if err := store.Save(sk); err != nil {
		return nil, err
	}
	return sk, nil
}

// existsInStore reports whether a skill of this name already exists in the same
// scope (and, for project/device scopes, the same key), so a class is distilled
// once per scope rather than suppressed globally. A project skill never blocks
// the same-named skill in another project (docs/design/execution-and-defense.md).
func existsInStore(store *Store, scope Scope, key, name string) bool {
	index, err := store.Index()
	if err != nil {
		return false
	}
	for _, e := range index {
		if e.Name == name && e.Scope == scope && e.Key == key {
			return true
		}
	}
	return false
}

// describe returns the most recent successful title as the skill description,
// falling back to the last title when none succeeded.
func describe(recs []Record) string {
	for i := len(recs) - 1; i >= 0; i-- {
		if recs[i].Success {
			return recs[i].Title
		}
	}
	return recs[len(recs)-1].Title
}
