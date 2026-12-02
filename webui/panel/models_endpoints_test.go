// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"encoding/json"
	"github.com/Xustalis/OpenPanda/internal/config"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// ---- model & MCP settings ----

func TestModelSettingsGetMasksKey(t *testing.T) {
	cfg := config.Default()
	cfg.Model.APIKey = "sk-super-secret-1234"
	h := New(Deps{Store: newTestStore(t), Cfg: cfg, StaticDir: t.TempDir(), Token: testToken})

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodGet, "/api/settings/model", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	if strings.Contains(body, "sk-super-secret-1234") {
		t.Fatalf("GET leaked the raw API key: %s", body)
	}
	var got modelSettingsJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	// Head and tail: the tail alone cannot separate two accounts of one vendor.
	if !got.APIKeySet || got.APIKeyHint != "sk-s…1234" {
		t.Fatalf("key hint wrong: %+v", got)
	}
}

func TestModelSettingsPutRoundTrip(t *testing.T) {
	h, _, configPath := newEnginePanel(t)

	// An engine-less panel rejects an empty base_url; with a holder wired a
	// full save hot-loads the engine instead (TestModelSettingsHotLoadEngine).
	// The bare config must clear Default()'s model endpoint: an empty request
	// base_url means "keep the current one", and the default is non-empty.
	bareCfg := config.Default()
	bareCfg.Model.BaseURL = ""
	bare := New(Deps{Store: newTestStore(t), Cfg: bareCfg, StaticDir: t.TempDir(), Token: testToken})
	if code, _ := doJSON(t, bare, jsonReq(http.MethodPut, "/api/settings/model", `{}`)); code != http.StatusBadRequest {
		t.Fatalf("put with empty base_url status = %d, want 400", code)
	}

	body := `{"api_type":"openai","base_url":"http://127.0.0.1:1/v1","model":"gpt-test","max_tokens":128}`
	code, out := doJSON(t, h, jsonReq(http.MethodPut, "/api/settings/model", body))
	if code != http.StatusOK {
		t.Fatalf("put status = %d, out = %v", code, out)
	}
	if out["model"] != "gpt-test" || out["api_type"] != "openai" {
		t.Fatalf("put echo wrong: %v", out)
	}

	// GET reflects the hot-swapped engine config.
	code, out = doJSON(t, h, authedReq(http.MethodGet, "/api/settings/model", nil))
	if code != http.StatusOK || out["model"] != "gpt-test" || out["base_url"] != "http://127.0.0.1:1/v1" {
		t.Fatalf("get after put = %v", out)
	}

	// The config file on disk carries the new model.
	data, err := os.ReadFile(configPath)
	if err != nil || !strings.Contains(string(data), "gpt-test") {
		t.Fatalf("config file not updated: %q err %v", data, err)
	}
}

func TestModelSettingsTestEndpoint(t *testing.T) {
	h, _, _ := newEnginePanel(t)

	// A dead endpoint reports ok:false with the transport error, not a 5xx.
	code, out := doJSON(t, h, jsonReq(http.MethodPost, "/api/settings/model/test", `{"base_url":"http://127.0.0.1:9","model":"m"}`))
	if code != http.StatusOK {
		t.Fatalf("status = %d, out = %v", code, out)
	}
	if out["ok"] != false || out["error"] == "" {
		t.Fatalf("dead endpoint must report ok:false with error: %v", out)
	}

	// Without an engine the connectivity test still works — the onboarding
	// form verifies a candidate provider before the first save hot-loads
	// the engine. A dead endpoint reports ok:false, not a 5xx.
	bare := New(Deps{Store: newTestStore(t), StaticDir: t.TempDir(), Token: testToken})
	code, out = doJSON(t, bare, jsonReq(http.MethodPost, "/api/settings/model/test", `{"base_url":"http://127.0.0.1:9","model":"m"}`))
	if code != http.StatusOK || out["ok"] != false {
		t.Fatalf("test without engine = %d %v, want 200 ok:false", code, out)
	}
}

func TestModelSettingsToConfigMerge(t *testing.T) {
	offlineOff := false
	cur := config.ModelConfig{
		Provider:       "minimax",
		Name:           "mm",
		APIType:        "anthropic",
		BaseURL:        "https://api.minimax.cn/anthropic",
		APIKey:         "sk-secret",
		Model:          "MiniMax-M3",
		MaxTokens:      131072,
		ContextWindow:  1000000,
		Thinking:       "on",
		ThinkingBudget: 8192,
		MaxRetries:     3,
		OfflineWait:    &offlineOff,
		NoAuth:         true,
		Auth:           "bearer",
		Params:         map[string]any{"temperature": 0.5},
		Headers:        map[string]string{"X-Tenant": "blue"},
		// A row may read its credential from elsewhere; the form edits only
		// the inline key, and UpdateModelSection deletes an empty key_* from
		// the `model:` section, so these must survive a sparse save.
		KeyEnv:    "MINIMAX_KEY",
		KeyRef:    "ccswitch:claude:work",
		KeyScheme: "bearer",
		Source:    "ccswitch",
	}

	// A sparse request (form save) must keep every field the form does not
	// carry — secrets, auth override, params, headers, thinking state.
	got := modelSettingsToConfig(modelSettingsJSON{BaseURL: cur.BaseURL, Model: cur.Model, APIType: "openai"}, cur)
	if got.APIKey != "sk-secret" || got.Auth != "bearer" || got.Headers["X-Tenant"] != "blue" || got.Params["temperature"] != 0.5 {
		t.Fatalf("sparse save wiped escape-hatch fields: %+v", got)
	}
	if got.Thinking != "on" || got.ThinkingBudget != 8192 || got.ContextWindow != 1000000 || got.MaxRetries != 3 || !got.NoAuth {
		t.Fatalf("sparse save wiped tuning fields: %+v", got)
	}
	if got.KeyEnv != "MINIMAX_KEY" || got.KeyRef != "ccswitch:claude:work" || got.KeyScheme != "bearer" || got.Source != "ccswitch" {
		t.Fatalf("sparse save wiped the credential reference: %+v", got)
	}
	// The gateway has no form control: a save must not re-arm what the YAML
	// turned off.
	if got.OfflineWait == nil || *got.OfflineWait {
		t.Fatalf("sparse save re-armed the offline gate: %+v", got.OfflineWait)
	}
	if got.APIType != "openai" {
		t.Fatalf("api_type not applied: %+v", got)
	}

	// Explicit values win; "auto" resets thinking to the provider default;
	// a null-vs-absent no_auth keeps the stored flag.
	noAuth := false
	got = modelSettingsToConfig(modelSettingsJSON{
		BaseURL:        cur.BaseURL,
		Model:          "MiniMax-M2.7",
		ContextWindow:  intPtr(204800),
		Thinking:       "auto",
		ThinkingBudget: intPtr(4096),
		NoAuth:         &noAuth,
		MaxRetries:     intPtr(9),
	}, cur)
	if got.Thinking != "" || got.ThinkingBudget != 4096 || got.ContextWindow != 204800 || got.NoAuth || got.MaxRetries != 9 {
		t.Fatalf("explicit overrides not applied: %+v", got)
	}
	// An explicit zero resets the knob — the form's empty box means "use the
	// provider/entry default", not "keep whatever was there".
	got = modelSettingsToConfig(modelSettingsJSON{
		BaseURL:        cur.BaseURL,
		Model:          cur.Model,
		MaxTokens:      intPtr(0),
		ContextWindow:  intPtr(0),
		ThinkingBudget: intPtr(0),
		MaxRetries:     intPtr(0),
	}, cur)
	if got.MaxTokens != 0 || got.ContextWindow != 0 || got.ThinkingBudget != 0 || got.MaxRetries != 0 {
		t.Fatalf("explicit zeros did not reset: %+v", got)
	}
	// A negative retry budget is the documented way to disable retries.
	got = modelSettingsToConfig(modelSettingsJSON{MaxRetries: intPtr(-1)}, cur)
	if got.MaxRetries != -1 {
		t.Fatalf("negative retry budget not applied: %+v", got)
	}
	got = modelSettingsToConfig(modelSettingsJSON{BaseURL: cur.BaseURL, Model: cur.Model, Thinking: "off"}, cur)
	if got.Thinking != "off" {
		t.Fatalf("thinking off not applied: %+v", got)
	}
}

func TestModelSettingsPutAdvancedRoundTrip(t *testing.T) {
	h, _, _ := newEnginePanel(t)

	body := `{"api_type":"anthropic","base_url":"https://api.minimax.cn/anthropic","model":"MiniMax-M3","max_tokens":131072,"context_window":1000000,"thinking":"on","thinking_budget":8192,"max_retries":3,"no_auth":false}`
	code, out := doJSON(t, h, jsonReq(http.MethodPut, "/api/settings/model", body))
	if code != http.StatusOK {
		t.Fatalf("put status = %d, out = %v", code, out)
	}
	for k, want := range map[string]any{"context_window": 1000000.0, "thinking": "on", "thinking_budget": 8192.0, "no_auth": false} {
		if out[k] != want {
			t.Fatalf("put echo %s = %v, want %v (out=%v)", k, out[k], want, out)
		}
	}
	code, out = doJSON(t, h, authedReq(http.MethodGet, "/api/settings/model", nil))
	if code != http.StatusOK || out["thinking"] != "on" || out["context_window"] != 1000000.0 || out["thinking_budget"] != 8192.0 {
		t.Fatalf("get after put = %v", out)
	}
}

func TestAddModelAdvancedFields(t *testing.T) {
	h, _, _ := newEnginePanel(t)

	// Custom endpoint on a known vendor URL inherits catalogue tuning and
	// keeps every explicit field the caller supplied.
	body := `{"provider":"custom","base_url":"https://api.minimax.cn/anthropic","model":"MiniMax-M3","api_key":"sk-x","alias":"mmx","thinking":"on","thinking_budget":8192,"max_retries":3,"params":{"temperature":0.5},"headers":{"X-Tenant":"blue"}}`
	code, out := doJSON(t, h, jsonReq(http.MethodPost, "/api/models", body))
	if code != http.StatusOK {
		t.Fatalf("add status = %d, out = %v", code, out)
	}
	if out["context_window"] != 1000000.0 || out["max_tokens"] != 131072.0 {
		t.Fatalf("custom detect did not resolve catalogue tuning: %v", out)
	}
	if out["thinking"] != "on" || out["thinking_budget"] != 8192.0 || out["max_retries"] != 3.0 {
		t.Fatalf("explicit tuning not persisted: %v", out)
	}

	// Keyless custom endpoint defaults to no-auth (same rule as the CLI).
	code, out = doJSON(t, h, jsonReq(http.MethodPost, "/api/models", `{"provider":"custom","api_type":"openai","base_url":"http://127.0.0.1:9/v1","model":"local-m","alias":"loc"}`))
	if code != http.StatusOK || out["no_auth"] != true {
		t.Fatalf("keyless custom should be no_auth: %d %v", code, out)
	}

	// GET /api/models lists the new rows with the resolved fields.
	code, out = doJSON(t, h, authedReq(http.MethodGet, "/api/models", nil))
	if code != http.StatusOK {
		t.Fatalf("list status = %d", code)
	}
	rows, _ := out["models"].([]any)
	var mmx map[string]any
	for _, r := range rows {
		if m, _ := r.(map[string]any); m["alias"] == "mmx" {
			mmx = m
		}
	}
	if mmx == nil || mmx["thinking"] != "on" || mmx["context_window"] != 1000000.0 {
		t.Fatalf("listed row missing advanced fields: %v", mmx)
	}
}

// TestAddModelKeepsCustomKeyOnEdit pins the upsert contract the registry's
// edit action leans on: re-submitting an existing alias without a key keeps
// the credential on file, so fixing a model id cannot silently turn a keyed
// relay into a keyless one. An explicit 免密钥 is a decision and still wins.
func TestAddModelKeepsCustomKeyOnEdit(t *testing.T) {
	h, _, _ := newEnginePanel(t)
	base := `{"provider":"custom","api_type":"openai","base_url":"http://127.0.0.1:9/v1"`

	code, out := doJSON(t, h, jsonReq(http.MethodPost, "/api/models",
		base+`,"model":"relay-a","api_key":"sk-keep","alias":"relay"}`))
	if code != http.StatusOK || out["key_set"] != true {
		t.Fatalf("add = %d %v", code, out)
	}

	// Same alias, new model id, key left blank: the key survives. Editing is
	// PUT now — POST always appends another account, so a repeated alias is a
	// second row, not an update of the first.
	code, out = doJSON(t, h, jsonReq(http.MethodPut, "/api/models/relay",
		base+`,"model":"relay-b","alias":"relay"}`))
	if code != http.StatusOK {
		t.Fatalf("edit = %d %v", code, out)
	}
	if out["model"] != "relay-b" || out["key_set"] != true || out["no_auth"] != nil {
		t.Fatalf("edit dropped the stored key: %v", out)
	}

	// Ticking 免密钥 clears it instead of inheriting.
	code, out = doJSON(t, h, jsonReq(http.MethodPut, "/api/models/relay",
		base+`,"model":"relay-b","alias":"relay","no_auth":true}`))
	if code != http.StatusOK || out["no_auth"] != true || out["key_set"] == true {
		t.Fatalf("explicit no_auth ignored: %d %v", code, out)
	}
}

// TestAddModelPlaintextEndpoint covers the escape hatch for a relay that only
// speaks http: the network guard refuses a non-loopback plaintext endpoint
// unless the request says so, and the consent is what persists — the endpoint
// has to keep working after a restart, not just in the request that added it.
func TestAddModelPlaintextEndpoint(t *testing.T) {
	h, _, configPath := newEnginePanel(t)
	const relay = `{"provider":"custom","api_type":"openai","base_url":"http://106.53.40.245:8080","model":"relay-m","api_key":"sk-x","alias":"relay"}`

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, jsonReq(http.MethodPost, "/api/models", relay))
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "allow_plaintext") {
		t.Fatalf("plaintext endpoint without consent = %d %q", rr.Code, rr.Body.String())
	}

	code, out := doJSON(t, h, jsonReq(http.MethodPost, "/api/models",
		strings.Replace(relay, `"alias":"relay"`, `"alias":"relay","allow_plaintext":true`, 1)))
	if code != http.StatusOK {
		t.Fatalf("add with consent = %d %v", code, out)
	}
	saved, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !strings.Contains(string(saved), "allow_plaintext: true") {
		t.Fatalf("consent not persisted:\n%s", saved)
	}
}

func TestMCPSettings(t *testing.T) {
	h, _, _ := newEnginePanel(t)

	// GET: engine present, command disabled by default.
	code, out := doJSON(t, h, authedReq(http.MethodGet, "/api/settings/mcp", nil))
	if code != http.StatusOK || out["command"] != "" {
		t.Fatalf("get mcp = %v", out)
	}

	// PUT with a binary that cannot exist: the spawn fails, 400, no swap.
	if code, _ := doJSON(t, h, jsonReq(http.MethodPut, "/api/settings/mcp", `{"command":"definitely-not-a-real-binary-xyz --flag"}`)); code != http.StatusBadRequest {
		t.Fatalf("bad command status = %d, want 400", code)
	}

	// PUT with an empty command disables MCP cleanly.
	if code, out := doJSON(t, h, jsonReq(http.MethodPut, "/api/settings/mcp", `{"command":""}`)); code != http.StatusOK {
		t.Fatalf("disable status = %d, out = %v", code, out)
	}
	if code, out := doJSON(t, h, authedReq(http.MethodGet, "/api/settings/mcp", nil)); code != http.StatusOK || out["command"] != "" {
		t.Fatalf("get after disable = %v", out)
	}
}

func TestMCPSettingsPersistenceFailureKeepsLiveServer(t *testing.T) {
	python, err := exec.LookPath("python3")
	if runtime.GOOS == "windows" {
		python, err = exec.LookPath("python.exe")
	}
	if err != nil {
		t.Skip("Python is needed for the local MCP test server")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "fixture.py")
	if err := os.WriteFile(script, []byte(`import json, sys
for line in sys.stdin:
    request = json.loads(line)
    if "id" not in request:
        continue
    if request["method"] == "initialize":
        result = {"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"fixture","version":"1"}}
    else:
        result = {"tools":[]}
    print(json.dumps({"jsonrpc":"2.0","id":request["id"],"result":result}), flush=True)
`), 0o600); err != nil {
		t.Fatal(err)
	}

	h, cfg, path := newEnginePanel(t)
	command := `"` + filepath.ToSlash(python) + `" "` + filepath.ToSlash(script) + `"`
	save := func(command string) int {
		t.Helper()
		raw, err := json.Marshal(mcpSettingsJSON{Command: command})
		if err != nil {
			t.Fatal(err)
		}
		code, out := doJSON(t, h, jsonReq(http.MethodPut, "/api/settings/mcp", string(raw)))
		if code == 400 {
			t.Logf("MCP validation: %v", out)
		}
		return code
	}
	if code := save(command); code != 200 {
		t.Fatalf("configure fixture: HTTP %d", code)
	}
	valid, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("mcp: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := save(""); code != 500 {
		t.Fatalf("expected persistence error, got HTTP %d", code)
	}
	_, result := doJSON(t, h, authedReq(http.MethodGet, "/api/settings/mcp", nil))
	if result["command"] != command || cfg.MCP.Command != command {
		t.Fatalf("failed save changed the live or loaded command: %v", result)
	}
	if err := os.WriteFile(path, valid, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := save(""); code != 200 {
		t.Fatalf("retry after restoring config: HTTP %d", code)
	}
	_, result = doJSON(t, h, authedReq(http.MethodGet, "/api/settings/mcp", nil))
	if result["command"] != "" || cfg.MCP.Command != "" {
		t.Fatalf("successful save did not disable the live command: %v", result)
	}
}
