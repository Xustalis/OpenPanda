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
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestAssistantAutonomyEndpoints(t *testing.T) {
	db := testdb.Open(t)
	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(tmp, "panda.db")
	cfg.Storage.MemoryPath = filepath.Join(tmp, "memory")

	configPath := filepath.Join(tmp, "config.yaml")
	if err := os.WriteFile(configPath, []byte("# keep this comment\nmodel:\n  model: test-model\n  api_key: \"{{SECRET_7v0e4g6i}}\"\n"), 0o600); err != nil {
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
	// the form needs to build a first slot.
	initial := get("/api/assistant/autonomy")
	if initial["enabled"] != false {
		t.Fatalf("initial enabled = %v, want false", initial["enabled"])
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
