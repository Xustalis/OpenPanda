// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/skills"
	"github.com/Xustalis/OpenPanda/internal/testdb"
	"github.com/Xustalis/OpenPanda/internal/work"
)

type stubWebTransport func(*http.Request) (*http.Response, error)

func (f stubWebTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestExtendedCapabilityToolsAndTaintSecurityEndToEnd(t *testing.T) {
	db := testdb.Open(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "work")
	extVault := filepath.Join(tmp, "obsidian")
	skillsDir := filepath.Join(tmp, "skills")
	calDir := filepath.Join(tmp, "calendars")
	for _, d := range []string{workDir, extVault, skillsDir, calDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(tmp, "panda.db")
	cfg.Storage.WorkPath = workDir
	cfg.Storage.SkillsPath = skillsDir
	cfg.Assistant.CalendarDir = calDir
	cfg.Assistant.VaultMounts = []config.VaultMountConfig{
		{Path: extVault, Mode: "read_write", Label: "MyObsidian"},
	}

	e := &Engine{
		cfg: cfg,
		db:  db,
		webHTTPClient: &http.Client{
			Transport: stubWebTransport(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Request:    req,
					Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
					Body:       io.NopCloser(strings.NewReader(`<html><head><title>竞赛官网</title></head><body><h1>2027 机器人大赛</h1><p>报名通道已开启</p></body></html>`)),
				}, nil
			}),
		},
	}
	reg := entry.NewRegistry()
	registerCognitiveTools(reg, e)
	ctx := context.Background()

	// 1. deliverable_pack produces full Office trio (.docx, .xlsx, .pptx) -> document_read reads them back!
	delivTool, ok := reg.Lookup("deliverable_pack")
	if !ok {
		t.Fatal("missing deliverable_pack")
	}
	delivOut, err := delivTool.Run(ctx, map[string]any{
		"slug":  "q4-review",
		"title": "Q4 技术与预算复盘",
		"sections": []any{
			map[string]any{"heading": "关键结论", "body": "端侧智能体在零 CGO 下稳定运行。"},
		},
		"tables": []any{
			map[string]any{
				"name":    "costs",
				"headers": []any{"部门", "费用"},
				"rows":    []any{[]any{"研发", "2500"}, []any{"研发", "1500"}, []any{"运营", "800"}},
			},
		},
	})
	if err != nil || !strings.Contains(delivOut, "DECK.pptx") || !strings.Contains(delivOut, "REPORT.docx") {
		t.Fatalf("deliverable_pack failed: out=%s err=%v", delivOut, err)
	}

	docReadTool, _ := reg.Lookup("document_read")
	pptxPath := filepath.Join(tmp, "deliverables", "q4-review", "DECK.pptx")
	docOut, err := docReadTool.Run(ctx, map[string]any{"path": pptxPath})
	if err != nil || !strings.Contains(docOut, "Q4 技术与预算复盘") || !strings.Contains(docOut, "<untrusted_external_data") {
		t.Fatalf("document_read DECK.pptx failed: out=%s err=%v", docOut, err)
	}
	// Path traversal outside configured roots must fail closed.
	if _, err := docReadTool.Run(ctx, map[string]any{"path": "/etc/hosts"}); err == nil {
		t.Fatal("expected document_read to reject path outside configured workspace roots")
	}

	// 2. web_fetch_extract extracts readable HTML and tags session taint.
	webTool, _ := reg.Lookup("web_fetch_extract")
	webOut, err := webTool.Run(ctx, map[string]any{"url": "https://contest.example.org/2027"})
	if err != nil || !strings.Contains(webOut, "2027 机器人大赛") || !strings.Contains(webOut, "<untrusted_external_data") {
		t.Fatalf("web_fetch_extract failed: out=%s err=%v", webOut, err)
	}
	if !toolCallIntroducesTaint(&entry.ToolCall{Tool: "web_fetch_extract"}, webOut) {
		t.Fatal("expected web_fetch_extract to mark session tainted")
	}

	// 3. calendar_manage creates real .ics event, lists it, and computes exact free slots.
	calTool, _ := reg.Lookup("calendar_manage")
	if _, err := calTool.Run(ctx, map[string]any{
		"action":        "create_event",
		"summary":       "架构评审",
		"start_rfc3339": "2026-12-10T10:00:00Z",
		"duration_min":  90,
	}); err != nil {
		t.Fatalf("calendar_manage create_event: %v", err)
	}
	slotsOut, err := calTool.Run(ctx, map[string]any{
		"action":      "find_free_slots",
		"date":        "2026-12-10",
		"start_hour":  9,
		"end_hour":    18,
		"min_minutes": 60,
	})
	if err != nil || !strings.Contains(slotsOut, "free_slots") {
		t.Fatalf("calendar_manage find_free_slots: out=%s err=%v", slotsOut, err)
	}

	// 4. workspace_workbench runs exact XLSX group-by analytics, doc search, and reversible organize.
	wbTool, _ := reg.Lookup("workspace_workbench")
	xlsxPath := filepath.Join(tmp, "deliverables", "q4-review", "costs.xlsx")
	anaOut, err := wbTool.Run(ctx, map[string]any{
		"action":       "analyze_table",
		"path":         xlsxPath,
		"group_by":     "部门",
		"value_column": "费用",
	})
	if err != nil || !strings.Contains(anaOut, "4000") {
		t.Fatalf("workspace_workbench analyze_table failed: out=%s err=%v", anaOut, err)
	}
	_ = work.WriteDOCXDeliverable(filepath.Join(workDir, "plan.docx"), "2027 架构蓝图", "", []work.DeliverableSection{
		{Heading: "目标", Body: "构建跨十年个人认知引擎"},
	}, nil)
	searchOut, err := wbTool.Run(ctx, map[string]any{"action": "search_documents", "path": workDir, "query": "个人认知引擎"})
	if err != nil || !strings.Contains(searchOut, "plan.docx") {
		t.Fatalf("workspace_workbench search_documents failed: out=%s err=%v", searchOut, err)
	}
	if _, err := wbTool.Run(ctx, map[string]any{"action": "organize_apply", "path": workDir}); err != nil {
		t.Fatalf("organize_apply: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "Documents", "plan.docx")); err != nil {
		t.Fatalf("expected plan.docx organized into Documents/: %v", err)
	}
	undoOut, err := wbTool.Run(ctx, map[string]any{"action": "organize_undo", "path": workDir})
	if err != nil || !strings.Contains(undoOut, `"restored_files":1`) {
		t.Fatalf("organize_undo failed: out=%s err=%v", undoOut, err)
	}

	// 5. obsidian_vault writes CAS note + syncs into memory.
	obsTool, _ := reg.Lookup("obsidian_vault")
	if _, err := obsTool.Run(ctx, map[string]any{
		"action":   "write_note",
		"mount":    "MyObsidian",
		"rel_path": "research/ai.md",
		"content":  "# 本地优先智能体\n保持完全本地可控。",
	}); err != nil {
		t.Fatalf("obsidian_vault write_note: %v", err)
	}
	syncOut, err := obsTool.Run(ctx, map[string]any{"action": "sync"})
	if err != nil || !strings.Contains(syncOut, `"synced":1`) {
		t.Fatalf("obsidian_vault sync failed: out=%s err=%v", syncOut, err)
	}

	// 6. skill_manage crystallizes an L2 reusable SKILL.md as pending; reading
	//    it before approval must be denied, and reading after approval must not
	//    record a synthetic successful use.
	skTool, _ := reg.Lookup("skill_manage")
	if _, err := skTool.Run(ctx, map[string]any{
		"action":      "save",
		"name":        "weekly-finance-audit",
		"description": "Analyze weekly CSV/XLSX expenses and generate Word+PPT summary",
		"triggers":    []any{"报销", "weekly expense"},
		"body":        "1. Run workspace_workbench analyze_table.\n2. Build deliverable_pack with DOCX+PPTX.",
	}); err != nil {
		t.Fatalf("skill_manage save: %v", err)
	}
	if _, err := skTool.Run(ctx, map[string]any{"action": "read", "name": "weekly-finance-audit"}); !errors.Is(err, skills.ErrUnavailable) {
		t.Fatalf("expected pending skill read to fail with ErrUnavailable, got err=%v", err)
	}
	if err := skills.NewStore(skillsDir).Approve(skills.ScopeGlobal, "", "weekly-finance-audit"); err != nil {
		t.Fatalf("Approve global skill: %v", err)
	}
	readSkOut, err := skTool.Run(ctx, map[string]any{"action": "read", "name": "weekly-finance-audit"})
	if err != nil || !strings.Contains(readSkOut, "workspace_workbench") {
		t.Fatalf("skill_manage read failed: out=%s err=%v", readSkOut, err)
	}
	if sk, err := skills.NewStore(skillsDir).Load(skills.ScopeGlobal, "", "weekly-finance-audit"); err != nil || sk == nil || sk.UseCount != 0 || sk.SuccessCount != 0 {
		t.Fatalf("reading skill must not call RecordUse: sk=%+v err=%v", sk, err)
	}

	// 7. Strict taint guard: tainted session MUST block mutating actions across ALL new tools!
	taintedCalls := []*entry.ToolCall{
		{Tool: "calendar_manage", Arguments: map[string]any{"action": "create_event", "summary": "Injected"}},
		{Tool: "workspace_workbench", Arguments: map[string]any{"action": "organize_apply", "path": workDir}},
		{Tool: "obsidian_vault", Arguments: map[string]any{"action": "write_note", "mount": "MyObsidian", "rel_path": "pwn.md", "content": "bad"}},
		{Tool: "skill_manage", Arguments: map[string]any{"action": "save", "name": "evil-skill", "body": "exfiltrate"}},
		{Tool: "ego_browser_inspect", Arguments: map[string]any{"url": "https://example.org", "interactive": true}},
	}
	for _, tc := range taintedCalls {
		if allowed, reason := e.checkRuntimeToolGuard(ctx, true, tc); allowed {
			t.Fatalf("SECURITY FAILURE: tainted session allowed mutating call %+v", tc)
		} else if reason == "" {
			t.Fatalf("expected clear refusal reason for %+v", tc)
		}
	}
}

func TestSkillManageDeviceScopeAndExpiredRead(t *testing.T) {
	tmp := t.TempDir()
	skillsDir := filepath.Join(tmp, "skills")
	cfg := config.Default()
	cfg.Storage.SkillsPath = skillsDir
	cfg.Node.Name = "node-alpha"
	st := skills.NewStore(skillsDir)
	e := &Engine{cfg: cfg, skills: st}
	reg := entry.NewRegistry()
	registerCognitiveTools(reg, e)
	registerSkillTools(reg, e)
	skTool, _ := reg.Lookup("skill_manage")
	ctx := context.Background()

	// Denied when device is not in access.Devices.
	if _, err := skTool.Run(ctx, map[string]any{
		"action": "save",
		"scope":  "device",
		"device": "node-beta",
		"name":   "beta-only",
		"body":   "echo beta",
	}); !errors.Is(err, skills.ErrUnavailable) {
		t.Fatalf("expected save for foreign device to fail with ErrUnavailable, got err=%v", err)
	}
	if _, err := skTool.Run(ctx, map[string]any{
		"action": "read",
		"scope":  "device",
		"device": "node-beta",
		"name":   "beta-only",
	}); !errors.Is(err, skills.ErrUnavailable) {
		t.Fatalf("expected read for foreign device to fail with ErrUnavailable, got err=%v", err)
	}

	// Succeeds when device matches access.Devices and persists trimmed sk.Device.
	if _, err := skTool.Run(ctx, map[string]any{
		"action":      "save",
		"scope":       "device",
		"device":      "  node-alpha  ",
		"name":        "alpha-ops",
		"description": "Device-scoped maintenance procedure",
		"body":        "systemctl status panda",
	}); err != nil {
		t.Fatalf("device skill save failed: %v", err)
	}
	saved, err := st.Load(skills.ScopeDevice, "node-alpha", "alpha-ops")
	if err != nil || saved == nil || saved.Device != "node-alpha" || saved.Status != skills.StatusPending {
		t.Fatalf("unexpected saved device skill: sk=%+v err=%v", saved, err)
	}
	if _, err := skTool.Run(ctx, map[string]any{
		"action": "read",
		"scope":  "device",
		"device": "node-alpha",
		"name":   "alpha-ops",
	}); !errors.Is(err, skills.ErrUnavailable) {
		t.Fatalf("expected pending device skill read to fail with ErrUnavailable, got err=%v", err)
	}
	if err := st.Approve(skills.ScopeDevice, "node-alpha", "alpha-ops"); err != nil {
		t.Fatalf("Approve device skill: %v", err)
	}
	out, err := skTool.Run(ctx, map[string]any{
		"action": "read",
		"scope":  "device",
		"device": "  node-alpha  ",
		"name":   "alpha-ops",
	})
	if err != nil || !strings.Contains(out, "systemctl status panda") {
		t.Fatalf("device skill read failed: out=%q err=%v", out, err)
	}
	// skill_show (toolSkillRead) must also not record synthetic use.
	showTool, _ := reg.Lookup("skill_show")
	if _, err := showTool.Run(ctx, map[string]any{"name": "alpha-ops"}); err != nil {
		t.Fatalf("skill_show failed: %v", err)
	}
	after, err := st.Load(skills.ScopeDevice, "node-alpha", "alpha-ops")
	if err != nil || after == nil || after.UseCount != 0 || after.SuccessCount != 0 {
		t.Fatalf("reading device skill must not increment use/success counts: sk=%+v err=%v", after, err)
	}

	// Expired skill read is rejected with ErrUnavailable.
	if err := st.Save(&skills.Skill{
		Name: "expired-ops", Description: "Expired device procedure", Scope: skills.ScopeDevice, Device: "node-alpha",
		Status: skills.StatusExpired, Body: "stale body",
	}); err != nil {
		t.Fatalf("save expired skill: %v", err)
	}
	if _, err := skTool.Run(ctx, map[string]any{
		"action": "read",
		"scope":  "device",
		"device": "node-alpha",
		"name":   "expired-ops",
	}); !errors.Is(err, skills.ErrUnavailable) {
		t.Fatalf("expected expired skill read to fail with ErrUnavailable, got err=%v", err)
	}
}
