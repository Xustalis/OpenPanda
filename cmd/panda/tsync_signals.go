// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/intake"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/taskhub"
)

// tsyncSignalState is the last emitted classification for one remote task.
// Stored in partner_jobs under "tsync:signal:<connection>:<key>" so a restart
// does not replay every task and a state change emits exactly once.
type tsyncSignalState struct {
	Kind     string `json:"kind"`
	Status   string `json:"status"`
	Priority int    `json:"priority"`
	DueAt    int64  `json:"due_at"`
	Revision string `json:"revision,omitempty"`
}

const tsyncSignalKeyPrefix = "tsync:signal:"

// classifyTsyncTask maps a snapshot to the most important current signal kind.
// Order matters: blocking needs a decision first, then overdue/due-soon, then
// assignment, then status keywords. A status-only change (open -> done) yields
// "" so no signal is emitted.
func classifyTsyncTask(t taskhub.Task, now time.Time) (string, time.Time) {
	s := t.Snapshot
	title := strings.TrimSpace(s.Title)
	if title == "" || t.ConnectionID == "" || t.ConnectionID == "local" {
		return "", time.Time{}
	}
	var due time.Time
	if s.DueAt != nil && strings.TrimSpace(s.DueAt.Value) != "" {
		if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(s.DueAt.Value)); err == nil {
			due = parsed
		} else if parsed, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(s.DueAt.Value), now.Location()); err == nil {
			// Date-only deadlines include the entire local calendar day.
			due = parsed.AddDate(0, 0, 1).Add(-time.Nanosecond)
		}
	}
	assigned := false
	for _, id := range s.AssigneeAccountIDs {
		if id != "" && id == t.AccountID {
			assigned = true
			break
		}
	}
	status := strings.ToLower(strings.TrimSpace(s.Status))
	switch {
	case status == "done" || status == "cancelled":
		return "", time.Time{}
	case status == "blocked" || strings.Contains(status, "block"):
		return "task_blocked", due
	case status == "needs_decision" || strings.Contains(status, "decision") || strings.Contains(status, "review"):
		return "task_needs_decision", due
	case !due.IsZero() && due.Before(now):
		return "task_overdue", due
	case !due.IsZero() && !due.After(now.Add(48*time.Hour)):
		return "task_due_soon", due
	case assigned:
		return "task_assigned", due
	case status == "draft_ready" || status == "draft":
		return "task_draft_ready", due
	}
	return "", due
}

func tsyncStateKey(connectionID, taskKey string) string {
	return tsyncSignalKeyPrefix + connectionID + ":" + taskKey
}

// tsyncSignalsSince converts visible remote TaskSync snapshots into signals
// only for tasks whose current classification changed since the last sweep.
// Closing clears the marker so a later reopen can emit the same kind again.
func tsyncSignalsSince(ctx context.Context, db *sql.DB, tasks []taskhub.Task, now time.Time) []intake.SensorySignal {
	out := make([]intake.SensorySignal, 0, len(tasks))
	for _, t := range tasks {
		kind, due := classifyTsyncTask(t, now)
		key := tsyncStateKey(t.ConnectionID, t.Snapshot.Key.String())
		if kind == "" {
			if t.ConnectionID != "" && t.ConnectionID != "local" {
				_, _ = db.ExecContext(ctx, "DELETE FROM partner_jobs WHERE job_key=?", key)
			}
			continue
		}
		s := t.Snapshot
		// Keep task content out of the sweep marker.
		content, _ := json.Marshal([]string{s.Title, s.SpaceName, s.ProjectName})
		state := tsyncSignalState{Kind: kind, Status: s.Status, Priority: s.Priority, Revision: fmt.Sprintf("%x", sha256.Sum256(content))}
		if !due.IsZero() {
			state.DueAt = due.Unix()
		}
		var prev tsyncSignalState
		var raw string
		_ = db.QueryRowContext(ctx, `SELECT holder FROM partner_jobs WHERE job_key = ?`, key).Scan(&raw)
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &prev); err == nil && prev == state {
				continue
			}
		}
		parts := []string{}
		if s.Status != "" {
			parts = append(parts, "status="+s.Status)
		}
		if s.Priority != 0 {
			parts = append(parts, fmt.Sprintf("priority=%d", s.Priority))
		}
		if s.SpaceName != "" {
			parts = append(parts, "space="+s.SpaceName)
		}
		if s.ProjectName != "" {
			parts = append(parts, "project="+s.ProjectName)
		}
		if !due.IsZero() {
			parts = append(parts, "due="+due.UTC().Format(time.RFC3339))
		}
		sig := intake.SensorySignal{
			ID:         "tsync:" + t.ConnectionID + ":" + s.Key.String(),
			Source:     "tsync",
			Kind:       kind,
			Title:      strings.TrimSpace(s.Title),
			Snippet:    strings.Join(parts, " "),
			Tainted:    true,
			Confidence: 0.9,
			TTL:        int64((7 * 24 * time.Hour).Seconds()),
			ObservedAt: now,
		}
		if !due.IsZero() {
			sig.DueAt = due.Unix()
		}
		out = append(out, sig)
		b, _ := json.Marshal(state)
		_, _ = db.ExecContext(ctx,
			`INSERT INTO partner_jobs(job_key, holder, expires_at) VALUES(?, ?, ?) ON CONFLICT(job_key) DO UPDATE SET holder=excluded.holder, expires_at=excluded.expires_at`,
			key, string(b), now.Add(30*24*time.Hour).Unix())
	}
	return out
}

// tsyncSignalSource plugs the TaskSync snapshot view into SensoryRunner.
func tsyncSignalSource(db *sql.DB) func(context.Context, time.Time) []intake.SensorySignal {
	if db == nil {
		return nil
	}
	return func(ctx context.Context, now time.Time) []intake.SensorySignal {
		if !proactive.NewLoopStore(db).SourceAllowed(ctx, "tsync") {
			return nil
		}
		tasks, err := taskhub.New(db).List(ctx, "")
		if err != nil {
			return nil
		}
		return tsyncSignalsSince(ctx, db, tasks, now)
	}
}
