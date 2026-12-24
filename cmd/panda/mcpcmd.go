// SPDX-License-Identifier: AGPL-3.0-or-later

package main

// `panda mcp` runs the node itself as an MCP stdio server: the agent tier's
// self-management surface (companion to the tools policy; see docs/design/execution-and-defense.md). Under
// routing.tools_policy=extended the commander materializes a work-dir
// .mcp.json pointing at this command, so MCP-capable agents get structured
// OpenPanda tools — skill install, task submission, queue/mesh status —
// instead of guessing raw CLI flags. Non-MCP agents get the same capability
// through the `panda` binary already on PATH.
//
// The process is spawned per agent run by the agent's own MCP plumbing, so
// startup work stays read-mostly: the DB opens directly, skills read the
// store root, and task submission shells out to `panda task add` rather than
// duplicating the enqueue semantics.
import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/Xustalis/OpenPanda/internal/browser"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/mcpserve"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/skills"
)

// maxSelfTaskSubmits bounds task submissions per MCP server lifetime. One
// server lives for a single agent run; an agent that submits unboundedly
// would fork-bomb its own queue, so the tool degrades to a refusal past the
// cap rather than trusting the model's judgment.
const maxSelfTaskSubmits = 8

// maxSelfToolOut caps text returned to the agent so a huge queue dump cannot
// flood its context window.
const maxSelfToolOut = 8192

func runMCP(args []string) {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml (default: discovered)")
	compact := fs.Bool("compact", false, "expose essential tools and on-demand tool discovery")
	fs.Parse(reorderFlags(fs, args))
	rejectExtraArgs(fs, "usage: panda mcp")

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, err := openStore(cfg)
	if err != nil {
		fatal("open database", err)
	}
	defer db.Close()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	taskStore := core.NewSigningTaskStore(db, logger)
	skillStore := skills.NewStore(skillsPathFor(cfg))

	self := selfToolsDeps{
		cfg:        cfg,
		configPath: *configPath,
		db:         db,
		tasks:      taskStore,
		skills:     skillStore,
	}
	if exe, err := os.Executable(); err == nil {
		self.exe = exe
	}
	self.browser = browser.NewClient(
		browser.StateDirFor(filepath.Dir(cfg.Storage.DBPath)), self.exe)
	tools := scrubMCPToolsOutput(selfTools(&self))
	if *compact {
		tools = mcpserve.Compact(tools, func(name string) bool {
			return name == "panda_skill_search" || name == "panda_skill_read" || name == "panda_subtask_spawn" || name == "panda_subtask_await" || name == "panda_subtask_cancel"
		})
	}
	srv := mcpserve.New("openpanda", version, tools)
	// Stdout is the JSON-RPC channel: anything that writes to it corrupts the
	// stream, so this command never logs to stdout and fatal() stays on
	// stderr.
	ctx, stop := shutdownContext()
	defer stop()
	// A canceled context cannot by itself interrupt a read that is already
	// blocked on os.Stdin. Closing stdin is what lets Serve exit on
	// SIGINT/SIGTERM (or a Windows console close) instead of hanging until
	// the launching agent gives up.
	undoClose := context.AfterFunc(ctx, func() { _ = os.Stdin.Close() })
	defer undoClose()
	_ = srv.Serve(ctx, os.Stdin, os.Stdout)
}

// selfToolsDeps carries the read/submit handles the self-management tools
// close over.
type selfToolsDeps struct {
	cfg        *config.Config
	configPath string
	db         *sql.DB
	tasks      *core.TaskStore
	skills     *skills.Store
	exe        string
	browser    *browser.Client
	submits    atomic.Int64
}

// scrubMCPToolsOutput wraps every `panda mcp` tool handler so S0 credentials
// and S1 private PII never leak out over the external MCP stdio boundary
// (security-brain-and-clients.md, section 1.4).
func scrubMCPToolsOutput(in []mcpserve.Tool) []mcpserve.Tool {
	out := make([]mcpserve.Tool, len(in))
	for i, tool := range in {
		orig := tool.Handle
		if orig != nil {
			tool.Handle = func(ctx context.Context, args map[string]any) (string, error) {
				res, err := orig(ctx, args)
				if res != "" {
					res = security.NewRedactionSession().SanitizeOutbound(res)
				}
				if err != nil {
					err = errors.New(security.NewRedactionSession().SanitizeOutbound(err.Error()))
				}
				return res, err
			}
		}
		out[i] = tool
	}
	return out
}

// selfTools builds the advertised tool set. The set is deliberately
// read-mostly plus two writes that are themselves permission-gated
// downstream: skill installation (writes only inside the skills root, which
// the agent could edit anyway under an unrestricted shell) and task
// submission (which rides the normal queue → route → tier pipeline, so a
// tier-2 child still asks for authorization).
func selfTools(d *selfToolsDeps) []mcpserve.Tool {
	tools := []mcpserve.Tool{
		{
			Name:        "panda_status",
			Description: "OpenPanda node status: version, node identity, and task counts by state.",
			InputSchema: mcpserve.SchemaObject(nil),
			Handle:      d.toolStatus,
		},
		{
			Name:        "panda_nodes",
			Description: "List the mesh capability directory: every node's id, kind, online status, chip and advertised abilities.",
			InputSchema: mcpserve.SchemaObject(nil),
			Handle:      d.toolNodes,
		},
		{
			Name:        "panda_queue",
			Description: "Task queue snapshot: counts by state plus the most recent non-terminal tasks (id, title, state, owner).",
			InputSchema: mcpserve.SchemaObject(nil),
			Handle:      d.toolQueue,
		},
		{
			Name:        "panda_task_status",
			Description: "Look up one task by id: state, owner node, attempt, and a truncated result/result_reason.",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"task_id": mcpserve.StringProp("task id returned by panda_task_submit or the queue"),
			}, "task_id"),
			Handle: d.toolTaskStatus,
		},
		{
			Name:        "panda_task_submit",
			Description: "Submit a new task to this node's scheduler queue (equivalent to `panda task add`). The `requires` argument is a list of ability ids the task needs (e.g. \"coding\", \"sys:info\", \"hardware:gpio_servo\"); routing picks the node that can run it. Returns the queued task id. Capped per session.",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"title":    mcpserve.StringProp("short task title (required)"),
				"prompt":   mcpserve.StringProp("full instruction; defaults to title"),
				"requires": mcpserve.StringArrayProp("ability ids the task needs; default [\"coding\"]"),
				"project":  mcpserve.StringProp("project to attach the task to"),
				"priority": mcpserve.StringProp("low | normal | high | urgent (default normal)"),
			}, "title"),
			Handle: d.toolTaskSubmit,
		},
		{
			Name:        "panda_subtask_spawn",
			Description: "Spawn a bounded child of the executing task through the live scheduler. Inherits project, session, deadline and delegation limits. Reuse request_id for retries of identical input. Returns task_id.",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"title":             mcpserve.StringProp("short subtask title (required)"),
				"prompt":            mcpserve.StringProp("full instruction for the subtask; defaults to title"),
				"requires":          mcpserve.StringArrayProp("ability ids required; default [\"coding\"]"),
				"parent_id":         mcpserve.StringProp("parent task ID; defaults to ambient PANDA_TASK_ID environment variable"),
				"request_id":        mcpserve.StringProp("idempotency key; reuse for a retry of identical input"),
				"input_version":     mcpserve.StringProp("expected workspace version returned by await; stale inputs are rejected"),
				"token_budget":      map[string]any{"type": "integer", "minimum": 0, "maximum": int64(1<<53 - 1), "description": "child subtree token allocation; 0 requests a finite share of parent remainder"},
				"delegation_budget": map[string]any{"type": "integer", "minimum": 0, "maximum": 2147483647, "description": "child subtree hop allocation; 0 requests a share of parent remainder"},
				"node":              mcpserve.StringProp("hard destination device pin"),
				"paths":             mcpserve.StringArrayProp("owned project-relative paths"),
				"isolate":           map[string]any{"type": "boolean", "description": "run in a private workspace"},
				"preferred":         mcpserve.StringProp("preferred node ID to run on"),
				"project":           mcpserve.StringProp("project to attach the subtask to"),
				"priority":          mcpserve.StringProp("low | normal | high | urgent (default normal)"),
			}, "title"),
			Handle: d.toolSubtaskSpawn,
		},
		{
			Name:        "panda_subtask_await",
			Description: "Await completion of a spawned subtask. Polls until the subtask reaches a terminal state (done, failed, cancelled) or the timeout expires. Returns the final state and result output.",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"task_id":   mcpserve.StringProp("child task id returned by panda_subtask_spawn"),
				"timeout_s": mcpserve.IntProp("max seconds to await before returning current status (default 60, max 300)"),
			}, "task_id"),
			Handle: d.toolSubtaskAwait,
		},
		{
			Name:        "panda_subtask_cancel",
			Description: "Cancel a child of the executing task and propagate cancellation to descendants.",
			InputSchema: mcpserve.SchemaObject(map[string]any{"task_id": mcpserve.StringProp("child task id")}, "task_id"),
			Handle:      d.toolSubtaskCancel,
		},
		{
			Name:        "panda_skill_list",
			Description: "List installed procedural skills (name, scope, status, builtin flag).",
			InputSchema: mcpserve.SchemaObject(nil),
			Handle:      d.toolSkillList,
		},
		{
			Name:        "panda_skill_search",
			Description: "Find usable local skills for this task. Proactively discover guidance as needs emerge; no user invocation required.",
			InputSchema: mcpserve.SchemaObject(map[string]any{"query": mcpserve.StringProp("keywords; empty lists available skills")}),
			Handle:      d.toolSkillSearch,
		},
		{
			Name:        "panda_skill_read",
			Description: "Read a usable skill or relative reference/script on demand. Returns bounded content, resources and next_offset. Read scripts before executing them.",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"name":   mcpserve.StringProp("installed skill name"),
				"scope":  mcpserve.StringProp("global|project|device; use with key if ambiguous"),
				"key":    mcpserve.StringProp("scope key"),
				"path":   mcpserve.StringProp("relative resource path; default SKILL.md"),
				"offset": mcpserve.IntProp("next_offset from previous page"),
				"sha256": mcpserve.StringProp("sha256 from previous page; detects changes"),
				"limit":  mcpserve.IntProp("maximum content bytes; default 6000"),
			}, "name"),
			Handle: d.toolSkillRead,
		},
		{
			Name:        "panda_skill_install",
			Description: "Install a skill by hub name (resolved via the skills hub catalog) or directly from an http(s) URL — GitHub blob URLs are rewritten to raw automatically, zip/tar.gz archives are unpacked. Agent-initiated installs land as 'pending': the skill cannot steer future tasks until the user approves it in the foreground (`panda skill approve` or the web skills page).",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"source": mcpserve.StringProp("hub skill name/alias, or an http(s) URL to a SKILL.md or archive"),
				"scope":  mcpserve.StringProp("global | project | device (default: frontmatter or global)"),
			}, "source"),
			Handle: d.toolSkillInstall,
		},
		{
			Name:        "panda_skill_import",
			Description: "Import a skill from raw markdown (YAML frontmatter + body). Use this to persist a workflow you just developed so future tasks can reuse it. Imported skills land as 'pending' and take effect only after the user approves them in the foreground (`panda skill approve` or the web skills page).",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"content": mcpserve.StringProp("full SKILL.md content with YAML frontmatter (required)"),
				"name":    mcpserve.StringProp("override the frontmatter name"),
			}, "content"),
			Handle: d.toolSkillImport,
		},
		{
			Name:        "panda_card",
			Description: "Show this node's capability card summary: device, resource class, native commands, agents, actuators and their tiers.",
			InputSchema: mcpserve.SchemaObject(nil),
			Handle:      d.toolCard,
		},
	}
	tools = append(tools, workTools(d)...)
	return append(tools, browserTools(d)...)
}

// browserTools is the node's observation surface: a page an agent just built
// can be opened, read, clicked, screenshotted and checked for console errors
// and failed requests before the agent claims it works. The descriptions
// carry that habit — the rest of the prompt cannot enforce it.
func browserTools(d *selfToolsDeps) []mcpserve.Tool {
	handle := func(op string) func(context.Context, map[string]any) (string, error) {
		return func(ctx context.Context, args map[string]any) (string, error) {
			return d.browserTool(ctx, op, args)
		}
	}
	return []mcpserve.Tool{
		{
			Name:        "panda_browser_open",
			Description: "Open a page in the node's headless browser. Use it after starting a dev server or building a static site to see what actually rendered. Returns the final URL and title; follow with panda_browser_snapshot to read the page.",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"url":      mcpserve.StringProp("http(s) or file URL"),
				"viewport": mcpserve.StringProp("optional: mobile, tablet, desktop or WIDTHxHEIGHT"),
			}, "url"),
			Handle: handle("open"),
		},
		{
			Name:        "panda_browser_snapshot",
			Description: "Read the open page: visible text, interactive controls with CSS selectors, and an accessibility outline. Use the selectors here for click and type.",
			InputSchema: mcpserve.SchemaObject(nil),
			Handle:      handle("snapshot"),
		},
		{
			Name:        "panda_browser_screenshot",
			Description: "Capture the open page as PNG and return the file path (and pixel size). Attach or inspect it as visual evidence of what the page looks like.",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"full": mcpserve.BooleanProp("capture the whole page instead of the viewport"),
			}),
			Handle: handle("screenshot"),
		},
		{
			Name:        "panda_browser_click",
			Description: "Click an element selected by CSS selector (preferred), or a viewport coordinate. The element is scrolled into view first.",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"selector": mcpserve.StringProp("CSS selector from panda_browser_snapshot"),
				"x":        mcpserve.NumberProp("viewport x, when no selector is given"),
				"y":        mcpserve.NumberProp("viewport y, when no selector is given"),
			}),
			Handle: handle("click"),
		},
		{
			Name:        "panda_browser_type",
			Description: "Type text into a selector (or the focused element). Set clear to replace an existing value; submit presses Enter afterwards.",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"selector": mcpserve.StringProp("CSS selector; omit to type into the focused element"),
				"text":     mcpserve.StringProp("text to enter (required)"),
				"clear":    mcpserve.BooleanProp("replace the field's current value first"),
				"submit":   mcpserve.BooleanProp("press Enter after typing"),
			}, "text"),
			Handle: handle("type"),
		},
		{
			Name:        "panda_browser_press",
			Description: "Press one named key on the focused element: Enter, Tab, Escape, Backspace, Delete, Space, ArrowUp/Down/Left/Right, Home, End, PageUp, PageDown.",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"key": mcpserve.StringProp("key name"),
			}, "key"),
			Handle: handle("press"),
		},
		{
			Name:        "panda_browser_scroll",
			Description: "Scroll the page with a wheel event at its centre. dy 600 scrolls about one screen down; negative scrolls up.",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"dx": mcpserve.NumberProp("horizontal delta in CSS pixels"),
				"dy": mcpserve.NumberProp("vertical delta in CSS pixels"),
			}),
			Handle: handle("scroll"),
		},
		{
			Name:        "panda_browser_eval",
			Description: "Evaluate a JavaScript expression in the page and return its JSON value. Use it for facts the snapshot does not expose, not for driving the UI (prefer click/type).",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"expression": mcpserve.StringProp("JavaScript expression; promises are awaited"),
			}, "expression"),
			Handle: handle("eval"),
		},
		{
			Name:        "panda_browser_console",
			Description: "Read the page's console: console API calls, uncaught exceptions and browser log entries, oldest first. Check it before calling a page done.",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"limit": mcpserve.IntProp("newest N entries (default all buffered)"),
			}),
			Handle: handle("console"),
		},
		{
			Name:        "panda_browser_network",
			Description: "Read the page's network activity: method, URL, status, MIME type, failures and duration. A 404 or failed request here is a defect the screenshot may hide.",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"limit": mcpserve.IntProp("newest N requests (default all buffered)"),
			}),
			Handle: handle("network"),
		},
		{
			Name:        "panda_browser_viewport",
			Description: "Emulate a viewport so a layout can be checked at another size: mobile, tablet, desktop, or WIDTHxHEIGHT.",
			InputSchema: mcpserve.SchemaObject(map[string]any{
				"viewport": mcpserve.StringProp("mobile, tablet, desktop or WIDTHxHEIGHT"),
			}, "viewport"),
			Handle: handle("viewport"),
		},
		{
			Name:        "panda_browser_close",
			Description: "Close the headless browser and its host process when the verification is finished.",
			InputSchema: mcpserve.SchemaObject(nil),
			Handle:      handle("close"),
		},
	}
}

func (d *selfToolsDeps) browserTool(ctx context.Context, op string, args map[string]any) (string, error) {
	if d.browser == nil {
		return "", errors.New("browser tools are not available on this node")
	}
	res, err := d.browser.Do(ctx, op, args)
	if err != nil {
		return "", err
	}
	return formatBrowserResult(res), nil
}

// formatBrowserResult renders one result for an agent's context. It is text on
// purpose: MCP text results are what every adapter in the tier can read, and a
// screenshot becomes a path the agent can attach or inspect with an image tool.
func formatBrowserResult(r browser.Result) string {
	var b strings.Builder
	if r.Message != "" {
		b.WriteString(r.Message + "\n")
	}
	if r.URL != "" {
		b.WriteString("url: " + r.URL + "\n")
	}
	if r.Title != "" {
		b.WriteString("title: " + r.Title + "\n")
	}
	if r.Text != "" {
		b.WriteString("\n" + r.Text + "\n")
	}
	if r.Tree != "" {
		b.WriteString("\naccessibility:\n" + r.Tree + "\n")
	}
	if len(r.Controls) > 0 {
		b.WriteString("\ncontrols:\n")
		for _, c := range r.Controls {
			fmt.Fprintf(&b, "- %s %q [%s]", c.Role, c.Name, c.Selector)
			if c.Value != "" {
				fmt.Fprintf(&b, " value=%q", c.Value)
			}
			if c.Disabled {
				b.WriteString(" (disabled)")
			}
			b.WriteString("\n")
		}
	}
	if r.Screenshot != "" {
		fmt.Fprintf(&b, "\nscreenshot: %s (%dx%d)\n", r.Screenshot, r.Width, r.Height)
	}
	if len(r.Console) > 0 {
		b.WriteString("\nconsole:\n")
		for _, e := range r.Console {
			fmt.Fprintf(&b, "- [%s] %s", e.Type, e.Text)
			if e.URL != "" {
				fmt.Fprintf(&b, " (%s:%d)", e.URL, e.Line)
			}
			b.WriteString("\n")
		}
	}
	if len(r.Network) > 0 {
		b.WriteString("\nnetwork:\n")
		for _, e := range r.Network {
			fmt.Fprintf(&b, "- %s %s", e.Method, e.URL)
			if e.Status > 0 {
				fmt.Fprintf(&b, " -> %d", e.Status)
			}
			if e.Failed != "" {
				fmt.Fprintf(&b, " FAILED %s", e.Failed)
			}
			if e.DurationMS > 0 {
				fmt.Fprintf(&b, " (%dms)", e.DurationMS)
			}
			b.WriteString("\n")
		}
	}
	if r.Value != nil {
		b.WriteString("\nvalue: ")
		switch v := r.Value.(type) {
		case json.RawMessage:
			b.Write(v)
		case []byte:
			b.Write(v)
		default:
			raw, _ := json.Marshal(v)
			b.Write(raw)
		}
		b.WriteString("\n")
	}
	out := strings.TrimSpace(b.String())
	if len(out) > maxSelfToolOut {
		out = out[:maxSelfToolOut] + "\n… (truncated)"
	}
	return out
}

func (d *selfToolsDeps) toolStatus(ctx context.Context, _ map[string]any) (string, error) {
	counts := map[string]int{}
	rows, err := d.db.QueryContext(ctx, `SELECT state, COUNT(*) FROM tasks GROUP BY state`)
	if err != nil {
		return "", fmt.Errorf("count tasks: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return "", err
		}
		counts[state] = n
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("count tasks: %w", err)
	}
	out := map[string]any{
		"version":     version,
		"node":        d.cfg.Node.Name,
		"node_kind":   d.cfg.Node.Kind,
		"task_counts": counts,
	}
	b, _ := json.Marshal(out)
	return string(b), nil
}

func (d *selfToolsDeps) toolNodes(ctx context.Context, _ map[string]any) (string, error) {
	nodes, err := ledger.Query(d.db, "", "")
	if err != nil {
		return "", fmt.Errorf("query nodes: %w", err)
	}
	type view struct {
		ID        string   `json:"id"`
		Kind      string   `json:"kind"`
		Status    string   `json:"status"`
		Chip      string   `json:"chip,omitempty"`
		Abilities []string `json:"abilities,omitempty"`
		LastSeen  int64    `json:"last_seen"`
	}
	out := make([]view, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, view{ID: n.ID, Kind: n.NodeKind, Status: n.Status,
			Chip: n.Chip, Abilities: n.Abilities(), LastSeen: n.LastSeen})
	}
	b, _ := json.Marshal(out)
	return clipSelfOut(string(b)), nil
}

func (d *selfToolsDeps) toolQueue(ctx context.Context, _ map[string]any) (string, error) {
	project, err := d.workProject(ctx)
	if err != nil {
		return "", err
	}
	type item struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		State string `json:"state"`
		Owner string `json:"owner"`
	}
	var items []item
	counts := map[string]int{}
	for _, state := range []string{"submitted", "queued", "dispatched", "running", "waiting_context", "review"} {
		if project == "" {
			cnt, err := d.tasks.CountByState(ctx, state)
			if err != nil {
				return "", fmt.Errorf("count %s: %w", state, err)
			}
			counts[state] = cnt
			if len(items) >= 25 {
				continue
			}
			tasks, err := d.tasks.ListByStateLimit(ctx, state, 25-len(items))
			if err != nil {
				return "", fmt.Errorf("list %s: %w", state, err)
			}
			for _, t := range tasks {
				items = append(items, item{ID: t.TaskID, Title: t.Title, State: t.State, Owner: t.OwnerNode})
			}
			continue
		}
		var cnt int
		if err := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE project = ? AND state = ?`, project, state).Scan(&cnt); err != nil {
			return "", fmt.Errorf("count %s: %w", state, err)
		}
		counts[state] = cnt
		if len(items) >= 25 {
			continue
		}
		rows, err := d.db.QueryContext(ctx, `SELECT task_id, title, state, owner_node FROM tasks WHERE project = ? AND state = ? ORDER BY created_at DESC LIMIT ?`, project, state, 25-len(items))
		if err != nil {
			return "", fmt.Errorf("list %s: %w", state, err)
		}
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.ID, &it.Title, &it.State, &it.Owner); err != nil {
				rows.Close()
				return "", fmt.Errorf("scan %s: %w", state, err)
			}
			items = append(items, it)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", fmt.Errorf("list %s: %w", state, err)
		}
		rows.Close()
	}
	out := map[string]any{"counts": counts, "active": items}
	b, _ := json.Marshal(out)
	return clipSelfOut(string(b)), nil
}

func (d *selfToolsDeps) toolTaskStatus(ctx context.Context, args map[string]any) (string, error) {
	project, err := d.workProject(ctx)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(mcpserve.Arg(args, "task_id"))
	if id == "" {
		return "", fmt.Errorf("task_id required")
	}
	t, err := d.tasks.Get(ctx, id)
	if err != nil {
		return "", fmt.Errorf("task %s: %w", id, err)
	}
	if project != "" && t.Project != project {
		return "", fmt.Errorf("task %s unavailable in this project", id)
	}
	result := t.ResultJSON
	if len(result) > 2048 {
		result = result[:2048] + "…[truncated]"
	}
	out := map[string]any{
		"task_id": t.TaskID, "title": t.Title, "state": t.State,
		"owner": t.OwnerNode, "attempt": t.AttemptID, "project": t.Project,
		"result": result,
	}
	b, _ := json.Marshal(out)
	return string(b), nil
}

// toolTaskSubmit shells out to `panda task add` so the submission rides the
// exact CLI semantics — capability-card routing requirements, queue metadata,
// session linkage — instead of a parallel implementation that can drift.
func (d *selfToolsDeps) toolTaskSubmit(ctx context.Context, args map[string]any) (string, error) {
	title := strings.TrimSpace(mcpserve.Arg(args, "title"))
	if title == "" {
		return "", fmt.Errorf("title required")
	}
	if d.exe == "" {
		return "", fmt.Errorf("self executable path unavailable")
	}
	if n := d.submits.Add(1); n > maxSelfTaskSubmits {
		return "", fmt.Errorf("per-session task submission cap (%d) reached", maxSelfTaskSubmits)
	}
	cmdArgs := []string{"task", "add", "--title", title}
	if p := strings.TrimSpace(mcpserve.Arg(args, "prompt")); p != "" {
		cmdArgs = append(cmdArgs, "--prompt", p)
	}
	if req := mcpserve.ArgList(args, "requires"); len(req) > 0 {
		cmdArgs = append(cmdArgs, "--requires", strings.Join(req, ","))
	}
	if p := strings.TrimSpace(mcpserve.Arg(args, "project")); p != "" {
		cmdArgs = append(cmdArgs, "--project", p)
	}
	if p := strings.TrimSpace(mcpserve.Arg(args, "priority")); p != "" {
		cmdArgs = append(cmdArgs, "--priority", p)
	}
	if d.configPath != "" {
		cmdArgs = append(cmdArgs, "--config", d.configPath)
	}
	cmd := exec.CommandContext(ctx, d.exe, cmdArgs...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("task add failed: %s", clipSelfOut(out.String()))
	}
	return clipSelfOut(out.String()), nil
}

func (d *selfToolsDeps) toolSkillList(ctx context.Context, _ map[string]any) (string, error) {
	access, _, err := runtimeSkillAccess(ctx, d.cfg, d.tasks)
	if err != nil {
		return "", err
	}
	access.Inactive = true
	index, err := d.skills.Search(access, "", 100)
	if err != nil {
		return "", err
	}

	type view struct {
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		Scope       string `json:"scope"`
		Status      string `json:"status"`
		Builtin     bool   `json:"builtin,omitempty"`
	}
	out := make([]view, 0, len(index))
	for _, e := range index {
		out = append(out, view{Name: e.Name, Description: e.Description,
			Scope: string(e.Scope), Status: string(e.Status), Builtin: e.Builtin})
	}
	b, _ := json.Marshal(out)
	return clipSelfOut(string(b)), nil
}

func (d *selfToolsDeps) toolSkillInstall(ctx context.Context, args map[string]any) (string, error) {
	source := strings.TrimSpace(mcpserve.Arg(args, "source"))
	if source == "" {
		return "", fmt.Errorf("source required")
	}
	// Agent-initiated installs land pending: a skill installed by a model must
	// not silently arm future tasks — the user approves it in the foreground.
	opts := skills.ImportOptions{
		Scope:  skills.Scope(strings.TrimSpace(mcpserve.Arg(args, "scope"))),
		Status: skills.StatusPending,
	}
	if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
		imported, err := d.skills.ImportSource(ctx, source, opts)
		if err != nil {
			return "", err
		}
		var names []string
		for _, sk := range imported {
			names = append(names, sk.Name)
		}
		return fmt.Sprintf("imported %d skill(s) as pending (awaiting user approval): %s", len(imported), strings.Join(names, ", ")), nil
	}
	sk, err := skills.InstallFromHub(ctx, d.skills, d.cfg.Skills.HubURL, source, opts)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("installed skill %q as pending (scope %s) — awaiting user approval via `panda skill approve` or the web skills page", sk.Name, sk.Scope), nil
}

func (d *selfToolsDeps) toolSkillImport(ctx context.Context, args map[string]any) (string, error) {
	content := mcpserve.Arg(args, "content")
	if strings.TrimSpace(content) == "" {
		return "", fmt.Errorf("content required")
	}
	sk, err := d.skills.ImportBytes([]byte(content), skills.ImportOptions{
		Name:   strings.TrimSpace(mcpserve.Arg(args, "name")),
		Status: skills.StatusPending,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("imported skill %q as pending (scope %s) — awaiting user approval via `panda skill approve` or the web skills page", sk.Name, sk.Scope), nil
}

func cardPathForDeps(cfg *config.Config, configPath string) string {
	if cfg != nil {
		if p := strings.TrimSpace(cfg.EffectiveCardPath()); p != "" {
			if !filepath.IsAbs(p) && strings.TrimSpace(configPath) != "" {
				return filepath.Join(filepath.Dir(configPath), p)
			}
			return p
		}
	}
	if strings.TrimSpace(configPath) != "" {
		return filepath.Join(filepath.Dir(configPath), "capabilities.yaml")
	}
	return defaultCardPath()
}

func (d *selfToolsDeps) toolCard(ctx context.Context, _ map[string]any) (string, error) {
	path := cardPathForDeps(d.cfg, d.configPath)
	card, err := ledger.LoadCard(path)
	if err != nil {
		return "", fmt.Errorf("load card %s: %w", path, err)
	}
	type act struct {
		ID      string `json:"id"`
		Command string `json:"command,omitempty"`
		Tier    int    `json:"tier"`
	}
	var acts []act
	for _, a := range card.Actuators {
		acts = append(acts, act{ID: a.ID, Command: a.Command, Tier: a.Tier})
	}
	var natives []string
	for _, n := range card.Native {
		natives = append(natives, n.ID)
	}
	var agents []string
	for name := range card.Agents {
		agents = append(agents, name)
	}
	out := map[string]any{
		"device":         card.Device,
		"resource_class": card.ResourceClass,
		"native":         natives,
		"agents":         agents,
		"actuators":      acts,
	}
	b, _ := json.Marshal(out)
	return clipSelfOut(string(b)), nil
}

func clipSelfOut(s string) string {
	if len(s) > maxSelfToolOut {
		return s[:maxSelfToolOut] + "…[truncated]"
	}
	return s
}

func (d *selfToolsDeps) toolSkillSearch(ctx context.Context, args map[string]any) (string, error) {
	access, _, err := runtimeSkillAccess(ctx, d.cfg, d.tasks)
	if err != nil {
		return "", err
	}
	results, err := d.skills.Search(access, mcpserve.Arg(args, "query"), 20)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(results)
	return string(b), err
}

func (d *selfToolsDeps) toolSkillRead(ctx context.Context, args map[string]any) (string, error) {
	access, taskID, err := runtimeSkillAccess(ctx, d.cfg, d.tasks)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(args)
	var req skills.ReadRequest
	if err := json.Unmarshal(b, &req); err != nil {
		return "", err
	}
	result, err := d.skills.Read(access, req)
	if err != nil {
		return "", err
	}
	recordSkillRead(ctx, d.tasks, d.skills, taskID, result, "mcp")
	b, err = json.Marshal(result)
	return string(b), err
}
