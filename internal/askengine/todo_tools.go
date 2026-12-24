// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/todos"
)

// registerTodoTools adds todo_add / todo_list / todo_update so the partner can
// manage the user's own to-do board in conversation without confusing personal
// intentions with autonomous agent tasks.
func registerTodoTools(reg *entry.Registry, db *sql.DB) {
	st := todos.NewStore(db)
	reg.Register(entry.Tool{
		Name:        "todo_add",
		Description: "Add a personal to-do item to the user's board / 添加一条个人待办事项。title: required / 标题; priority: high|normal|low; due_at: optional RFC3339 or '2006-01-02 15:04'; project: optional.",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title":       map[string]any{"type": "string", "description": "Todo title / 待办标题"},
				"description": map[string]any{"type": "string", "description": "Optional notes / 备注"},
				"priority":    map[string]any{"type": "string", "description": "high | normal | low"},
				"due_at":      map[string]any{"type": "string", "description": "Optional deadline RFC3339 or '2006-01-02 15:04'"},
				"project":     map[string]any{"type": "string", "description": "Optional project name"},
			},
			"required": []string{"title"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			if allowed, explicit := memory.PersonalMemoryAllowed(ctx); explicit && !allowed {
				return "", fmt.Errorf("todo_add is restricted to personal memory sessions")
			}
			title, _ := args["title"].(string)
			title = strings.TrimSpace(title)
			if title == "" {
				return "", fmt.Errorf("title 不能为空")
			}
			if security.ClassifySensitivity(title) == security.SensitivityS0 {
				return "", security.ErrS0Blocked
			}
			desc, _ := args["description"].(string)
			if security.ClassifySensitivity(desc) == security.SensitivityS0 {
				desc = ""
			}
			prio, _ := args["priority"].(string)
			proj, _ := args["project"].(string)
			var dueUnix int64
			if rawDue, _ := args["due_at"].(string); strings.TrimSpace(rawDue) != "" {
				parsed, err := parseTodoDue(rawDue)
				if err != nil {
					return "", fmt.Errorf("invalid due_at %q: use RFC3339 or '2006-01-02 15:04'", rawDue)
				}
				dueUnix = parsed.Unix()
			}
			item, err := st.Create(ctx, todos.CreateInput{
				Title:       security.Redact(title),
				Description: security.Redact(desc),
				Priority:    prio,
				DueAt:       dueUnix,
				Project:     strings.TrimSpace(proj),
			})
			if err != nil {
				return "", err
			}
			dueText := ""
			if item.DueAt > 0 {
				dueText = " · due " + time.Unix(item.DueAt, 0).Format("2006-01-02 15:04")
			}
			return fmt.Sprintf("Added todo #%d [%s]: %s%s", item.ID, item.Priority, item.Title, dueText), nil
		},
	})

	reg.Register(entry.Tool{
		Name:        "todo_list",
		ReadOnly:    true,
		Description: "List personal to-do items / 列出个人待办事项。status: optional filter (pending|running|paused|done|cancelled); project: optional.",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"status":  map[string]any{"type": "string", "description": "Optional status filter"},
				"project": map[string]any{"type": "string", "description": "Optional project filter"},
				"query":   map[string]any{"type": "string", "description": "Optional keyword query"},
			},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			if allowed, explicit := memory.PersonalMemoryAllowed(ctx); explicit && !allowed {
				return "", fmt.Errorf("todo_list is restricted to personal memory sessions")
			}
			status, _ := args["status"].(string)
			proj, _ := args["project"].(string)
			query, _ := args["query"].(string)
			list, err := st.List(ctx, todos.Filter{
				Status:  strings.TrimSpace(status),
				Project: strings.TrimSpace(proj),
				Query:   strings.TrimSpace(query),
			})
			if err != nil {
				return "", err
			}
			if len(list) == 0 {
				return "No matching to-do items.", nil
			}
			total := len(list)
			if len(list) > 25 {
				list = list[:25]
			}
			var b strings.Builder
			if total > len(list) {
				fmt.Fprintf(&b, "Showing %d of %d to-do item(s):", len(list), total)
			} else {
				fmt.Fprintf(&b, "%d to-do item(s):", len(list))
			}
			for _, it := range list {
				due := ""
				if it.DueAt > 0 {
					due = " due " + time.Unix(it.DueAt, 0).Format("2006-01-02 15:04")
				}
				fmt.Fprintf(&b, "\n#%d [%s/%s] %s%s", it.ID, it.Status, it.Priority, it.Title, due)
			}
			return b.String(), nil
		},
	})

	reg.Register(entry.Tool{
		Name:        "todo_update",
		Description: "Update a personal to-do item status, title, priority, or deadline / 更新待办状态、标题、优先级或截止时间。",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":       map[string]any{"type": "integer", "description": "Todo ID"},
				"status":   map[string]any{"type": "string", "description": "pending | running | paused | done | cancelled"},
				"title":    map[string]any{"type": "string", "description": "New title"},
				"priority": map[string]any{"type": "string", "description": "high | normal | low"},
				"due_at":   map[string]any{"type": "string", "description": "RFC3339, '2006-01-02 15:04', or 'clear'"},
			},
			"required": []string{"id"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			if allowed, explicit := memory.PersonalMemoryAllowed(ctx); explicit && !allowed {
				return "", fmt.Errorf("todo_update is restricted to personal memory sessions")
			}
			id, err := parseTodoIDArg(args["id"])
			if err != nil {
				return "", err
			}
			var p todos.Patch
			if v, ok := args["status"].(string); ok && strings.TrimSpace(v) != "" {
				s := todos.NormalizeStatus(strings.TrimSpace(v))
				p.Status = &s
			}
			if v, ok := args["title"].(string); ok && strings.TrimSpace(v) != "" {
				if security.ClassifySensitivity(v) == security.SensitivityS0 {
					return "", security.ErrS0Blocked
				}
				red := security.Redact(strings.TrimSpace(v))
				p.Title = &red
			}
			if v, ok := args["priority"].(string); ok && strings.TrimSpace(v) != "" {
				pr := todos.NormalizePriority(strings.TrimSpace(v))
				p.Priority = &pr
			}
			if v, ok := args["due_at"].(string); ok && strings.TrimSpace(v) != "" {
				if strings.EqualFold(strings.TrimSpace(v), "clear") {
					var z int64
					p.DueAt = &z
				} else {
					parsed, perr := parseTodoDue(v)
					if perr != nil {
						return "", fmt.Errorf("invalid due_at %q: use RFC3339, '2006-01-02 15:04', or 'clear'", v)
					}
					u := parsed.Unix()
					p.DueAt = &u
				}
			}
			updated, err := st.Patch(ctx, id, p)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Updated todo #%d [%s/%s]: %s", updated.ID, updated.Status, updated.Priority, updated.Title), nil
		},
	})
}

func parseTodoIDArg(raw any) (int64, error) {
	switch v := raw.(type) {
	case float64:
		return int64(v), nil
	case int64:
		return v, nil
	case int:
		return int64(v), nil
	case string:
		id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid todo id: %w", err)
		}
		return id, nil
	default:
		return 0, fmt.Errorf("invalid todo id")
	}
}

func parseTodoDue(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02", s, time.Local); err == nil {
		return t.Add(18 * time.Hour), nil
	}
	return time.Time{}, fmt.Errorf("unrecognized due_at format %q", s)
}
