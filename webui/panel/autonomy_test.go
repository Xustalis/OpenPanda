// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/decision"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestAssistantAutonomyEndpoints(t *testing.T) {
	db := testdb.Open(t)
	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(tmp, "panda.db")
	cfg.Storage.MemoryPath = filepath.Join(tmp, "memory")
	cfg.Models = []config.ModelConfig{{Name: "fast", Model: "fast-model"}, {Name: "primary", Model: "test-model"}}

	configPath := filepath.Join(tmp, "config.yaml")
	if err := os.WriteFile(configPath, []byte("# keep this comment\nmodel:\n  model: test-model\n  api_key: \"{{SECRET_7v0e4g6i}}\"\nmodels:\n  - name: fast\n    model: fast-model\n  - name: primary\n    model: test-model\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	h := New(Deps{DB: db, Cfg: cfg, ConfigPath: configPath, Token: "test-token"})
	auth := func(req *http.Request) *http.Request {
		req.Header.Set("Authorization", "Bearer test-token")
		return req
	}
	get := func(path string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, auth(httptest.NewRequest(http.MethodGet, path, nil)))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("GET %s body is not JSON: %v", path, err)
		}
		return out
	}
	put := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, auth(httptest.NewRequest(http.MethodPut, "/api/assistant/autonomy", bytes.NewBufferString(body))))
		return rec
	}

	// A node that never configured autonomy still answers, with the vocabulary
	// the form needs to build a first slot. The default is now tempo=light, so
	// the initial state is enabled; an explicit off is what disables it.
	initial := get("/api/assistant/autonomy")
	if initial["enabled"] != true {
		t.Fatalf("initial enabled = %v, want true (default tempo light)", initial["enabled"])
	}
	if initial["tempo"] != "light" {
		t.Errorf("initial tempo = %v, want light", initial["tempo"])
	}
	for _, key := range []string{"purposes", "levels", "buckets", "action_classes", "models", "grants", "slots"} {
		if _, ok := initial[key]; !ok {
			t.Errorf("response has no %q: %v", key, initial)
		}
	}
	classes, _ := initial["action_classes"].([]any)
	if len(classes) != len(defense.BuiltinActionClasses) {
		t.Fatalf("action_classes = %v, want every registered class", classes)
	}

	// An execute slot without its Grant is reported as what it will do: draft.
	body := `{"enabled":true,"slots":[{"purpose":"code_fix","model":"","level":"execute","allowed_actions":["fs.write.worktree","test.run"],"bucket":"work","daily_limit_tokens":100000,"active_hours":"09:00-23:00"}]}`
	rec := put(body)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT autonomy status=%d body=%s", rec.Code, rec.Body.String())
	}
	saved := get("/api/assistant/autonomy")
	if saved["enabled"] != true {
		t.Fatalf("saved enabled = %v", saved["enabled"])
	}
	slots, _ := saved["slots"].([]any)
	if len(slots) != 1 {
		t.Fatalf("slots = %v", slots)
	}
	slot, _ := slots[0].(map[string]any)
	if slot["effective_level"] != "draft" {
		t.Fatalf("effective_level = %v, want draft without a grant", slot["effective_level"])
	}
	missing, _ := slot["missing_grants"].([]any)
	if len(missing) != 2 || missing[0] != "fs.write.worktree" {
		t.Fatalf("missing_grants = %v", slot["missing_grants"])
	}

	// The schedule is persisted to config.yaml, comments and all.
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !strings.Contains(string(raw), "# keep this comment") || !strings.Contains(string(raw), "autonomy:") {
		t.Fatalf("config.yaml not updated in place:\n%s", raw)
	}
	reloaded, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if !reloaded.Assistant.Autonomy.Enabled || len(reloaded.Assistant.Autonomy.Slots) != 1 ||
		reloaded.Assistant.Autonomy.Slots[0].Purpose != "code_fix" {
		t.Fatalf("reloaded autonomy = %+v", reloaded.Assistant.Autonomy)
	}

	// With the Grant in place the slot runs at its configured level.
	grants := defense.NewGrantStore(db)
	for _, action := range []string{"fs.write.worktree", "test.run"} {
		if _, err := grants.CreateUserGrant(context.Background(), action, "{}", time.Hour, "user_confirmed"); err != nil {
			t.Fatalf("grant %s: %v", action, err)
		}
	}
	slots, _ = get("/api/assistant/autonomy")["slots"].([]any)
	slot, _ = slots[0].(map[string]any)
	if slot["effective_level"] != "execute" {
		t.Fatalf("effective_level with grants = %v, want execute", slot["effective_level"])
	}
	if missing, _ := slot["missing_grants"].([]any); len(missing) != 0 {
		t.Fatalf("missing_grants with grants = %v", missing)
	}

	// A schedule the server would refuse is refused here too.
	if rec := put(`{"enabled":true,"slots":[{"purpose":"do_everything","level":"execute","bucket":"work"}]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid purpose: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := put(`{"enabled":true,"slots":[{"purpose":"code_fix","level":"execute","allowed_actions":["rm.rf"],"bucket":"work"}]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unregistered action: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Smart NL policy interpret previews changes without mutating config, and
	// applying the returned policy synthesizes valid slots end-to-end.
	interpReq := auth(httptest.NewRequest(http.MethodPost, "/api/assistant/autonomy/interpret", bytes.NewBufferString(`{"text":"晚上11点后别打扰，每天10万token，允许发散思考和跑测试"}`)))
	interpRec := httptest.NewRecorder()
	h.ServeHTTP(interpRec, interpReq)
	if interpRec.Code != http.StatusOK {
		t.Fatalf("interpret status=%d body=%s", interpRec.Code, interpRec.Body.String())
	}
	var interp map[string]any
	if err := json.Unmarshal(interpRec.Body.Bytes(), &interp); err != nil {
		t.Fatal(err)
	}
	polBytes, _ := json.Marshal(map[string]any{"policy": interp["policy"]})
	if rec := put(string(polBytes)); rec.Code != http.StatusOK {
		t.Fatalf("apply policy status=%d body=%s", rec.Code, rec.Body.String())
	}
	afterPolicy := get("/api/assistant/autonomy")
	synthSlots, _ := afterPolicy["slots"].([]any)
	if len(synthSlots) < 5 {
		t.Fatalf("expected synthesized slots from smart policy, got %d", len(synthSlots))
	}
}

func TestAssistantMindCarriesWeeklyReviewAndEgress(t *testing.T) {
	db := testdb.Open(t)
	cfg := config.Default()
	h := New(Deps{DB: db, Cfg: cfg, Token: "test-token"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/assistant/mind", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET mind status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("mind body is not JSON: %v", err)
	}
	for _, key := range []string{"weekly_review", "egress_summary"} {
		if _, ok := out[key]; !ok {
			t.Errorf("mind has no %q: %v", key, out)
		}
	}
}

func TestAutonomySchedulePreservesSavedTempoAndPools(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := config.Default()
	cfg.Models = []config.ModelConfig{{Name: "cheap", Model: "cheap-model"}, {Name: "primary", Model: "primary-model"}}
	if err := os.WriteFile(path, []byte("models:\n  - name: cheap\n    model: cheap-model\n  - name: primary\n    model: primary-model\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := &handler{cfg: cfg, cfgMu: &sync.RWMutex{}, configPath: path}
	for _, body := range []string{`{"tempo":"light","model_pools":{"fast":{"members":[{"model":"cheap"}]}}}`, `{"slots":[{"purpose":"dream","level":"draft","bucket":"organize"}]}`} {
		rec := httptest.NewRecorder()
		h.assistantSaveAutonomy(rec, httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body)))
		if rec.Code != 200 {
			t.Fatal(rec.Body.String())
		}
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []config.AutonomyConfig{cfg.Assistant.Autonomy, h.cfg.Assistant.Autonomy} {
		if a.Tempo != config.TempoLight || len(a.ModelPools["fast"].Members) != 1 || len(a.Slots) != 1 {
			t.Fatalf("lost setting: %+v", a)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "enabled: true") {
		t.Fatalf("legacy switch persisted: %v", err)
	}
}

func TestSingleModelAutonomyAllowsLightOnly(t *testing.T) {
	db := testdb.Open(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := config.Default()
	cfg.Models = []config.ModelConfig{{Name: "solo", Model: "solo-model"}}
	if err := os.WriteFile(path, []byte("# keep\nmodels:\n  - name: solo\n    model: solo-model\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := New(Deps{DB: db, Cfg: cfg, ConfigPath: path, Token: "test-token"})
	put := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/assistant/autonomy", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		h.ServeHTTP(rec, req)
		return rec
	}

	light := `{"policy":{"tempo":"light","capabilities":{"sensing":true,"thinking":false,"sandbox":false,"research":false},"active_hours":"","daily_budget_tier":"low","daily_budget":50000,"model_strategy":"auto","external_actions":false}}`
	if rec := put(light); rec.Code != http.StatusOK {
		t.Fatalf("single-model light rejected: status=%d body=%s", rec.Code, rec.Body.String())
	}
	balanced := strings.Replace(light, `"tempo":"light"`, `"tempo":"balanced"`, 1)
	rec := put(balanced)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "light") {
		t.Fatalf("single-model balanced must be guided back to light: status=%d body=%s", rec.Code, rec.Body.String())
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Assistant.Autonomy.Tempo != config.TempoLight {
		t.Fatalf("saved tempo = %q, want light", reloaded.Assistant.Autonomy.Tempo)
	}
}

func TestAssistantInterpretAutonomyNoChangesReturnsEmptyArray(t *testing.T) {
	db := testdb.Open(t)
	cfg := config.Default()
	cfg.Models = []config.ModelConfig{{Name: "fast", Model: "fast-model"}, {Name: "primary", Model: "primary-model"}}
	h := New(Deps{DB: db, Cfg: cfg, Token: "test-token"})
	req := httptest.NewRequest(http.MethodPost, "/api/assistant/autonomy/interpret", bytes.NewBufferString(`{"text":"随便说点什么"}`))
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := strings.TrimSpace(string(out["changes"])); got != "[]" {
		t.Fatalf("changes = %s, want [] (never null)", got)
	}
	if got := strings.TrimSpace(string(out["summary"])); got == "null" || !strings.HasPrefix(got, "[") {
		t.Fatalf("summary = %s, want array", got)
	}
}

func TestAutonomyPolicyBudgetRoundTripsExactly(t *testing.T) {
	db := testdb.Open(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := config.Default()
	cfg.Models = []config.ModelConfig{{Name: "fast", Model: "fast-model"}, {Name: "primary", Model: "primary-model"}}
	if err := os.WriteFile(path, []byte("models:\n  - name: fast\n    model: fast-model\n  - name: primary\n    model: primary-model\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := New(Deps{DB: db, Cfg: cfg, ConfigPath: path, Token: "test-token"})
	for _, tc := range []struct {
		budget int64
		tier   string
	}{
		{50_000, config.BudgetTierLow},
		{200_000, config.BudgetTierStandard},
		{800_000, config.BudgetTierHigh},
	} {
		policy := map[string]any{
			"tempo":             "abundant",
			"capabilities":      map[string]bool{"sensing": true, "thinking": true, "sandbox": true, "research": true},
			"active_hours":      "",
			"daily_budget_tier": "custom",
			"daily_budget":      tc.budget,
			"model_strategy":    "auto",
			"external_actions":  false,
		}
		body, _ := json.Marshal(map[string]any{"policy": policy})
		req := httptest.NewRequest(http.MethodPut, "/api/assistant/autonomy", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("budget %d status=%d body=%s", tc.budget, rec.Code, rec.Body.String())
		}
		var out struct {
			Policy struct {
				DailyBudget     int64  `json:"daily_budget"`
				DailyBudgetTier string `json:"daily_budget_tier"`
			} `json:"policy"`
			Slots []struct {
				DailyLimitTokens int64 `json:"daily_limit_tokens"`
			} `json:"slots"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		var sum int64
		for _, slot := range out.Slots {
			sum += slot.DailyLimitTokens
		}
		if sum != tc.budget || out.Policy.DailyBudget != tc.budget {
			t.Fatalf("budget %d: slots sum=%d policy=%d", tc.budget, sum, out.Policy.DailyBudget)
		}
		if out.Policy.DailyBudgetTier != tc.tier {
			t.Fatalf("budget %d tier=%q, want %q", tc.budget, out.Policy.DailyBudgetTier, tc.tier)
		}
	}
}

func TestAssistantRelationshipsEndpointAndConfirm(t *testing.T) {
	db := testdb.Open(t)
	cfg := config.Default()
	h := New(Deps{DB: db, Cfg: cfg, Token: "test-token"})
	prop, err := decision.NewEngine(db).ProposeProtectedRelationship(context.Background(), "张教授", "导师", "长期合作")
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	get := func() []decision.ProtectedRelationship {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/assistant/relationships", nil)
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Relationships []decision.ProtectedRelationship `json:"relationships"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return out.Relationships
	}
	post := func(id string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/assistant/relationships/"+id+"/confirm", nil)
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	list := get()
	if len(list) != 1 || list[0].PersonID != prop.PersonID || list[0].Status != "proposed" {
		t.Fatalf("initial relationships = %+v, want proposed", list)
	}
	if code := post(prop.PersonID); code != http.StatusOK {
		t.Fatalf("confirm proposed status=%d", code)
	}
	if code := post("manual-person"); code != http.StatusOK {
		t.Fatalf("manual confirm status=%d", code)
	}
	list = get()
	if len(list) != 2 {
		t.Fatalf("relationships after confirms = %+v", list)
	}
	for _, rel := range list {
		if rel.Status != "confirmed" {
			t.Fatalf("relationship not confirmed: %+v", rel)
		}
	}
}

func TestAssistantCreateGrantRejectsInvalidScopeJSON(t *testing.T) {
	db := testdb.Open(t)
	cfg := config.Default()
	h := New(Deps{DB: db, Cfg: cfg, Token: "test-token"})
	req := httptest.NewRequest(http.MethodPost, "/api/assistant/grants", bytes.NewBufferString(`{"action_class":"fs.write.worktree","scope_json":"{bad","ttl_hours":24}`))
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid scope status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAutonomyGrantResynthesisUpgradesCodeFix(t *testing.T) {
	db := testdb.Open(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := config.Default()
	cfg.Models = []config.ModelConfig{{Name: "fast", Model: "fast-model"}, {Name: "primary", Model: "primary-model"}}
	if err := os.WriteFile(path, []byte("models:\n  - name: fast\n    model: fast-model\n  - name: primary\n    model: primary-model\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := New(Deps{DB: db, Cfg: cfg, ConfigPath: path, Token: "test-token"})
	authed := func(req *http.Request) *http.Request {
		req.Header.Set("Authorization", "Bearer test-token")
		return req
	}
	policyBody := `{"policy":{"tempo":"abundant","capabilities":{"sensing":true,"thinking":true,"sandbox":true,"research":true},"active_hours":"","daily_budget_tier":"high","daily_budget":800000,"model_strategy":"auto","external_actions":false}}`
	putPolicy := func() {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, authed(httptest.NewRequest(http.MethodPut, "/api/assistant/autonomy", strings.NewReader(policyBody))))
		if rec.Code != http.StatusOK {
			t.Fatalf("save policy status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	putPolicy()

	codeFix := func() (level, effective string, missing []string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, authed(httptest.NewRequest(http.MethodGet, "/api/assistant/autonomy", nil)))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET autonomy status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Slots []struct {
				Purpose        string   `json:"purpose"`
				Level          string   `json:"level"`
				EffectiveLevel string   `json:"effective_level"`
				MissingGrants  []string `json:"missing_grants"`
			} `json:"slots"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		for _, s := range out.Slots {
			if s.Purpose == "code_fix" {
				return s.Level, s.EffectiveLevel, s.MissingGrants
			}
		}
		t.Fatal("code_fix slot missing")
		return "", "", nil
	}

	if level, effective, missing := codeFix(); level != "draft" || effective != "draft" || len(missing) != 2 {
		t.Fatalf("before grants: level=%q effective=%q missing=%v", level, effective, missing)
	}
	grantIDs := map[string]string{}
	for _, action := range []string{"fs.write.worktree", "test.run"} {
		body, _ := json.Marshal(map[string]any{"action_class": action, "scope_json": "{}", "ttl_hours": 168})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, authed(httptest.NewRequest(http.MethodPost, "/api/assistant/grants", bytes.NewReader(body))))
		if rec.Code != http.StatusOK {
			t.Fatalf("grant %s status=%d body=%s", action, rec.Code, rec.Body.String())
		}
		var out struct {
			Grant defense.Grant `json:"grant"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		grantIDs[action] = out.Grant.GrantID
		// The console re-applies the policy after adding a grant so slots that
		// were synthesized as draft can upgrade once all actions are granted.
		putPolicy()
	}
	if level, effective, missing := codeFix(); level != "execute" || effective != "execute" || len(missing) != 0 {
		t.Fatalf("after grants: level=%q effective=%q missing=%v", level, effective, missing)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, authed(httptest.NewRequest(http.MethodDelete, "/api/assistant/grants/"+grantIDs["test.run"], nil)))
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke status=%d body=%s", rec.Code, rec.Body.String())
	}
	if level, effective, missing := codeFix(); level != "execute" || effective != "draft" || len(missing) != 1 {
		t.Fatalf("after revoke: level=%q effective=%q missing=%v", level, effective, missing)
	}
}
