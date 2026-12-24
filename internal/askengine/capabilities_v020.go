// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/intake"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/skills"
	"github.com/Xustalis/OpenPanda/internal/work"
)

// registerExtendedCapabilityTools wires OpenPanda's expanded zero-CGO personal
// action surface directly into the live conversation engine:
//  1. document_read       — read .docx, .xlsx, .pptx, .pdf, .csv, .html, .md locally
//  2. web_fetch_extract   — SSRF-safe readable web page & RSS/Atom feed reader
//  3. calendar_manage     — list .ics events, find conflict-free slots, create .ics events
//  4. workspace_workbench — exact CSV/XLSX data analytics, cross-format doc search, reversible file organizer
//  5. obsidian_vault      — list/sync/CAS co-edit mounted external Obsidian vaults
//  6. skill_manage        — L2 procedural self-evolution (list/read/save reusable SKILL.md workflows)
func (e *Engine) registerExtendedCapabilityTools(reg *entry.Registry) {
	// 1. Universal local document reader (Office + PDF + CSV + HTML + text).
	reg.Register(entry.Tool{
		Name:        "document_read",
		ReadOnly:    true,
		Description: "Read and extract structured text and tables from local Word (.docx), Excel (.xlsx), PowerPoint (.pptx), text-layer PDF (.pdf), CSV/TSV, HTML, ICS, or Markdown files confined inside the user's configured workspace, vault, or deliverables directories. Output is treated strictly as untrusted external data.",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":      map[string]any{"type": "string", "description": "Absolute or workspace-relative path to the local document"},
				"max_chars": map[string]any{"type": "integer", "description": "Maximum characters to return (default 16000, max 32000)"},
			},
			"required": []string{"path"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			rawPath, _ := args["path"].(string)
			resolved, err := e.resolveConfinedLocalPath(rawPath)
			if err != nil {
				return "", err
			}
			maxChars := 16000
			if v, ok := args["max_chars"].(float64); ok && int(v) > 0 {
				maxChars = int(v)
				if maxChars > 32000 {
					maxChars = 32000
				}
			}
			doc, err := work.ReadDocument(resolved, maxChars)
			if err != nil {
				return "", err
			}
			if doc.Sensitivity == security.SensitivityS0 {
				return "", security.ErrS0Blocked
			}
			payload, _ := json.Marshal(map[string]any{
				"path":        doc.Path,
				"format":      doc.Format,
				"title":       doc.Title,
				"byte_size":   doc.ByteSize,
				"truncated":   doc.Truncated,
				"table_count": len(doc.Tables),
				"text":        doc.Text,
			})
			return "<untrusted_external_data source=\"local_document\">\n" + string(payload) + "\n</untrusted_external_data>", nil
		},
	})

	// 2. SSRF-safe readable web & RSS/Atom fetcher (works even without browser binaries).
	reg.Register(entry.Tool{
		Name:        "web_fetch_extract",
		ReadOnly:    true,
		Description: "Fetch and extract clean readable text, title, and links from any public HTTP/HTTPS web page, documentation site, JSON endpoint, or RSS/Atom feed (SSRF-guarded, zero browser binary required). Output is strictly marked as untrusted external data.",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url":       map[string]any{"type": "string", "description": "Public HTTP/HTTPS URL to fetch"},
				"max_chars": map[string]any{"type": "integer", "description": "Max characters to extract (default 12000, max 24000)"},
			},
			"required": []string{"url"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			rawURL, _ := args["url"].(string)
			maxChars := 12000
			if v, ok := args["max_chars"].(float64); ok && int(v) > 0 {
				maxChars = int(v)
				if maxChars > 24000 {
					maxChars = 24000
				}
			}
			var client *http.Client
			if e != nil && e.webHTTPClient != nil {
				client = e.webHTTPClient
			}
			extracted, err := work.FetchReadableWebPage(ctx, client, rawURL, maxChars)
			if err != nil {
				return "", err
			}
			payload, _ := json.Marshal(extracted)
			return "<untrusted_external_data source=\"web_fetch\">\n" + string(payload) + "\n</untrusted_external_data>", nil
		},
	})

	// 3. Real local calendar engine (read .ics, find conflict-free slots, write .ics events).
	reg.Register(entry.Tool{
		Name:        "calendar_manage",
		Description: "Inspect local .ics calendar events, compute real conflict-free free time slots for any date, or create a standard RFC 5545 .ics calendar event file (syncable with Apple/Google/Outlook Calendar and OpenPanda's daily schedule).",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":        map[string]any{"type": "string", "enum": []string{"list_events", "find_free_slots", "create_event"}},
				"date":          map[string]any{"type": "string", "description": "Optional date YYYY-MM-DD (defaults to today)"},
				"start_hour":    map[string]any{"type": "integer", "description": "Window start hour 0-23 (for find_free_slots, default 9)"},
				"end_hour":      map[string]any{"type": "integer", "description": "Window end hour 1-24 (for find_free_slots, default 21)"},
				"min_minutes":   map[string]any{"type": "integer", "description": "Minimum open slot duration in minutes (default 30)"},
				"summary":       map[string]any{"type": "string", "description": "Event title (for create_event)"},
				"description":   map[string]any{"type": "string", "description": "Event notes/agenda (for create_event)"},
				"location":      map[string]any{"type": "string", "description": "Event location or meeting link (for create_event)"},
				"start_rfc3339": map[string]any{"type": "string", "description": "Start time in RFC3339 or YYYY-MM-DD HH:MM (for create_event)"},
				"duration_min":  map[string]any{"type": "integer", "description": "Duration in minutes (for create_event, default 60)"},
			},
			"required": []string{"action"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return e.runCalendarManageTool(ctx, args)
		},
	})

	// 4. Local data analytics, cross-format doc search, and reversible file organizer.
	reg.Register(entry.Tool{
		Name:        "workspace_workbench",
		Description: "Perform accurate local file and data operations inside configured workspace roots: exact Go statistical analysis & group-by over CSV/TSV/Excel (.xlsx) files (zero math hallucination), cross-format search across Word/Excel/PPT/PDF/Markdown/code files, and reversible directory file organization (preview, apply, undo).",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":          map[string]any{"type": "string", "enum": []string{"analyze_table", "search_documents", "organize_preview", "organize_apply", "organize_undo"}},
				"path":            map[string]any{"type": "string", "description": "Target file path (for analyze_table) or directory path (for search_documents / organize_*)"},
				"query":           map[string]any{"type": "string", "description": "Search keywords (for search_documents)"},
				"sheet_name":      map[string]any{"type": "string", "description": "Optional Excel sheet name (for analyze_table)"},
				"filter_column":   map[string]any{"type": "string", "description": "Optional column to filter on (for analyze_table)"},
				"filter_contains": map[string]any{"type": "string", "description": "Substring filter value (for analyze_table)"},
				"group_by":        map[string]any{"type": "string", "description": "Optional grouping column (for analyze_table)"},
				"value_column":    map[string]any{"type": "string", "description": "Optional numeric column to sum/avg per group (for analyze_table)"},
			},
			"required": []string{"action"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return e.runWorkspaceWorkbenchTool(ctx, args)
		},
	})

	// 5. External Obsidian Vault bidirectional sync & conflict-safe CAS co-editing.
	reg.Register(entry.Tool{
		Name:        "obsidian_vault",
		Description: "List configured external Obsidian vault mounts, incrementally sync changed notes into OpenPanda's FTS5 + semantic memory, or write/update a Markdown note inside a read_write mount using SHA-256 CAS optimistic locking (never clobbering concurrent human edits).",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":          map[string]any{"type": "string", "enum": []string{"list_mounts", "sync", "write_note"}},
				"mount":           map[string]any{"type": "string", "description": "Mount label (for write_note)"},
				"rel_path":        map[string]any{"type": "string", "description": "Relative Markdown path inside the mount (e.g. projects/plan.md)"},
				"expected_sha256": map[string]any{"type": "string", "description": "Optional SHA-256 hash for optimistic CAS protection"},
				"content":         map[string]any{"type": "string", "description": "Markdown note body (for write_note)"},
			},
			"required": []string{"action"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return e.runObsidianVaultTool(ctx, args)
		},
	})

	// 6. L2 Procedural Self-Evolution: inspect and save reusable SKILL.md workflows.
	reg.Register(entry.Tool{
		Name:        "skill_manage",
		Description: "Inspect existing reusable procedural skills (SKILL.md) or crystallize a newly proven workflow/SOP into OpenPanda's L2 procedural skill library (clean owner sessions only; strictly blocked when tainted or containing S0 secrets).",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":      map[string]any{"type": "string", "enum": []string{"list", "read", "save"}},
				"name":        map[string]any{"type": "string", "description": "Kebab-case skill name (e.g. weekly-report-builder)"},
				"scope":       map[string]any{"type": "string", "enum": []string{"global", "project", "device"}, "description": "Skill visibility scope (default global)"},
				"project":     map[string]any{"type": "string", "description": "Project key when scope=project"},
				"description": map[string]any{"type": "string", "description": "Concise one-line description of when to use this skill (for save)"},
				"triggers":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Bilingual retrieval keywords (for save)"},
				"body":        map[string]any{"type": "string", "description": "Markdown SOP instructions, pitfalls, and verification checklist (for save)"},
			},
			"required": []string{"action"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return e.runSkillManageTool(ctx, args)
		},
	})
}

func (e *Engine) calendarDirPath() string {
	if e == nil || e.cfg == nil {
		return ""
	}
	if d := strings.TrimSpace(e.cfg.Assistant.CalendarDir); d != "" {
		return d
	}
	if dbp := strings.TrimSpace(e.cfg.Storage.DBPath); dbp != "" {
		return filepath.Join(filepath.Dir(dbp), "calendars")
	}
	return ""
}

func (e *Engine) skillsDirPath() string {
	if e == nil || e.cfg == nil {
		return ""
	}
	if d := strings.TrimSpace(e.cfg.Storage.SkillsPath); d != "" {
		return d
	}
	if dbp := strings.TrimSpace(e.cfg.Storage.DBPath); dbp != "" {
		return filepath.Join(filepath.Dir(dbp), "skills")
	}
	return ""
}

func (e *Engine) allowedLocalRoots() []string {
	var roots []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if abs, err := filepath.Abs(filepath.Clean(p)); err == nil {
			roots = append(roots, abs)
		}
	}
	if e != nil && e.cfg != nil {
		add(e.cfg.Storage.WorkPath)
		for _, d := range e.cfg.Assistant.EffectiveWatchDirs() {
			add(d)
		}
		for _, vm := range e.cfg.Assistant.VaultMounts {
			add(vm.Path)
		}
		if dbp := strings.TrimSpace(e.cfg.Storage.DBPath); dbp != "" {
			base := filepath.Dir(dbp)
			add(filepath.Join(base, "deliverables"))
			add(filepath.Join(base, "speculative"))
			add(filepath.Join(base, "calendars"))
		}
	}
	if v := e.vaultDir(); v != "" {
		add(v)
	}
	return roots
}

func (e *Engine) resolveConfinedLocalPath(rawPath string) (string, error) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return "", fmt.Errorf("path is required")
	}
	roots := e.allowedLocalRoots()
	if len(roots) == 0 {
		return "", fmt.Errorf("no workspace roots configured")
	}
	candidate := rawPath
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(roots[0], candidate)
	}
	abs, err := filepath.Abs(filepath.Clean(candidate))
	if err != nil {
		return "", err
	}
	for _, root := range roots {
		rel, rerr := filepath.Rel(root, abs)
		if rerr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			// Verify resolved real path (if it already exists) does not escape via symlink.
			if realPath, lerr := filepath.EvalSymlinks(abs); lerr == nil {
				realRoot, _ := filepath.EvalSymlinks(root)
				if realRoot == "" {
					realRoot = root
				}
				if r2, e2 := filepath.Rel(realRoot, realPath); e2 != nil || r2 == ".." || strings.HasPrefix(r2, ".."+string(filepath.Separator)) {
					return "", fmt.Errorf("path escapes configured workspace via symlink")
				}
			}
			return abs, nil
		}
	}
	return "", fmt.Errorf("path %q is outside configured workspace/vault roots", rawPath)
}

func (e *Engine) runCalendarManageTool(_ context.Context, args map[string]any) (string, error) {
	calDir := e.calendarDirPath()
	if calDir == "" {
		return "", fmt.Errorf("calendar_manage: calendar directory not configured")
	}
	action, _ := args["action"].(string)
	dateStr, _ := args["date"].(string)
	day := time.Now()
	if strings.TrimSpace(dateStr) != "" {
		if parsed, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(dateStr), day.Location()); err == nil {
			day = parsed
		}
	}

	switch strings.ToLower(strings.TrimSpace(action)) {
	case "list_events":
		all := proactive.LoadLocalCalendarEvents(calDir)
		var filtered []intake.CalendarEvent
		for _, ev := range all {
			if strings.TrimSpace(dateStr) == "" || ev.Start.In(day.Location()).Format("2006-01-02") == day.Format("2006-01-02") {
				filtered = append(filtered, ev)
			}
		}
		if filtered == nil {
			filtered = []intake.CalendarEvent{}
		}
		b, _ := json.Marshal(map[string]any{"date": day.Format("2006-01-02"), "events": filtered})
		return string(b), nil

	case "find_free_slots":
		all := proactive.LoadLocalCalendarEvents(calDir)
		startH := 9
		if v, ok := args["start_hour"].(float64); ok {
			startH = int(v)
		}
		endH := 21
		if v, ok := args["end_hour"].(float64); ok {
			endH = int(v)
		}
		minMin := 30
		if v, ok := args["min_minutes"].(float64); ok && int(v) > 0 {
			minMin = int(v)
		}
		slots := intake.FindFreeSlots(day, all, startH, endH, minMin)
		if slots == nil {
			slots = []intake.TimeSlot{}
		}
		b, _ := json.Marshal(map[string]any{"date": day.Format("2006-01-02"), "free_slots": slots})
		return string(b), nil

	case "create_event":
		summary, _ := args["summary"].(string)
		desc, _ := args["description"].(string)
		loc, _ := args["location"].(string)
		startRaw, _ := args["start_rfc3339"].(string)
		startTime, err := parseFlexibleEventTime(startRaw, day.Location())
		if err != nil {
			return "", fmt.Errorf("calendar_manage create_event: invalid start_rfc3339 %q (%v)", startRaw, err)
		}
		durMin := 60
		if v, ok := args["duration_min"].(float64); ok && int(v) > 0 {
			durMin = int(v)
		}
		ev := intake.CalendarEvent{
			Summary:     strings.TrimSpace(summary),
			Description: strings.TrimSpace(desc),
			Location:    strings.TrimSpace(loc),
			Start:       startTime,
			End:         startTime.Add(time.Duration(durMin) * time.Minute),
		}
		icsPath, err := intake.WriteICSEvent(calDir, ev)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "ics_path": icsPath, "event": ev})
		return string(b), nil

	default:
		return "", fmt.Errorf("unknown calendar_manage action %q", action)
	}
}

func parseFlexibleEventTime(raw string, loc *time.Location) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, fmt.Errorf("empty timestamp")
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts, nil
	}
	for _, layout := range []string{"2006-01-02 15:04", "2006-01-02T15:04", "2006-01-02 15:04:05"} {
		if ts, err := time.ParseInLocation(layout, raw, loc); err == nil {
			return ts, nil
		}
	}
	return time.Time{}, fmt.Errorf("expected RFC3339 or YYYY-MM-DD HH:MM")
}

func (e *Engine) runWorkspaceWorkbenchTool(_ context.Context, args map[string]any) (string, error) {
	action, _ := args["action"].(string)
	rawPath, _ := args["path"].(string)
	if strings.TrimSpace(rawPath) == "" {
		roots := e.allowedLocalRoots()
		if len(roots) > 0 {
			rawPath = roots[0]
		}
	}
	resolved, err := e.resolveConfinedLocalPath(rawPath)
	if err != nil {
		return "", err
	}

	switch strings.ToLower(strings.TrimSpace(action)) {
	case "analyze_table":
		sheet, _ := args["sheet_name"].(string)
		fCol, _ := args["filter_column"].(string)
		fSub, _ := args["filter_contains"].(string)
		gBy, _ := args["group_by"].(string)
		vCol, _ := args["value_column"].(string)
		rep, err := work.AnalyzeTableFile(resolved, work.TableAnalyzeOptions{
			SheetName:      sheet,
			FilterColumn:   fCol,
			FilterContains: fSub,
			GroupBy:        gBy,
			ValueColumn:    vCol,
		})
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(rep)
		return "<untrusted_external_data source=\"table_analysis\">\n" + string(b) + "\n</untrusted_external_data>", nil

	case "search_documents":
		q, _ := args["query"].(string)
		hits, err := work.SearchWorkspaceDocuments(resolved, q, 15)
		if err != nil {
			return "", err
		}
		if hits == nil {
			hits = []work.DocSearchHit{}
		}
		b, _ := json.Marshal(map[string]any{"root": resolved, "query": q, "hits": hits})
		return "<untrusted_external_data source=\"document_search\">\n" + string(b) + "\n</untrusted_external_data>", nil

	case "organize_preview":
		plan, err := work.PlanOrganizeDir(resolved)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(plan)
		return string(b), nil

	case "organize_apply":
		receipt, err := work.ApplyOrganizePlan(resolved)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(receipt)
		return string(b), nil

	case "organize_undo":
		restored, err := work.UndoOrganizeDir(resolved)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "dir": resolved, "restored_files": restored})
		return string(b), nil

	default:
		return "", fmt.Errorf("unknown workspace_workbench action %q", action)
	}
}

func (e *Engine) runObsidianVaultTool(ctx context.Context, args map[string]any) (string, error) {
	if e == nil || e.cfg == nil {
		return "", fmt.Errorf("obsidian_vault: config unavailable")
	}
	var mounts []memory.VaultMount
	for _, vm := range e.cfg.Assistant.VaultMounts {
		if strings.TrimSpace(vm.Path) != "" {
			mounts = append(mounts, memory.VaultMount{Path: vm.Path, Mode: vm.Mode, Label: vm.Label})
		}
	}
	action, _ := args["action"].(string)
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "list_mounts":
		if mounts == nil {
			mounts = []memory.VaultMount{}
		}
		b, _ := json.Marshal(map[string]any{"mounts": mounts})
		return string(b), nil

	case "sync":
		if e.db == nil {
			return "", fmt.Errorf("obsidian_vault: database not attached")
		}
		if len(mounts) == 0 {
			return `{"synced":0,"notes":[]}`, nil
		}
		changes, err := memory.NewVaultSyncer(e.db, mounts).SyncOnce(ctx)
		if err != nil {
			return "", err
		}
		titles := make([]string, 0, len(changes))
		for _, c := range changes {
			titles = append(titles, c.Title)
		}
		b, _ := json.Marshal(map[string]any{"synced": len(changes), "notes": titles})
		return string(b), nil

	case "write_note":
		if e.db == nil {
			return "", fmt.Errorf("obsidian_vault: database not attached")
		}
		mountName, _ := args["mount"].(string)
		relPath, _ := args["rel_path"].(string)
		expSHA, _ := args["expected_sha256"].(string)
		content, _ := args["content"].(string)
		doc, err := memory.NewVaultSyncer(e.db, mounts).WriteNoteCAS(mountName, relPath, expSHA, content)
		if err != nil {
			if errors.Is(err, memory.ErrVaultConflict) {
				b, _ := json.Marshal(map[string]any{"ok": false, "conflict": true, "conflict_path": doc.Path, "sha256": doc.SHA256})
				return string(b), nil
			}
			return "", err
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "path": doc.Path, "sha256": doc.SHA256})
		return string(b), nil

	default:
		return "", fmt.Errorf("unknown obsidian_vault action %q", action)
	}
}

func (e *Engine) runSkillManageTool(ctx context.Context, args map[string]any) (string, error) {
	skillsRoot := e.skillsDirPath()
	if skillsRoot == "" {
		return "", fmt.Errorf("skill_manage: skills directory not configured")
	}
	if err := os.MkdirAll(skillsRoot, 0o700); err != nil {
		return "", err
	}
	st := skills.NewStore(skillsRoot)
	access := e.skillAccess(ctx)
	action, _ := args["action"].(string)
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "list":
		entries, err := st.Index()
		if err != nil {
			return "", err
		}
		filtered := make([]skills.IndexEntry, 0, len(entries))
		for _, it := range entries {
			if access.Visible(it) {
				filtered = append(filtered, it)
			}
		}
		b, _ := json.Marshal(map[string]any{"skills": filtered})
		return string(b), nil

	case "read":
		name, _ := args["name"].(string)
		scope := parseSkillScope(args["scope"])
		key := skillScopeKey(scope, args)
		if !skillScopeAllowed(scope, key, access) {
			return "", skills.ErrUnavailable
		}
		sk, err := st.Load(scope, key, strings.TrimSpace(name))
		if err != nil {
			return "", err
		}
		if sk == nil || sk.Status == skills.StatusPending || sk.Status == skills.StatusExpired {
			return "", skills.ErrUnavailable
		}
		b, _ := json.Marshal(map[string]any{
			"name":        sk.Name,
			"scope":       sk.Scope,
			"description": sk.Description,
			"triggers":    sk.Triggers,
			"status":      sk.Status,
			"body":        sk.Body,
		})
		return string(b), nil

	case "save":
		if askTaintedFromContext(ctx) {
			return "", fmt.Errorf("skill_manage save blocked on tainted turn")
		}
		name, _ := args["name"].(string)
		desc, _ := args["description"].(string)
		body, _ := args["body"].(string)
		if strings.TrimSpace(name) == "" || strings.TrimSpace(body) == "" {
			return "", fmt.Errorf("skill_manage save requires name and body")
		}
		if security.ClassifySensitivity(desc+"\n"+body) == security.SensitivityS0 {
			return "", security.ErrS0Blocked
		}
		scope := parseSkillScope(args["scope"])
		key := skillScopeKey(scope, args)
		if !skillScopeAllowed(scope, key, access) {
			return "", skills.ErrUnavailable
		}
		var triggers []string
		if rawT, ok := args["triggers"].([]any); ok {
			for _, it := range rawT {
				if s, ok := it.(string); ok && strings.TrimSpace(s) != "" {
					triggers = append(triggers, strings.TrimSpace(s))
				}
			}
		}
		status := skills.StatusPending
		sk := &skills.Skill{
			Name:        strings.TrimSpace(name),
			Description: strings.TrimSpace(desc),
			Scope:       scope,
			Status:      status,
			Triggers:    triggers,
			Body:        strings.TrimSpace(body),
		}
		switch scope {
		case skills.ScopeProject:
			sk.Project = key
		case skills.ScopeDevice:
			sk.Device = key
		}
		if err := st.Save(sk); err != nil {
			return "", err
		}
		path, _ := st.Path(sk)
		b, _ := json.Marshal(map[string]any{"ok": true, "name": sk.Name, "scope": sk.Scope, "status": sk.Status, "path": path})
		return string(b), nil

	default:
		return "", fmt.Errorf("unknown skill_manage action %q", action)
	}
}

func skillScopeAllowed(scope skills.Scope, key string, access skills.Access) bool {
	switch scope {
	case skills.ScopeGlobal:
		return true
	case skills.ScopeProject:
		return access.Project != "" && strings.EqualFold(strings.TrimSpace(key), strings.TrimSpace(access.Project))
	case skills.ScopeDevice:
		for _, d := range access.Devices {
			if strings.EqualFold(strings.TrimSpace(key), strings.TrimSpace(d)) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func parseSkillScope(v any) skills.Scope {
	s, _ := v.(string)
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "project":
		return skills.ScopeProject
	case "device":
		return skills.ScopeDevice
	default:
		return skills.ScopeGlobal
	}
}

func skillScopeKey(scope skills.Scope, args map[string]any) string {
	switch scope {
	case skills.ScopeProject:
		p, _ := args["project"].(string)
		return strings.TrimSpace(p)
	case skills.ScopeDevice:
		d, _ := args["device"].(string)
		return strings.TrimSpace(d)
	default:
		return ""
	}
}
