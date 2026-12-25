// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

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
		// stderr carries it for CLIs that print the banner there and exit
		// non-zero; the fixture prints on stdout before failing.
		t.Fatalf("version = %q, want the banner even when the exit code is bad", version)
	}
	if got := spawnCount(t, counter); got != 1 {
		t.Fatalf("spawns = %d, want 1 (a failure is cached too)", got)
	}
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

// TestProbeVersionTimeoutNotCached pins the second half of #213: when the
// probe budget expires the verdict is "timeout", not "signal: killed", and it
// must not be cached — the next probe re-runs the CLI so a fresh answer (or a
// different verdict) can replace it.
//
// The cache map itself is the authority here, not the fixture's counter: a
// shell script killed mid-run by SIGKILL can leave no counter line behind
// (verified on darwin), so spawn counts are not observable for the killed
// run — which is exactly the run whose caching this test pins.
func TestProbeVersionTimeoutNotCached(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture")
	}
	// A budget short enough to keep the test fast against a fixture that
	// would answer only after 30s.
	old := versionProbeTimeout
	versionProbeTimeout = 300 * time.Millisecond
	defer func() { versionProbeTimeout = old }()

	script, _ := slowCLI(t, "late banner", 30)

	_, err := probeVersion(script, false)
	if err == nil {
		t.Fatal("expected the probe budget to surface as an error")
	}
	if !strings.Contains(err.Error(), "timed out") || strings.Contains(err.Error(), "signal: killed") {
		t.Fatalf("err = %v, want a timeout verdict, not a kill signal", err)
	}
	versionCacheMu.Lock()
	_, cached := versionCache[script]
	versionCacheMu.Unlock()
	if cached {
		t.Fatal("a timed-out probe left a cache entry — it must be re-probed")
	}
	// Serving the next call from a cache entry would also break the roster's
	// TTL semantics, so re-probe and confirm the fresh run times out the same
	// way rather than returning a remembered verdict.
	if _, err := probeVersion(script, false); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("second probe err = %v, want a fresh timeout verdict (not a cached one)", err)
	}
	versionCacheMu.Lock()
	_, cached = versionCache[script]
	versionCacheMu.Unlock()
	if cached {
		t.Fatal("the second timed-out probe also must not be cached")
	}
}

// TestProbeVersionBannerBeforeDeadlineWins pins the boundary: a CLI whose
// banner reached stdout before the budget expired was killed only after
// answering, so its answer counts — the roster caches the banner and the
// error stays ours (a raw "signal: killed" must not surface to the user as
// the agent's verdict).
func TestProbeVersionBannerBeforeDeadlineWins(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture")
	}
	// The budget must absorb race-detector slowdowns: under -race a process
	// spawn plus a pipe round-trip can take far longer than the 300ms a plain
	// run needs, and the banner must be on the wire before the deadline for
	// this test to exercise its contract at all. 2s is still far under the
	// 20s production ceiling.
	old := versionProbeTimeout
	versionProbeTimeout = 2 * time.Second
	defer func() { versionProbeTimeout = old }()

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

	version, err := probeVersion(script, false)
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
