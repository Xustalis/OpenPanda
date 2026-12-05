// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/taskflow"
	"github.com/Xustalis/OpenPanda/internal/taskhub"
	"github.com/Xustalis/OpenPanda/internal/taskproviders"
	"github.com/Xustalis/OpenPanda/internal/util"
)

func (e *Engine) registerTeamSearch(reg *entry.Registry, scope AskScope, project string) {
	if !scope.PersonalMemory || e.db == nil {
		return
	}
	tf := e.taskFlow
	if tf == nil {
		tf = taskflow.New(e.db, "")
	}
	reg.Register(entry.Tool{Name: "tsync_task_search", ReadOnly: true, Tier: defense.TierReversible,
		Description: "Search the synchronized TSync team board by title, space or project. Use for 团队空间、TSync、协作任务. Include the returned task links in your reply. For my assignments set mine=true. Set unfinished_only=true to list only open/unfinished tasks. Project conversations see only explicitly bound team tasks.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":           map[string]any{"type": "string"},
				"space":           map[string]any{"type": "string"},
				"mine":            map[string]any{"type": "boolean"},
				"unfinished_only": map[string]any{"type": "boolean"},
				"offset":          map[string]any{"type": "integer", "minimum": 0},
			},
			"additionalProperties": false,
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			query, validQuery := args["query"].(string)
			if _, provided := args["query"]; provided && !validQuery {
				return "", errors.New("query must be a string")
			}
			space, validSpace := args["space"].(string)
			if _, provided := args["space"]; provided && !validSpace {
				return "", errors.New("space must be a string")
			}
			mine, validMine := args["mine"].(bool)
			if _, provided := args["mine"]; provided && !validMine {
				return "", errors.New("mine must be a boolean")
			}
			unfinishedOnly, validUnfinished := args["unfinished_only"].(bool)
			if _, provided := args["unfinished_only"]; provided && !validUnfinished {
				return "", errors.New("unfinished_only must be a boolean")
			}
			offset := 0
			if v, ok := args["offset"]; ok {
				n, err := strconv.Atoi(fmt.Sprint(v))
				if err != nil || n < 0 {
					return "", errors.New("invalid task offset")
				}
				offset = n
			}
			rows, err := taskhub.New(e.db).SearchTeamFiltered(ctx, project, query, space, mine, unfinishedOnly, offset)
			if err != nil {
				return "", err
			}
			ov, _ := tf.Overview(ctx)
			type enrichedTask struct {
				taskhub.TeamTaskSummary
				Bucket        string `json:"bucket,omitempty"`
				RunState      string `json:"runState,omitempty"`
				HasDraft      bool   `json:"hasDraft,omitempty"`
				HasResearch   bool   `json:"hasResearch,omitempty"`
				NeedsDecision bool   `json:"needsDecision,omitempty"`
			}
			items := make([]enrichedTask, 0, len(rows))
			limit := len(rows)
			if limit > 20 {
				limit = 20
			}
			for _, r := range rows[:limit] {
				item := enrichedTask{TeamTaskSummary: r}
				if sig, ok := ov.Signals[r.ConnectionID+":"+r.TaskKey]; ok {
					item.Bucket = sig.Bucket
					item.RunState = sig.RunState
					item.HasDraft = sig.HasDraft
					item.HasResearch = sig.HasResearch
					item.NeedsDecision = sig.NeedsDecision
				}
				items = append(items, item)
			}
			result := struct {
				Tasks []enrichedTask `json:"tasks"`
				Next  int            `json:"nextOffset,omitempty"`
				Board string         `json:"board"`
			}{Tasks: items, Board: "#/team"}
			if len(rows) > 20 {
				result.Next = offset + 20
			}
			b, err := json.Marshal(result)
			return string(b), err
		}})

	reg.Register(entry.Tool{Name: "tsync_work_overview", ReadOnly: true, Tier: defense.TierReversible,
		Description: "Get an at-a-glance overview of unfinished TSync tasks, items awaiting user confirmation or blocked, drafts ready, and sync status. Use when the user asks what is still unfinished, pending confirmation, or needs attention.",
		Schema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{"mine": map[string]any{"type": "boolean"}},
			"additionalProperties": false,
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			mine := true
			if v, provided := args["mine"]; provided {
				b, ok := v.(bool)
				if !ok {
					return "", errors.New("mine must be a boolean")
				}
				mine = b
			}
			ov, err := tf.Overview(ctx)
			if err != nil {
				return "", err
			}
			rows, err := taskhub.New(e.db).SearchTeamFiltered(ctx, project, "", "", mine, true, 0)
			if err != nil {
				return "", err
			}
			type overviewTask struct {
				taskhub.TeamTaskSummary
				Bucket        string `json:"bucket"`
				RunState      string `json:"runState,omitempty"`
				HasDraft      bool   `json:"hasDraft,omitempty"`
				HasResearch   bool   `json:"hasResearch,omitempty"`
				NeedsDecision bool   `json:"needsDecision,omitempty"`
			}
			var attentionTasks, inProgressTasks, todoTasks []overviewTask
			for _, r := range rows {
				if len(attentionTasks)+len(inProgressTasks)+len(todoTasks) >= 20 {
					break
				}
				sig := ov.Signals[r.ConnectionID+":"+r.TaskKey]
				item := overviewTask{
					TeamTaskSummary: r,
					Bucket:          sig.Bucket,
					RunState:        sig.RunState,
					HasDraft:        sig.HasDraft,
					HasResearch:     sig.HasResearch,
					NeedsDecision:   sig.NeedsDecision,
				}
				switch sig.Bucket {
				case "attention":
					attentionTasks = append(attentionTasks, item)
				case "in_progress":
					inProgressTasks = append(inProgressTasks, item)
				default:
					item.Bucket = "todo"
					todoTasks = append(todoTasks, item)
				}
			}
			attention := ov.Attention
			if project != "" {
				// Project conversations only see bound tasks, not global attention items.
				attention = nil
			}
			b, err := json.Marshal(struct {
				Counts     taskflow.OverviewCounts  `json:"counts"`
				Attention  []taskflow.AttentionItem `json:"attention,omitempty"`
				NeedsAct   []overviewTask           `json:"needsConfirmationOrBlocked,omitempty"`
				InProgress []overviewTask           `json:"inProgressOrDraftReady,omitempty"`
				Todo       []overviewTask           `json:"todo,omitempty"`
				Board      string                   `json:"board"`
				ReviewURL  string                   `json:"reviewUrl"`
			}{
				Counts:     ov.Counts,
				Attention:  attention,
				NeedsAct:   attentionTasks,
				InProgress: inProgressTasks,
				Todo:       todoTasks,
				Board:      "#/team",
				ReviewURL:  "#/team?tab=review",
			})
			return string(b), err
		}})

	reg.Register(entry.Tool{Name: "tsync_task_detail", ReadOnly: true, Tier: defense.TierReversible,
		Description: "Inspect details of a synchronized TSync task including description, latest draft/execution state, and private research brief when available. Requires connectionId and taskKey from tsync_task_search or tsync_work_overview.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"connectionId": map[string]any{"type": "string"},
				"taskKey":      map[string]any{"type": "string"},
			},
			"required":             []string{"connectionId", "taskKey"},
			"additionalProperties": false,
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			connID, _ := args["connectionId"].(string)
			taskKey, _ := args["taskKey"].(string)
			if strings.TrimSpace(connID) == "" || strings.TrimSpace(taskKey) == "" {
				return "", errors.New("connectionId and taskKey are required")
			}
			if project != "" {
				visible, err := taskhub.New(e.db).SearchTeamFiltered(ctx, project, "", "", false, false, 0)
				if err != nil {
					return "", err
				}
				found := false
				for _, v := range visible {
					if v.ConnectionID == connID && v.TaskKey == taskKey {
						found = true
						break
					}
				}
				if !found {
					return "", taskproviders.ErrAuthorizationChanged
				}
			}
			task, err := taskhub.New(e.db).Get(ctx, connID, taskKey)
			if err != nil {
				return "", err
			}
			runs, _ := tf.Runs(ctx, connID, taskKey)
			var draftPreview string
			var latestState, latestReq string
			if len(runs) > 0 {
				latestState = runs[0].State
				latestReq = runs[0].RequestID
				if w, err := tf.Work(ctx, runs[0].RequestID); err == nil {
					if len(w.Deliveries) > 0 {
						draftPreview = w.Deliveries[len(w.Deliveries)-1].Delivery.Summary
					} else {
						draftPreview = w.Prepared
					}
					if len(draftPreview) > 2000 {
						draftPreview = draftPreview[:2000] + "…"
					}
				}
			}
			var researchBrief string
			if project == "" {
				if briefs, err := tf.Research(ctx, connID, taskKey); err == nil && len(briefs) > 0 {
					researchBrief = briefs[0].Brief
					if len(researchBrief) > 1500 {
						researchBrief = researchBrief[:1500] + "…"
					}
				}
			}
			b, err := json.Marshal(struct {
				ConnectionID string `json:"connectionId"`
				TaskKey      string `json:"taskKey"`
				Title        string `json:"title"`
				Description  string `json:"description"`
				Status       string `json:"status"`
				Space        string `json:"space"`
				Project      string `json:"project,omitempty"`
				RunState     string `json:"runState,omitempty"`
				RequestID    string `json:"requestId,omitempty"`
				DraftPreview string `json:"draftPreview,omitempty"`
				Research     string `json:"researchBrief,omitempty"`
				URL          string `json:"url"`
			}{
				ConnectionID: connID,
				TaskKey:      taskKey,
				Title:        task.Snapshot.Title,
				Description:  task.Snapshot.Description,
				Status:       task.Snapshot.Status,
				Space:        task.Snapshot.SpaceName,
				Project:      task.Snapshot.ProjectName,
				RunState:     latestState,
				RequestID:    latestReq,
				DraftPreview: draftPreview,
				Research:     researchBrief,
				URL:          "#/work/tasks/" + url.PathEscape(taskKey) + "?connection=" + url.QueryEscape(connID),
			})
			return string(b), err
		}})

	if e.taskFlow != nil && project == "" {
		reg.Register(entry.Tool{Name: "tsync_prepare_draft", ReadOnly: false, Tier: defense.TierReversible,
			Description: "Start quiet draft preparation for a TSync task under the user's configured local space policy. Never bypasses local policy or submits final actions externally.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"connectionId": map[string]any{"type": "string"},
					"taskKey":      map[string]any{"type": "string"},
				},
				"required":             []string{"connectionId", "taskKey"},
				"additionalProperties": false,
			},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				connID, _ := args["connectionId"].(string)
				taskKey, _ := args["taskKey"].(string)
				key, err := taskproviders.ParseKey(taskKey)
				if err != nil {
					return "", err
				}
				reqID, err := util.UUIDv7()
				if err != nil {
					return "", err
				}
				run, err := e.taskFlow.RequestExecution(ctx, connID, key, reqID)
				if err != nil {
					if errors.Is(err, taskproviders.ErrAutomationNotAuthorized) {
						b, _ := json.Marshal(map[string]any{
							"error":     "automation_not_authorized",
							"hint":      "Enable Quiet Assist for this space in Team -> Spaces (#/team?tab=spaces) or run `panda work policy --preset assist`.",
							"spacesUrl": "#/team?tab=spaces",
						})
						return string(b), nil
					}
					return "", err
				}
				b, err := json.Marshal(map[string]any{
					"requestId":      run.RequestID,
					"state":          run.State,
					"alreadyStarted": run.AlreadyStarted,
					"url":            "#/work/tasks/" + url.PathEscape(taskKey) + "?connection=" + url.QueryEscape(connID),
				})
				return string(b), err
			}})
	}
}
