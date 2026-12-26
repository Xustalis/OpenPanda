// SPDX-License-Identifier: AGPL-3.0-or-later

package doctor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/commander"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/storage"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// newTestDB builds a migrated, empty database the growth check can count.
func newTestDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "panda.db")
	db := testdb.OpenFile(t, path)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// checkDBGrowth must stay silent when the database cannot be read — the
// sibling db.ok check is the one that reports reachability.
func TestCheckDBGrowthUnreachable(t *testing.T) {
	cfg := &config.Config{Storage: config.StorageConfig{
		DBPath: filepath.Join(t.TempDir(), "missing", "panda.db"),
	}}
	if c := checkDBGrowth(cfg); c.Key != "" {
		t.Fatalf("expected silent check on missing db, got %q", c.Key)
	}
}

// An empty database reports growth counts and passes.
func TestCheckDBGrowthEmpty(t *testing.T) {
	cfg := &config.Config{Storage: config.StorageConfig{DBPath: newTestDB(t)}}
	c := checkDBGrowth(cfg)
	if c.Key != "doctor.db.growth.ok" || !c.OK {
		t.Fatalf("expected doctor.db.growth.ok pass, got %+v", c)
	}
}

// A large settled backlog with retention disabled is the configuration the
// check exists to catch; enabling the knob must silence it.
func TestCheckDBGrowthSettledBacklog(t *testing.T) {
	path := newTestDB(t)
	db, err := storage.Open(path)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	for i := 0; i < doctorSettledWarn+1; i++ {
		if _, err := tx.Exec(
			`INSERT INTO tasks (task_id, state, owner_node, attempt_id) VALUES (?, 'done', 'n', ?)`,
			fmt.Sprintf("t-%d", i), fmt.Sprintf("a-%d", i)); err != nil {
			t.Fatalf("seed task %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	db.Close()

	zero := 0
	cfg := &config.Config{Storage: config.StorageConfig{
		DBPath:            path,
		TaskRetentionDays: &zero, // explicitly keep forever
	}}
	if c := checkDBGrowth(cfg); c.Key != "doctor.db.growth.no" || c.OK {
		t.Fatalf("expected doctor.db.growth.no, got %+v", c)
	}
	cfg.Storage.TaskRetentionDays = nil // default retention is armed
	if c := checkDBGrowth(cfg); c.Key != "doctor.db.growth.ok" || !c.OK {
		t.Fatalf("armed retention should pass, got %+v", c)
	}
}

// Run's own contract: every check carries its i18n key and a verdict — the
// report never renders a blank line.
func TestRunChecksAreWellFormed(t *testing.T) {
	for _, c := range Run(filepath.Join(t.TempDir(), "missing-config.yaml")) {
		if c.Key == "" {
			t.Fatalf("check with empty key: %+v", c)
		}
	}
}

// isolatedDoctorEnv keeps Run from touching the developer's real user dirs.
func isolatedDoctorEnv(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("APPDATA", root)
	t.Setenv("OPENPANDA_DB_PATH", filepath.Join(root, "missing.db"))
}

// A missing config file used to render as a passing "config <path>" line:
// config.Load synthesizes defaults and returns no error, so the report claimed
// a config the user had never written. It must say "defaults" instead.
func TestRunReportsDefaultConfigWhenFileMissing(t *testing.T) {
	isolatedDoctorEnv(t)
	path := filepath.Join(t.TempDir(), "missing-config.yaml")
	key := ""
	for _, c := range Run(path) {
		if strings.HasPrefix(c.Key, "doctor.config.") {
			if !c.OK {
				t.Fatalf("missing config is not a hard failure: %+v", c)
			}
			key = c.Key
		}
	}
	if key != "doctor.config.defaults" {
		t.Fatalf("config check = %q, want doctor.config.defaults", key)
	}
}

// With a config on disk the line goes back to naming the file and node.
func TestRunReportsConfigWhenFileExists(t *testing.T) {
	isolatedDoctorEnv(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("node:\n  name: doctor-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, name := "", ""
	for _, c := range Run(path) {
		if strings.HasPrefix(c.Key, "doctor.config.") {
			key = c.Key
			for i := 0; i+1 < len(c.Pairs); i += 2 {
				if c.Pairs[i] == "name" {
					name = c.Pairs[i+1]
				}
			}
		}
	}
	if key != "doctor.config.ok" || name != "doctor-test" {
		t.Fatalf("config check = %q name %q, want doctor.config.ok / doctor-test", key, name)
	}
}

// The 401-with-no-key case is a pass, not a failure — but only when the
// endpoint detail really is an auth-class status and no key was probed.
func TestEndpointProbeKeyless(t *testing.T) {
	for _, tc := range []struct {
		detail, apiKey string
		want           bool
	}{
		{"http 401", "", true},
		{"http 403", "", true},
		{"http 429", "", true},
		{"http 200", "", false},      // healthy response is just a pass
		{"http 401", "sk-x", false},  // with a key, 401 means the key was rejected
		{"http 500", "", false},      // server error is unreachable, not "unproven"
		{"timeout", "", false},       // transport failure
		{"http 401 extra", "", true}, // detail may append latency etc.
	} {
		if got := endpointProbeKeyless(tc.detail, tc.apiKey); got != tc.want {
			t.Fatalf("endpointProbeKeyless(%q, %q) = %v, want %v", tc.detail, tc.apiKey, got, tc.want)
		}
	}
}

// A model the resolver cannot point anywhere used to be silent here: the
// endpoint probe was skipped and the only visible line was "api key
// configured", which is precisely the state that hands a key to nobody. The
// check must fire whenever the injection path would refuse — and stay quiet on
// a fresh node, where modelkey.no already carries the message.
func TestMissingEndpointCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  config.ModelConfig
		want string // empty means "no line"
		pair string
	}{
		{
			name: "custom row with no base_url",
			cfg:  config.ModelConfig{Provider: "custom", APIKey: "sk-x"},
			want: "doctor.modelendpoint.none",
			pair: "custom",
		},
		{
			name: "a misspelled provider id has the same shape",
			cfg:  config.ModelConfig{Provider: "deapseek", APIKey: "sk-x"},
			want: "doctor.modelendpoint.none",
			pair: "deapseek",
		},
		{
			name: "a key with neither provider nor base_url",
			cfg:  config.ModelConfig{APIKey: "sk-x"},
			want: "doctor.modelendpoint.unset",
		},
		{
			name: "fresh install: nothing is named, so nothing to explain",
			cfg:  config.ModelConfig{},
		},
		{
			name: "whitespace is not a provider",
			cfg:  config.ModelConfig{Provider: "  ", BaseURL: "\t"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, show := missingEndpointCheck(tc.cfg)
			if tc.want == "" {
				if show {
					t.Fatalf("expected no line, got %+v", c)
				}
				return
			}
			if !show || c.Key != tc.want || c.OK {
				t.Fatalf("want failing %s, got show=%v %+v", tc.want, show, c)
			}
			// The line must never leave an unresolved placeholder: it is
			// rendered through Tf, which keeps "{provider}" verbatim.
			for _, loc := range i18n.Locales {
				msg := i18n.Tf(loc, c.Key, c.Pairs...)
				if strings.Contains(msg, "{") {
					t.Fatalf("%s leaves a placeholder: %q", loc, msg)
				}
				if tc.pair != "" && !strings.Contains(msg, tc.pair) {
					t.Fatalf("%s drops the provider id: %q", loc, msg)
				}
			}
		})
	}
}

// The check must fire exactly when the injection path refuses, otherwise
// doctor says "fine" about a model that will be dropped at dispatch.
func TestMissingEndpointCheckTracksTheResolver(t *testing.T) {
	for _, cfg := range []config.ModelConfig{
		{Provider: "custom", APIKey: "sk-x"},
		{Provider: "custom", APIKey: "sk-x", APIType: config.APITypeAnthropic},
		{Provider: "nosuchprovider", APIKey: "sk-x"},
		{Provider: "deepseek", APIKey: "sk-x"},
		{Provider: "opencode-go", APIKey: "sk-x"},
	} {
		ep := commander.EffectiveBaseURL(cfg)
		_, show := missingEndpointCheck(cfg)
		if ep == "" && !show {
			t.Fatalf("resolver returns no endpoint for %q but doctor stays silent", cfg.Provider)
		}
		if ep != "" && show {
			t.Fatalf("resolver resolves %q to %q yet doctor reports no endpoint", cfg.Provider, ep)
		}
	}
}

// TestDatabaseDirWritable pins the fresh-install distinction: a missing file
// in a writable directory is "not initialized yet", while a missing parent
// directory is a real failure the user has to fix.
func TestDatabaseDirWritable(t *testing.T) {
	dir := t.TempDir()
	if !databaseDirWritable(filepath.Join(dir, "openpanda.db")) {
		t.Fatal("a missing DB in a writable directory must read as uninitialized")
	}
	if databaseDirWritable(filepath.Join(dir, "missing", "openpanda.db")) {
		t.Fatal("a missing parent directory must not read as uninitialized")
	}
}

// TestMeshSingleNodePasses: no configured peers means there is nowhere to
// rendezvous by definition. The loopback install must not fail its self-check.
func TestMeshSingleNodePasses(t *testing.T) {
	cfg := config.Default()
	cfg.Storage.DBPath = newTestDB(t)
	cfg.Network.Peers = nil
	cfg.Network.BootstrapEdges = 2
	c := checkMesh(cfg)
	if c.Key != "doctor.mesh.single" || !c.OK {
		t.Fatalf("mesh check = %+v, want a passing single-node result", c)
	}
}

// A pre-0.1.5 config is legacy by definition — it spells its binds out. That
// only deserves a failure when the binds are actually wide: an upgrade that
// kept 127.0.0.1 is as closed as a loopback install, and crying wolf there is
// how an operator learns to skip the report.
func TestLegacyExposureIsAFindingOnlyWhenWide(t *testing.T) {
	isolatedDoctorEnv(t)
	cases := []struct {
		name string
		yaml string
		ok   bool
	}{
		{"loopback and udp off", "node:\n  name: legacy-narrow\nnetwork:\n  listen_addr: \"127.0.0.1:7836\"\n  panel_addr: \"127.0.0.1:7840\"\n  udp_listen: \"off\"\n", true},
		// "" means "follow the WS port on every interface" — the trap.
		{"loopback ws, implicit wildcard udp", "node:\n  name: legacy-wide-udp\nnetwork:\n  listen_addr: \"127.0.0.1:7836\"\n", false},
		{"wildcard ws", "node:\n  name: legacy-wide-ws\nnetwork:\n  listen_addr: \"0.0.0.0:7836\"\n  udp_listen: \"off\"\n", false},
	}
	for _, tc := range cases {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(tc.yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		var found *Check
		for _, c := range Run(path) {
			if strings.HasPrefix(c.Key, "doctor.network.exposure") {
				cc := c
				found = &cc
			}
		}
		if found == nil {
			t.Fatalf("%s: no exposure check reported", tc.name)
		}
		if found.OK != tc.ok {
			t.Fatalf("%s: exposure check ok=%v (%s), want %v", tc.name, found.OK, found.Key, tc.ok)
		}
	}
}

// TestAdapterScriptCountIgnoresNonScripts: doctor used to pass this check on a
// non-empty path alone, and resolveAdapterDir always answers with some path —
// so a machine with no adapters at all reported a healthy tree and the
// resulting task failure looked like an agent bug. Counting the scripts is the
// difference between "the folder exists" and "there is something to run".
func TestAdapterScriptCountIgnoresNonScripts(t *testing.T) {
	dir := t.TempDir()
	if n := adapterScriptCount(dir); n != 0 {
		t.Fatalf("empty dir counted %d scripts, want 0", n)
	}
	for _, name := range []string{"claude_code.py", "codex.py", "_shared.py"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/usr/bin/env python3\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "__pycache__"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("docs"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Two spawnable adapters. The underscore-prefixed helper is a shared module
	// rather than an agent, and __pycache__/README.md are not scripts at all.
	if n := adapterScriptCount(dir); n != 2 {
		t.Fatalf("counted %d scripts, want 2", n)
	}
	// A path that is not a directory is an incomplete install too, not a panic.
	if n := adapterScriptCount(filepath.Join(dir, "README.md")); n != 0 {
		t.Fatalf("file path counted %d scripts, want 0", n)
	}
}

func TestRunResolvesModelKeyFromKeyEnv(t *testing.T) {
	isolatedDoctorEnv(t)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	const envName = "OPENPANDA_DOCTOR_TEST_KEY"
	yaml := "node:\n  name: key-env-test\nmodel:\n  provider: custom\n  key_env: " + envName + "\n"
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	modelKeyCheck := func() Check {
		t.Helper()
		for _, c := range Run(cfgPath) {
			if strings.HasPrefix(c.Key, "doctor.modelkey.") {
				return c
			}
		}
		t.Fatal("missing doctor.modelkey check")
		return Check{}
	}

	t.Setenv(envName, "")
	if c := modelKeyCheck(); c.Key != "doctor.modelkey.no" || c.OK {
		t.Fatalf("unset key_env: got %+v, want failing doctor.modelkey.no", c)
	}

	t.Setenv(envName, "sk-test-env-key")
	if c := modelKeyCheck(); c.Key != "doctor.modelkey.ok" || !c.OK {
		t.Fatalf("set key_env: got %+v, want passing doctor.modelkey.ok", c)
	}
}
