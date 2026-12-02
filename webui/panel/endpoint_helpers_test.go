// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"context"
	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/config"
	"gopkg.in/yaml.v3"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---- shared helpers ----

// newEnginePanel builds a panel wired to a real ask engine (bogus model
// endpoint, temp storage) plus a seeded config file, so the settings
// write-paths (PUT /api/settings/*) run against real persistence.
func newEnginePanel(t *testing.T) (http.Handler, *config.Config, string) {
	t.Helper()
	tmp := t.TempDir()
	cfg := isolatedConfig(t)
	// A endpoint nothing listens on: construction must succeed without dialing.
	cfg.Model.BaseURL = "http://127.0.0.1:9"
	cfg.Model.Model = "test-model"
	cfg.Model.APIKey = ""
	eng, err := askengine.New(context.Background(), cfg, askengine.Options{})
	if err != nil {
		t.Fatalf("askengine.New: %v", err)
	}
	t.Cleanup(eng.Close)

	configPath := filepath.Join(tmp, "config.yaml")
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if err := os.WriteFile(configPath, data, 0o644); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	h := New(Deps{
		Store:      newTestStore(t),
		Engine:     eng,
		Cfg:        cfg,
		ConfigPath: configPath,
		StaticDir:  t.TempDir(),
		Token:      testToken,
	})
	return h, cfg, configPath
}

// jsonReq builds an authorized JSON request.
func jsonReq(method, target, body string) *http.Request {
	req := authedReq(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}
