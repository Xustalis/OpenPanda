// SPDX-License-Identifier: AGPL-3.0-or-later

package taskflow

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/taskhub"
	"github.com/Xustalis/OpenPanda/internal/taskproviders"
)

type OverviewCounts struct {
	NeedsAttention int `json:"needsAttention"`
	InProgress     int `json:"inProgress"`
	Todo           int `json:"todo"`
	Completed      int `json:"completed"`
	SyncIssues     int `json:"syncIssues"`
	PendingReviews int `json:"pendingReviews"`
}

type AttentionItem struct {
	Kind         string `json:"kind"` // delivery_acceptance | submit_approval | run_failed | sync_error | policy_expiring
	ConnectionID string `json:"connectionId,omitempty"`
	SpaceID      string `json:"spaceId,omitempty"`
	TaskKey      string `json:"taskKey,omitempty"`
	RequestID    string `json:"requestId,omitempty"`
	Title        string `json:"title"`
	Detail       string `json:"detail,omitempty"`
	UpdatedAt    int64  `json:"updatedAt,omitempty"`
}

type TaskSignal struct {
	Bucket            string `json:"bucket"` // attention | in_progress | todo | done
	RunState          string `json:"runState,omitempty"`
	RequestID         string `json:"requestId,omitempty"`
	HasDraft          bool   `json:"hasDraft,omitempty"`
	HasResearch       bool   `json:"hasResearch,omitempty"`
	NeedsDecision     bool   `json:"needsDecision,omitempty"`
	SyncPending       bool   `json:"syncPending,omitempty"`
	EligibilityReason string `json:"eligibilityReason,omitempty"`
	Error             string `json:"error,omitempty"`
	UpdatedAt         int64  `json:"updatedAt,omitempty"`
}

type SpaceAutomationStatus struct {
	ConnectionID string `json:"connectionId"`
	WorkspaceID  string `json:"workspaceId"`
	SpaceID      string `json:"spaceId"`
	SpaceName    string `json:"spaceName"`
	Configured   bool   `json:"configured"`
	Research     bool   `json:"research"`
	Execute      bool   `json:"execute"`
	FinalAction  bool   `json:"finalAction"`
	Expired      bool   `json:"expired"`
	ExpiringSoon bool   `json:"expiringSoon"`
	ExpiresAt    int64  `json:"expiresAt,omitempty"`
	CanAssist    bool   `json:"canAssist"`
}

type OverviewTask struct {
	ConnectionID string `json:"connectionId"`
	TaskKey      string `json:"taskKey"`
	Title        string `json:"title"`
	Space        string `json:"space,omitempty"`
	Bucket       string `json:"bucket"`
	RunState     string `json:"runState,omitempty"`
	HasDraft     bool   `json:"hasDraft,omitempty"`
	HasResearch  bool   `json:"hasResearch,omitempty"`
	DueAt        string `json:"dueAt,omitempty"`
	Priority     int    `json:"priority,omitempty"`
}

type WorkOverview struct {
	Counts     OverviewCounts          `json:"counts"`
	Attention  []AttentionItem         `json:"attention"`
	Signals    map[string]TaskSignal   `json:"signals"`
	Spaces     []SpaceAutomationStatus `json:"spaces"`
	Unfinished []OverviewTask          `json:"unfinished"`
}

func isClosedStatus(status string) bool {
	return status == "done" || status == "cancelled" || status == "archived"
}

func signalKey(connectionID, taskKey string) string {
	return connectionID + ":" + taskKey
}

// Overview aggregates unfinished work, pending human decisions, AI preparation
// progress, space policy status, and sync health in a single read pass.
func (s *Service) Overview(ctx context.Context) (WorkOverview, error) {
	now := s.now()
	nowMs := now.UnixMilli()
	out := WorkOverview{
		Attention:  []AttentionItem{},
		Signals:    map[string]TaskSignal{},
		Spaces:     []SpaceAutomationStatus{},
		Unfinished: []OverviewTask{},
	}
	conns, err := s.List(ctx)
	if err != nil {
		return out, err
	}
	connMap := map[string]Connection{}
	type policyEntry struct {
		policy     Policy
		configured bool
	}
	policies := map[string]policyEntry{}
	for _, c := range conns {
		connMap[c.ID] = c
		if c.State != "connected" || c.LastError != "" {
			if c.State != "disconnected" {
				out.Counts.SyncIssues++
				out.Attention = append(out.Attention, AttentionItem{
					Kind:         "sync_error",
					ConnectionID: c.ID,
					Title:        c.Root,
					Detail:       c.LastError,
					UpdatedAt:    c.SyncedAt,
				})
			}
			continue
		}
		for _, sp := range c.Spaces {
			p, configured, err := s.LookupPolicy(ctx, c.ID, sp.SpaceID)
			if err != nil {
				continue
			}
			key := c.ID + "\x00" + sp.SpaceID
			policies[key] = policyEntry{policy: p, configured: configured}
			expired := configured && (p.Research || p.Execute || p.FinalAction) && p.ExpiresAt <= nowMs
			expiringSoon := configured && (p.Research || p.Execute || p.FinalAction) && p.ExpiresAt > nowMs && p.ExpiresAt <= now.Add(48*time.Hour).UnixMilli()
			canAssist := c.Capabilities.Supports("executions") && c.Capabilities.Supports("deliveries") &&
				hasScope(c.Scopes, "tasks:read") && hasScope(sp.Scopes, "tasks:read") &&
				hasScope(c.Scopes, "execution:read") && hasScope(sp.Scopes, "execution:read") &&
				hasScope(c.Scopes, "execution:claim") && hasScope(sp.Scopes, "execution:claim") &&
				hasScope(c.Scopes, "execution:report") && hasScope(sp.Scopes, "execution:report") &&
				hasScope(c.Scopes, "delivery:write") && hasScope(sp.Scopes, "delivery:write")
			out.Spaces = append(out.Spaces, SpaceAutomationStatus{
				ConnectionID: c.ID,
				WorkspaceID:  sp.WorkspaceID,
				SpaceID:      sp.SpaceID,
				SpaceName:    sp.Name,
				Configured:   configured,
				Research:     p.Research,
				Execute:      p.Execute,
				FinalAction:  p.FinalAction,
				Expired:      expired,
				ExpiringSoon: expiringSoon,
				ExpiresAt:    p.ExpiresAt,
				CanAssist:    canAssist,
			})
			if expiringSoon {
				out.Attention = append(out.Attention, AttentionItem{
					Kind:         "policy_expiring",
					ConnectionID: c.ID,
					SpaceID:      sp.SpaceID,
					Title:        sp.Name,
					UpdatedAt:    p.ExpiresAt,
				})
			}
		}
	}

	// Collect latest authorized run per task.
	runs, err := s.Runs(ctx, "", "")
	if err != nil {
		return out, err
	}
	latestRun := map[string]RunSummary{}
	for _, r := range runs {
		k := signalKey(r.ConnectionID, r.TaskKey)
		if _, exists := latestRun[k]; !exists {
			latestRun[k] = r
		}
	}

	// Collect pending outbox counts per request.
	pendingSync := map[string]bool{}
	if rows, qErr := s.db.QueryContext(ctx, `SELECT DISTINCT request_id FROM task_sync_outbox WHERE state NOT IN ('sent','archived')`); qErr == nil {
		for rows.Next() {
			var reqID string
			if rows.Scan(&reqID) == nil {
				pendingSync[reqID] = true
			}
		}
		_ = rows.Close()
	}

	// Collect active private research briefs for connected grants.
	hasResearch := map[string]bool{}
	if rows, qErr := s.db.QueryContext(ctx, `SELECT DISTINCT r.connection_id, r.task_key, r.input_revision FROM research_briefs r
 JOIN task_connections c ON c.connection_id=r.connection_id AND c.account_id=r.account_id AND c.auth_epoch=r.auth_epoch
 WHERE c.state='connected' AND r.brief!='' AND r.expires_at>?`, nowMs); qErr == nil {
		for rows.Next() {
			var cid, tkey, rev string
			if rows.Scan(&cid, &tkey, &rev) == nil {
				hasResearch[cid+"\x00"+tkey+"\x00"+rev] = true
			}
		}
		_ = rows.Close()
	}

	// Collect draft presence per request_id.
	hasDraft := map[string]bool{}
	if rows, qErr := s.db.QueryContext(ctx, `SELECT request_id FROM task_flow_runs WHERE prepared_json!=''`); qErr == nil {
		for rows.Next() {
			var reqID string
			if rows.Scan(&reqID) == nil {
				hasDraft[reqID] = true
			}
		}
		_ = rows.Close()
	}

	tasks, err := taskhub.New(s.db).List(ctx, "")
	if err != nil {
		return out, err
	}
	for _, task := range tasks {
		key := task.Snapshot.Key.String()
		sk := signalKey(task.ConnectionID, key)
		mine := task.ConnectionID == "local" || slices.Contains(task.Snapshot.AssigneeAccountIDs, task.AccountID)
		sig := TaskSignal{}

		if isClosedStatus(task.Snapshot.Status) {
			sig.Bucket = "done"
			if mine {
				out.Counts.Completed++
			}
			out.Signals[sk] = sig
			continue
		}

		if task.ConnectionID == "local" {
			switch task.Snapshot.Status {
			case "blocked", "review":
				sig.Bucket = "attention"
				out.Counts.NeedsAttention++
			case "running", "doing":
				sig.Bucket = "in_progress"
				out.Counts.InProgress++
			default:
				sig.Bucket = "todo"
				out.Counts.Todo++
			}
			due := ""
			if task.Snapshot.DueAt != nil {
				due = task.Snapshot.DueAt.Value
			}
			out.Unfinished = append(out.Unfinished, OverviewTask{
				ConnectionID: task.ConnectionID,
				TaskKey:      key,
				Title:        task.Snapshot.Title,
				Space:        "local",
				Bucket:       sig.Bucket,
				DueAt:        due,
				Priority:     task.Snapshot.Priority,
			})
			out.Signals[sk] = sig
			continue
		}

		if hasResearch[task.ConnectionID+"\x00"+key+"\x00"+task.Snapshot.InputRevision] {
			sig.HasResearch = true
		}

		if r, ok := latestRun[sk]; ok {
			sig.RunState = r.State
			sig.RequestID = r.RequestID
			sig.Error = r.Error
			sig.UpdatedAt = r.UpdatedAt
			sig.HasDraft = hasDraft[r.RequestID] || r.State == string(taskproviders.AwaitingSubmit) || r.State == string(taskproviders.AwaitingAcceptance) || r.State == string(taskproviders.Succeeded)
			sig.SyncPending = pendingSync[r.RequestID]
			switch r.State {
			case string(taskproviders.AwaitingAcceptance):
				sig.NeedsDecision = true
				sig.Bucket = "attention"
				out.Attention = append(out.Attention, AttentionItem{
					Kind:         "delivery_acceptance",
					ConnectionID: r.ConnectionID,
					SpaceID:      task.Snapshot.Key.SpaceID,
					TaskKey:      key,
					RequestID:    r.RequestID,
					Title:        task.Snapshot.Title,
					UpdatedAt:    r.UpdatedAt,
				})
			case string(taskproviders.AwaitingSubmit):
				sig.NeedsDecision = true
				sig.Bucket = "attention"
				out.Attention = append(out.Attention, AttentionItem{
					Kind:         "submit_approval",
					ConnectionID: r.ConnectionID,
					SpaceID:      task.Snapshot.Key.SpaceID,
					TaskKey:      key,
					RequestID:    r.RequestID,
					Title:        task.Snapshot.Title,
					UpdatedAt:    r.UpdatedAt,
				})
			case string(taskproviders.Failed), string(taskproviders.NeedsReconciliation), string(taskproviders.WaitingContext), string(taskproviders.WaitingLogin):
				sig.Bucket = "attention"
				out.Attention = append(out.Attention, AttentionItem{
					Kind:         "run_failed",
					ConnectionID: r.ConnectionID,
					SpaceID:      task.Snapshot.Key.SpaceID,
					TaskKey:      key,
					RequestID:    r.RequestID,
					Title:        task.Snapshot.Title,
					Detail:       r.Error,
					UpdatedAt:    r.UpdatedAt,
				})
			case "claiming", "leased", string(taskproviders.Running), "recovering", "lease_lost", string(taskproviders.Queued):
				sig.Bucket = "in_progress"
			case string(taskproviders.Succeeded):
				if sig.SyncPending {
					sig.Bucket = "in_progress"
				} else {
					sig.Bucket = "in_progress"
				}
			default:
				sig.Bucket = "todo"
			}
		}

		if sig.Bucket == "" {
			if task.Snapshot.Status == "blocked" || task.Snapshot.Status == "waiting" {
				sig.Bucket = "attention"
			} else if sig.HasResearch || task.Snapshot.Status == "doing" || task.Snapshot.Status == "running" {
				sig.Bucket = "in_progress"
			} else {
				sig.Bucket = "todo"
			}
		}

		if c, ok := connMap[task.ConnectionID]; ok {
			pe := policies[task.ConnectionID+"\x00"+task.Snapshot.Key.SpaceID]
			if _, reason := ExplainEligibility(c, pe.policy, pe.configured, task.Snapshot, now); reason != "" {
				sig.EligibilityReason = reason
			}
		}

		if mine {
			switch sig.Bucket {
			case "attention":
				out.Counts.NeedsAttention++
			case "in_progress":
				out.Counts.InProgress++
			default:
				out.Counts.Todo++
			}
			due := ""
			if task.Snapshot.DueAt != nil {
				due = task.Snapshot.DueAt.Value
			}
			out.Unfinished = append(out.Unfinished, OverviewTask{
				ConnectionID: task.ConnectionID,
				TaskKey:      key,
				Title:        task.Snapshot.Title,
				Space:        task.Snapshot.SpaceName,
				Bucket:       sig.Bucket,
				RunState:     sig.RunState,
				HasDraft:     sig.HasDraft,
				HasResearch:  sig.HasResearch,
				DueAt:        due,
				Priority:     task.Snapshot.Priority,
			})
		}
		out.Signals[sk] = sig
	}

	sort.SliceStable(out.Unfinished, func(i, j int) bool {
		bi, bj := bucketRank(out.Unfinished[i].Bucket), bucketRank(out.Unfinished[j].Bucket)
		if bi != bj {
			return bi < bj
		}
		if out.Unfinished[i].Priority != out.Unfinished[j].Priority {
			return out.Unfinished[i].Priority > out.Unfinished[j].Priority
		}
		di, dj := out.Unfinished[i].DueAt, out.Unfinished[j].DueAt
		if di == "" {
			di = "9999-99-99"
		}
		if dj == "" {
			dj = "9999-99-99"
		}
		return di < dj
	})

	sort.SliceStable(out.Attention, func(i, j int) bool {
		pi, pj := attentionPriority(out.Attention[i].Kind), attentionPriority(out.Attention[j].Kind)
		if pi != pj {
			return pi < pj
		}
		return out.Attention[i].UpdatedAt > out.Attention[j].UpdatedAt
	})
	return out, nil
}

func bucketRank(bucket string) int {
	switch bucket {
	case "attention":
		return 0
	case "in_progress":
		return 1
	default:
		return 2
	}
}

func attentionPriority(kind string) int {
	switch kind {
	case "submit_approval":
		return 0
	case "delivery_acceptance":
		return 1
	case "run_failed":
		return 2
	case "sync_error":
		return 3
	case "policy_expiring":
		return 4
	default:
		return 5
	}
}

func taskPriorityRank(t taskhub.Task) (int, string) {
	due := "9999-99-99"
	if t.Snapshot.DueAt != nil && strings.TrimSpace(t.Snapshot.DueAt.Value) != "" {
		due = t.Snapshot.DueAt.Value
	}
	return t.Snapshot.Priority, due
}
