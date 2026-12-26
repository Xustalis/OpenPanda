// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/agents"
)

// fakeCLI writes a shell script that appends a line to a counter file and
// prints a version banner, so a test can tell how many times it was spawned.
// Windows is skipped: exec cannot run a .cmd fixture without a shell, and the
// cache logic itself is platform-independent.
func fakeCLI(t *testing.T, banner string, exitCode int) (script, counter string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture")
	}
	dir := t.TempDir()
	script = filepath.Join(dir, "fakecli")
	counter = filepath.Join(dir, "spawns")
	body := "#!/bin/sh\n" +
		"echo run >> '" + counter + "'\n" +
		"echo '" + banner + "'\n" +
		"exit " + strconv.Itoa(exitCode) + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return script, counter
}

func spawnCount(t *testing.T, counter string) int {
	t.Helper()
	data, err := os.ReadFile(counter)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read counter: %v", err)
	}
	return len(strings.Fields(string(data)))
}

// TestProbeVersionCaches pins the reason the cache exists: the roster endpoint
// is fetched by four views, and each miss costs one CLI start per installed
// agent. Without the cache that is a visible stall on every console open.
func TestProbeVersionCaches(t *testing.T) {
	script, counter := fakeCLI(t, "fake 1.0.0", 0)

	version, err := probeVersion(script, false)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if version != "fake 1.0.0" {
		t.Fatalf("version = %q", version)
	}
	if _, err := probeVersion(script, false); err != nil {
		t.Fatalf("cached probe: %v", err)
	}
	if got := spawnCount(t, counter); got != 1 {
		t.Fatalf("spawns = %d, want 1 (second call served from cache)", got)
	}
}

// TestProbeVersionForceRefreshes pins the test button's contract: a click must
// ask the CLI itself, or a fix the user just made still reports the old
// failure — and the refreshed answer must reach the roster.
func TestProbeVersionForceRefreshes(t *testing.T) {
	script, counter := fakeCLI(t, "fake 1.0.0", 0)
	if _, err := probeVersion(script, false); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if _, err := probeVersion(script, true); err != nil {
		t.Fatalf("forced probe: %v", err)
	}
	if got := spawnCount(t, counter); got != 2 {
		t.Fatalf("spawns = %d, want 2 (force bypasses the cache)", got)
	}
}

// TestProbeVersionExpires pins the TTL: an upgraded CLI must not report its old
// version forever. The entry is aged directly so the test does not wait.
func TestProbeVersionExpires(t *testing.T) {
	script, counter := fakeCLI(t, "fake 1.0.0", 0)
	if _, err := probeVersion(script, false); err != nil {
		t.Fatalf("probe: %v", err)
	}
	versionCacheMu.Lock()
	versionCache[script] = versionProbe{version: "stale", at: time.Now().Add(-2 * versionTTL)}
	versionCacheMu.Unlock()

	version, err := probeVersion(script, false)
	if err != nil {
		t.Fatalf("re-probe: %v", err)
	}
	if version != "fake 1.0.0" {
		t.Fatalf("version = %q, want a fresh probe", version)
	}
	if got := spawnCount(t, counter); got != 2 {
		t.Fatalf("spawns = %d, want 2 (expired entry re-probed)", got)
	}
}

// TestProbeVersionCachesFailure pins the negative case: a CLI that hangs or
// exits non-zero on --version is the most expensive one to ask twice, and the
// roster only needs to know it has nothing to show.
func TestProbeVersionCachesFailure(t *testing.T) {
	script, counter := fakeCLI(t, "boom", 3)
	if _, err := probeVersion(script, false); err == nil {
		t.Fatal("expected the fixture's non-zero exit to surface")
	}
	version, err := probeVersion(script, false)
	if err == nil {
		t.Fatal("cached failure lost its error")
	}
	if version != "boom" {
		t.Fatalf("version = %q, want the banner even when the exit code is bad", version)
	}
	if got := spawnCount(t, counter); got != 1 {
		t.Fatalf("spawns = %d, want 1 (a failure is cached too)", got)
	}
}

func TestInstallAgentRequiresExplicitConfirmation(t *testing.T) {
	h := New(Deps{Store: newTestStore(t), StaticDir: t.TempDir(), Token: testToken})
	code, _ := doJSON(t, h, authedReq(http.MethodPost, "/api/agents/codex/install", nil))
	if code != http.StatusBadRequest {
		t.Fatalf("install without confirmation status = %d, want %d", code, http.StatusBadRequest)
	}
}

func TestTurnBackupsRequireExistingAuthorization(t *testing.T) {
	for _, tc := range []struct {
		primary, requested []string
		allowed            bool
	}{
		{[]string{"codex"}, []string{"opencode"}, true},
		{[]string{"codex"}, []string{"codex"}, false},
		{[]string{"codex"}, []string{"removed"}, false},
		{nil, []string{"opencode"}, false},
	} {
		got, err := turnBackups(tc.primary, []string{"codex", "opencode"}, tc.requested)
		if (err == nil) != tc.allowed || (tc.allowed && len(got) != 1) {
			t.Errorf("%+v: %v %v", tc, got, err)
		}
	}
}

// slowCLI writes a shell script that appends to the counter, sleeps, then
// prints its banner. It models CLIs whose --version is slow (Python venv cold
// start, an update check — issue #213 measured ~15s for a working hermes).
func slowCLI(t *testing.T, banner string, sleepSeconds int) (script, counter string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture")
	}
	dir := t.TempDir()
	script = filepath.Join(dir, "slowcli")
	counter = filepath.Join(dir, "spawns")
	body := "#!/bin/sh\n" +
		"echo run >> '" + counter + "'\n" +
		"sleep " + strconv.Itoa(sleepSeconds) + "\n" +
		"echo '" + banner + "'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return script, counter
}

// TestProbeVersionSlowCLISucceeds pins the issue #213 contract: a CLI that
// answers --version slowly (the old budget SIGKILLed hermes at 5s) must get a
// large enough budget to answer, and a slow but real answer must reach the
// roster cache like any other success.
func TestProbeVersionSlowCLISucceeds(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a CLI that sleeps in real time")
	}
	script, counter := slowCLI(t, "hermes 0.20.5", 2)

	version, err := probeVersion(script, false)
	if err != nil {
		t.Fatalf("probe of a slow-but-working CLI: %v", err)
	}
	if version != "hermes 0.20.5" {
		t.Fatalf("version = %q, want the banner from after the sleep", version)
	}
	if got := spawnCount(t, counter); got != 1 {
		t.Fatalf("spawns = %d, want 1", got)
	}
}

// TestProbeVersionTimeoutVerdict pins the second half of #213: when the probe
// budget expires the verdict is "timeout", not "signal: killed". The verdict
// is remembered only briefly (versionTimeoutTTL) — long enough that four views
// fetching the roster do not re-spend a wedged CLI's whole budget, short
// enough that it is never mistaken for a real answer about the agent.
//
// The cache map itself is the authority here, not the fixture's counter: a
// shell script killed mid-run by SIGKILL can leave no counter line behind
// (verified on darwin), so spawn counts are not observable for the killed
// run — which is exactly the run whose caching this test pins.
func TestProbeVersionTimeoutVerdict(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture")
	}
	const budget = 300 * time.Millisecond

	script, _ := slowCLI(t, "late banner", 30)

	_, err := probeVersionWithTimeout(script, false, budget)
	if err == nil {
		t.Fatal("expected the probe budget to surface as an error")
	}
	if !strings.Contains(err.Error(), "timed out") || strings.Contains(err.Error(), "signal: killed") {
		t.Fatalf("err = %v, want a timeout verdict, not a kill signal", err)
	}
	versionCacheMu.Lock()
	cached, ok := versionCache[script]
	versionCacheMu.Unlock()
	if !ok || !cached.timeout {
		t.Fatalf("cache = %+v ok=%v, want a timeout-marked entry", cached, ok)
	}

	// Inside the short TTL the verdict is served without re-running the CLI.
	if _, err := probeVersionWithTimeout(script, false, budget); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("cached probe err = %v, want the remembered timeout verdict", err)
	}

	// Past it, the next probe asks the CLI again — the verdict was about our
	// budget, so it must never outlive versionTimeoutTTL.
	versionCacheMu.Lock()
	entry := versionCache[script]
	entry.at = time.Now().Add(-2 * versionTimeoutTTL)
	versionCache[script] = entry
	versionCacheMu.Unlock()
	if _, err := probeVersionWithTimeout(script, false, budget); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("re-probe err = %v, want a fresh timeout verdict", err)
	}
}

// TestProbeVersionBannerBeforeDeadlineWins pins the boundary: a CLI whose
// banner reached stdout before the budget expired was killed only after
// answering, so its answer counts — the roster caches the banner and the error
// stays ours (a raw "signal: killed" must not surface to the user as the
// agent's verdict).
func TestProbeVersionBannerBeforeDeadlineWins(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture")
	}
	// Prints the banner immediately, then lingers: killed at the deadline with
	// the answer already delivered.
	dir := t.TempDir()
	script := filepath.Join(dir, "bannercli")
	body := "#!/bin/sh\n" +
		"echo 'banner first'\n" +
		"sleep 30\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	version, err := probeVersionWithTimeout(script, false, 2*time.Second)
	if err != nil {
		t.Fatalf("a banner delivered before the deadline must win: %v", err)
	}
	if version != "banner first" {
		t.Fatalf("version = %q, want the banner", version)
	}
	versionCacheMu.Lock()
	cached, ok := versionCache[script]
	versionCacheMu.Unlock()
	if !ok || cached.version != "banner first" || cached.err != nil {
		t.Fatalf("cache = %+v ok=%v, want the banner cached as a success", cached, ok)
	}
}

// A CLI that prints its banner on stderr and then lingers past the budget
// answered before it was killed. Reading stderr only after the deadline
// classification lost that answer and reported a timeout for a working agent —
// the same bug #213 reported, one stream over.
func TestProbeVersionStderrBannerBeforeDeadlineWins(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "stderrcli")
	body := "#!/bin/sh\n" +
		"echo 'stderr banner' >&2\n" +
		"sleep 30\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	version, err := probeVersionWithTimeout(script, false, 2*time.Second)
	if err != nil {
		t.Fatalf("a stderr banner delivered before the deadline must win: %v", err)
	}
	if version != "stderr banner" {
		t.Fatalf("version = %q, want the stderr banner", version)
	}
}

// One click on Test must cost one probe: the connectivity check resolves the
// binary and forces exactly one fresh --version run.
func TestTestAgentProbesOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "codex")
	counter := filepath.Join(dir, "spawns")
	body := "#!/bin/sh\n" +
		"echo run >> '" + counter + "'\n" +
		"echo 'codex 1.2.3'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	// PATH names only the fixture directory, so the registry's "codex"
	// resolves to it and nothing else can answer.
	t.Setenv("PATH", dir)

	h := &handler{}
	req := httptest.NewRequest(http.MethodPost, "/api/agents/codex/test", nil)
	req.SetPathValue("name", "codex")
	rec := httptest.NewRecorder()
	h.testAgent(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK      bool   `json:"ok"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if !out.OK || out.Version != "codex 1.2.3" {
		t.Fatalf("response = %+v, want ok with the banner", out)
	}
	if got := spawnCount(t, counter); got != 1 {
		t.Fatalf("spawns = %d, want 1 — one click must cost one probe", got)
	}
}

// locateAgent is the roster's budget-exhausted path: install state without
// spawning the CLI.
func TestLocateAgentDoesNotProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "codex")
	counter := filepath.Join(dir, "spawns")
	body := "#!/bin/sh\necho run >> '" + counter + "'\necho 'codex 1.2.3'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	t.Setenv("PATH", dir)

	k, ok := agents.ByName("codex")
	if !ok {
		t.Fatal("codex missing from the registry")
	}
	base := locateAgent(k)
	if !base.Installed || base.Path != script {
		t.Fatalf("locateAgent = %+v, want the resolved fixture path", base)
	}
	if base.Version != "" {
		t.Fatalf("locateAgent version = %q, want empty", base.Version)
	}
	if got := spawnCount(t, counter); got != 0 {
		t.Fatalf("spawns = %d, want 0 — install state must not run the CLI", got)
	}
}
