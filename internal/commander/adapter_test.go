// SPDX-License-Identifier: AGPL-3.0-or-later

package commander

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
)

// fakeAdapter writes a known JSON result to stdout, so we can test the
// process bridge without invoking a real LLM CLI.
const fakeAdapter = `#!/usr/bin/env python3
import json, sys
req = json.loads(sys.stdin.read())
print(json.dumps({"ok": True, "result": "hello from " + req.get("prompt", ""), "exit_code": 0}))
`

func TestRunAdapterProcess(t *testing.T) {
	dir := t.TempDir()
	adapterPath := filepath.Join(dir, "fake.py")
	if err := os.WriteFile(adapterPath, []byte(fakeAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir // redirect the constant for this test
	defer func() { adapterDir = oldDir }()

	calls := 0
	ctx := WithPromptDelivered(context.Background(), func() { calls++ })
	res := runAdapterProcess(ctx, "fake.py", "PANDA", "", nil)
	if !res.OK {
		t.Fatalf("adapter failed: %+v", res)
	}
	if res.Result != "hello from PANDA" {
		t.Fatalf("unexpected result: %q", res.Result)
	}
	if calls != 1 {
		t.Fatalf("legacy adapter delivery callbacks = %d, want 1", calls)
	}
}

// echoRequestAdapter hands the parsed stdin request back, so the test can
// assert exactly which fields crossed the wire.
const echoRequestAdapter = `#!/usr/bin/env python3
import json, sys
req = json.loads(sys.stdin.read())
print(json.dumps({"ok": True, "result": json.dumps(req, sort_keys=True), "exit_code": 0}))
`

// TestRunAdapterProcessCarriesCommand: a card-declared argv template
// (ledger.Agent.Command via WithAgentCommand) rides the request's "cmd"
// field to generic.py; absent the context value the key stays off the wire.
func TestRunAdapterProcessCarriesCommand(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "echo.py"), []byte(echoRequestAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()

	ctx := WithAgentCommand(context.Background(), "zcode run --headless {prompt}")
	res := runAdapterProcess(ctx, "echo.py", "p", "", nil)
	if !res.OK {
		t.Fatalf("adapter failed: %+v", res)
	}
	if !strings.Contains(res.Result, `"cmd": "zcode run --headless {prompt}"`) {
		t.Fatalf("cmd template not on the wire: %s", res.Result)
	}

	res = runAdapterProcess(context.Background(), "echo.py", "p", "", nil)
	if !res.OK {
		t.Fatalf("adapter failed: %+v", res)
	}
	if strings.Contains(res.Result, `"cmd"`) {
		t.Fatalf("cmd must stay off the request when unset: %s", res.Result)
	}
}

func TestRunAdapterMissingBinary(t *testing.T) {
	oldDir := adapterDir
	adapterDir = t.TempDir() // no adapters here
	defer func() { adapterDir = oldDir }()

	res := runAdapterProcess(context.Background(), "nope.py", "x", "", nil)
	if res.OK {
		t.Fatalf("expected failure for missing adapter")
	}
}

// failingAdapter reports a task failure over the wire: ok=false plus the
// exit code the CLI died with, a session id and token count.
const failingAdapter = `#!/usr/bin/env python3
import json, sys
req = json.loads(sys.stdin.read())
print(json.dumps({"ok": False, "result": "cli exploded", "exit_code": 42,
                  "tokens": 7, "cost": 0.02, "session_id": "s-1"}))
`

// TestRunAdapterResultDecodesWireContract is the result-envelope regression:
// the adapter reports failure details in snake_case keys ("exit_code",
// "session_id"), and every one must survive the decode — before AgentResult
// carried explicit tags, Go's case-insensitive-but-not-underscore matching
// dropped "exit_code" entirely, so timeouts (124), missing binaries (127)
// and malformed requests (2) all reported as exit 0 upstream.
func TestRunAdapterResultDecodesWireContract(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "boom.py"), []byte(failingAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()

	res := runAdapterProcess(context.Background(), "boom.py", "x", "", nil)
	if res.OK {
		t.Fatal("ok=false adapter must report failure")
	}
	if res.ExitCode != 42 {
		t.Fatalf("exit_code = %d, want 42 decoded from the wire", res.ExitCode)
	}
	if res.Result != "cli exploded" || res.Tokens != 7 || res.SessionID != "s-1" {
		t.Fatalf("wire fields lost in decode: %+v", res)
	}
}

func TestModelEnvInjectsProvider(t *testing.T) {
	env := modelEnv(config.ModelConfig{
		BaseURL: "https://api.deepseek.com/anthropic",
		APIKey:  "sk-test",
		Model:   "deepseek-chat",
	})
	want := map[string]string{
		"ANTHROPIC_BASE_URL": "https://api.deepseek.com/anthropic",
		"ANTHROPIC_API_KEY":  "sk-test",
		"ANTHROPIC_MODEL":    "deepseek-chat",
	}
	for _, kv := range env {
		for k, v := range want {
			if kv == k+"="+v {
				delete(want, k)
			}
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing env entries: %v", want)
	}
}

func TestModelEnvRejectsUnsupportedProviderMapping(t *testing.T) {
	env := modelEnvForAdapter(config.ModelConfig{
		APIType: config.APITypeOpenAI, BaseURL: "https://api.openai.com/v1", APIKey: "sk-test", Model: "gpt-4o",
	}, "claude_code", "claude_code.py")
	if len(env) != 0 {
		t.Fatalf("openai config must not be mapped to Claude env: %v", env)
	}
}

func TestAdapterCredentialEnvIsWhitelisted(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "anthropic-secret")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "anthropic-token")
	t.Setenv("OPENAI_API_KEY", "openai-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "unrelated")
	env := adapterCredentialEnv("codex", "codex.py")
	if len(env) != 1 || env[0] != "OPENAI_API_KEY=openai-secret" {
		t.Fatalf("codex credential env = %v, want only OpenAI key", env)
	}
}

func TestMergeAdapterEnvInjectedValueWinsWithoutDuplicates(t *testing.T) {
	got := mergeAdapterEnv(
		[]string{"PATH=/bin", "ANTHROPIC_API_KEY=native", "OPENAI_API_KEY=openai"},
		[]string{"ANTHROPIC_API_KEY=panda", "ANTHROPIC_MODEL=model"},
	)
	want := []string{"PATH=/bin", "ANTHROPIC_API_KEY=panda", "OPENAI_API_KEY=openai", "ANTHROPIC_MODEL=model"}
	if len(got) != len(want) {
		t.Fatalf("merged env = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("merged env[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

// TestAdapterPathRejectsTraversal verifies adapter names are flat filenames
// (P2-5): anything path-like (.., separators, absolute) is a traversal attempt
// and must be rejected before it reaches exec.CommandContext.
func TestAdapterPathRejectsTraversal(t *testing.T) {
	for _, name := range []string{"", ".", "..", "../evil.py", "a/b.py", `a\b.py`, "/etc/passwd"} {
		if _, err := adapterPath(name); err == nil {
			t.Fatalf("adapterPath(%q): expected error", name)
		}
	}
	p, err := adapterPath("claude_code.py")
	if err != nil {
		t.Fatalf("valid adapter name rejected: %v", err)
	}
	if p == "" {
		t.Fatal("empty path for valid adapter name")
	}
}

func TestResolveAdapterDirEnvOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(adapterDirEnv, dir)
	if got := resolveAdapterDir(); got != dir {
		t.Fatalf("resolveAdapterDir = %q, want env override %q", got, dir)
	}
}

// TestResolveAdapterDirWalksUpFromCwd covers repo-subdir runs: `panda` started
// from webui/ (or any nested checkout dir) must still find the checkout's
// adapters/ by walking up from the process cwd. The walk is opt-in unless the
// binary itself lives in that checkout (see the untrusted test below), which
// is what makes `go run` work without giving every directory a say.
func TestResolveAdapterDirWalksUpFromCwd(t *testing.T) {
	root := t.TempDir()
	adapters := filepath.Join(root, "adapters")
	if err := os.MkdirAll(adapters, 0o755); err != nil {
		t.Fatalf("mkdir adapters: %v", err)
	}
	nested := filepath.Join(root, "webui", "app")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	oldDir := adapterDir
	adapterDir = "adapters" // the production default
	defer func() { adapterDir = oldDir }()
	t.Setenv(devAdaptersEnv, "1")
	t.Chdir(nested)

	if got := resolveAdapterDir(); got != adapters {
		t.Fatalf("resolveAdapterDir from %q = %q, want ancestor %q", nested, got, adapters)
	}
}

// TestResolveAdapterDirIgnoresUntrustedCheckout is the security half: running
// an installed binary inside a repository that happens to contain adapters/
// must not execute that repository's scripts. Without the dev opt-in and with
// the binary outside the tree, the cwd candidate is skipped.
func TestResolveAdapterDirIgnoresUntrustedCheckout(t *testing.T) {
	root := t.TempDir()
	attack := filepath.Join(root, "adapters")
	if err := os.MkdirAll(attack, 0o755); err != nil {
		t.Fatalf("mkdir adapters: %v", err)
	}
	oldDir := adapterDir
	adapterDir = "adapters"
	defer func() { adapterDir = oldDir }()
	t.Setenv(devAdaptersEnv, "")
	t.Chdir(root)

	if got := resolveAdapterDir(); got == attack {
		t.Fatalf("resolveAdapterDir trusted an untrusted checkout's %q", attack)
	}
}

// TestResolveAdapterDirFallsBackToInstallPath verifies the no-match fallback
// names a stable path beside the running binary, not the cwd: the cwd fallback
// is how an untrusted checkout's adapters/ would have been executed after
// every trusted lookup failed.
func TestResolveAdapterDirFallsBackToInstallPath(t *testing.T) {
	empty := t.TempDir()
	oldDir := adapterDir
	adapterDir = "adapters"
	defer func() { adapterDir = oldDir }()
	t.Setenv(devAdaptersEnv, "")
	t.Chdir(empty)

	got := resolveAdapterDir()
	if !filepath.IsAbs(got) {
		t.Fatalf("resolveAdapterDir fallback = %q, want absolute", got)
	}
	if want := filepath.Join(empty, "adapters"); got == want {
		t.Fatalf("resolveAdapterDir fallback = %q, want an install path, not the cwd", got)
	}
}

// slowAdapter reads the request and then sleeps far past any test budget,
// simulating an adapter that ignores the advertised timeout_s.
const slowAdapter = `#!/usr/bin/env python3
import json, sys, time
req = json.loads(sys.stdin.read())
time.sleep(3600)
print(json.dumps({"ok": True, "result": "done", "exit_code": 0}))
`

// TestAdapterHardTimeout verifies P1-18: an adapter that ignores the timeout
// advertised in its request is killed by the Go-side hard deadline instead of
// running forever.
func TestAdapterHardTimeout(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "slow.py"), []byte(slowAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()
	oldTimeout := adapterHardTimeout
	adapterHardTimeout = 300 * time.Millisecond
	defer func() { adapterHardTimeout = oldTimeout }()
	// The enforced limit is max(adapterHardTimeout, advertised+grace), so the
	// advertised budget AND the grace must shrink with it — otherwise the
	// default 600s timeout_s (or the 30s grace under a shrunken timeout_s)
	// wins the max and the "hard" deadline sits tens of seconds out.
	oldAdvertised := adapterTimeoutS
	adapterTimeoutS = 1
	defer func() { adapterTimeoutS = oldAdvertised }()
	oldGrace := hardTimeoutGrace
	hardTimeoutGrace = 100 * time.Millisecond
	defer func() { hardTimeoutGrace = oldGrace }()

	start := time.Now()
	res := runAdapterProcess(context.Background(), "slow.py", "x", "", nil)
	elapsed := time.Since(start)

	if res.OK {
		t.Fatalf("sleeping adapter reported success")
	}
	if res.ExitCode != 124 {
		t.Fatalf("exit code = %d, want 124 (hard timeout)", res.ExitCode)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("hard timeout not enforced promptly: %v", elapsed)
	}
}

// TestAdapterSilenceHeartbeatNotes verifies the always-on watchdog posts
// "still running, no output" progress notes while an adapter sits silent —
// even with the silence kill disabled — so a stalled run looks alive-but-
// quiet on the task card instead of frozen.
func TestAdapterSilenceHeartbeatNotes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "slow.py"), []byte(slowAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()
	oldHB := silenceHeartbeat
	silenceHeartbeat = 100 * time.Millisecond
	defer func() { silenceHeartbeat = oldHB }()
	// End the run via the hard timeout shortly after the first heartbeat —
	// the kill is not what this test measures.
	oldTimeout := adapterHardTimeout
	adapterHardTimeout = 600 * time.Millisecond
	defer func() { adapterHardTimeout = oldTimeout }()
	oldAdvertised := adapterTimeoutS
	adapterTimeoutS = 0
	defer func() { adapterTimeoutS = oldAdvertised }()
	oldGrace := hardTimeoutGrace
	hardTimeoutGrace = 50 * time.Millisecond
	defer func() { hardTimeoutGrace = oldGrace }()

	var mu sync.Mutex
	var notes []string
	ctx := WithProgress(context.Background(), func(note, kind string) {
		mu.Lock()
		notes = append(notes, note)
		mu.Unlock()
	})
	res := runAdapterProcess(ctx, "slow.py", "x", "", nil)
	if res.OK {
		t.Fatalf("sleeping adapter reported success")
	}
	mu.Lock()
	defer mu.Unlock()
	var heartbeats int
	for _, n := range notes {
		if strings.Contains(n, "no output for") {
			heartbeats++
		}
	}
	if heartbeats == 0 {
		t.Fatalf("no silence heartbeat notes in %v", notes)
	}
}

// startThenSilentAdapter emits one raw stderr line then goes quiet forever —
// the mid-run wedge the tight silence limit exists to catch. The line is
// deliberately not an adapter protocol frame: raw stderr is the CLI speaking,
// so the startup grace window is already closed by the time the silence starts.
const startThenSilentAdapter = `#!/usr/bin/env python3
import json, sys, time
req = json.loads(sys.stdin.read())
print("cli started", file=sys.stderr, flush=True)
time.sleep(3600)
print(json.dumps({"ok": True, "result": "done", "exit_code": 0}))
`

// TestAdapterSilenceKill verifies the watchdog aborts an adapter that goes
// silent mid-run past the configured silence limit — a wedged run dies early
// and reports itself stalled instead of burning the full agent budget.
func TestAdapterSilenceKill(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "slow.py"), []byte(startThenSilentAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()
	oldSilence := silenceTimeout
	silenceTimeout = 200 * time.Millisecond
	defer func() { silenceTimeout = oldSilence }()
	oldHB := silenceHeartbeat
	silenceHeartbeat = 100 * time.Millisecond
	defer func() { silenceHeartbeat = oldHB }()

	start := time.Now()
	res := runAdapterProcess(context.Background(), "slow.py", "x", "", nil)
	if res.OK {
		t.Fatalf("silent adapter reported success")
	}
	if res.ExitCode != 124 || !strings.Contains(res.Result, "silence timeout") {
		t.Fatalf("res = %+v, want stalled exit-124 silence timeout", res)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("silence kill not enforced promptly: %v", time.Since(start))
	}
}

// toolThenSilentAdapter speaks one raw line (closing the startup grace),
// announces a tool call, then goes silent for longer than the silence limit
// before reporting the result — a build or test suite that produces no output
// while it runs.
const toolThenSilentAdapter = `#!/usr/bin/env python3
import json, sys, time
req = json.loads(sys.stdin.read())
print("cli started", file=sys.stderr, flush=True)
print(json.dumps({"type": "event", "ev": "tool_use", "id": "t1", "name": "Bash"}), file=sys.stderr, flush=True)
time.sleep(0.6)
print(json.dumps({"type": "event", "ev": "tool_result", "tool_use_id": "t1"}), file=sys.stderr, flush=True)
print(json.dumps({"ok": True, "result": "built", "exit_code": 0}))
`

// TestAdapterToolInFlightSurvivesSilence pins the long-task case: silence
// while a tool call is in flight is the tool's own runtime, not a wedge. A
// full-repo build or test suite emits nothing for minutes; killing it at the
// silence limit truncated exactly the long-horizon work the orchestrator is
// for. The hard timeout still bounds the run.
func TestAdapterToolInFlightSurvivesSilence(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "toolsilent.py"), []byte(toolThenSilentAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()
	oldSilence := silenceTimeout
	silenceTimeout = 200 * time.Millisecond
	defer func() { silenceTimeout = oldSilence }()
	oldHB := silenceHeartbeat
	silenceHeartbeat = 100 * time.Millisecond
	defer func() { silenceHeartbeat = oldHB }()

	start := time.Now()
	res := runAdapterProcess(context.Background(), "toolsilent.py", "x", "", nil)
	elapsed := time.Since(start)
	if !res.OK {
		t.Fatalf("res = %+v, want success: a tool in flight must not be killed as stalled", res)
	}
	if res.Result != "built" {
		t.Fatalf("result = %q, want built", res.Result)
	}
	if elapsed < 550*time.Millisecond {
		t.Fatalf("run finished in %v, before the simulated tool returned", elapsed)
	}
}

// TestAdapterStartupGraceKill covers the pre-first-output window: a CLI whose// first model call legitimately emits nothing for a while must not be killed
// at the silence limit — that just respawns into the same wait — but a
// process that never produces anything still dies, bounded by the startup
// grace rather than the full hard timeout.
func TestAdapterStartupGraceKill(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "slow.py"), []byte(slowAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()
	oldSilence := silenceTimeout
	silenceTimeout = 200 * time.Millisecond
	defer func() { silenceTimeout = oldSilence }()
	oldGrace := adapterStartupGrace
	adapterStartupGrace = 600 * time.Millisecond
	defer func() { adapterStartupGrace = oldGrace }()
	oldHB := silenceHeartbeat
	silenceHeartbeat = 100 * time.Millisecond
	defer func() { silenceHeartbeat = oldHB }()

	start := time.Now()
	res := runAdapterProcess(context.Background(), "slow.py", "x", "", nil)
	elapsed := time.Since(start)
	if res.OK {
		t.Fatalf("silent adapter reported success")
	}
	if res.ExitCode != 124 || !strings.Contains(res.Result, "startup grace") {
		t.Fatalf("res = %+v, want stalled exit-124 startup grace", res)
	}
	// The grace — not the 200ms silence limit — must have been the bound.
	if elapsed < 550*time.Millisecond {
		t.Fatalf("killed at %v, before startup grace 600ms", elapsed)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("startup grace not enforced promptly: %v", elapsed)
	}
}

// spawnThenSilentAdapter emits only the adapter's own spawn bookkeeping and
// then nothing — no model output ever arrives.
const spawnThenSilentAdapter = `#!/usr/bin/env python3
import json, sys, time
req = json.loads(sys.stdin.read())
print(json.dumps({"type": "event", "ev": "tool_use", "phase": "spawn",
                  "id": "t", "name": "t", "input": {"argc": 1}}),
      file=sys.stderr, flush=True)
time.sleep(3600)
print(json.dumps({"ok": True, "result": "done", "exit_code": 0}))
`

// TestAdapterStartupGraceSurvivesSpawnBookkeeping pins the pre-first-output
// window against the adapter's own startup frame: {"phase":"spawn"} says the
// task was handed to the CLI, not that a model has spoken. It used to count
// as output, so the grace window closed the instant the process started and
// could never apply no matter what silence_s was set to.
func TestAdapterStartupGraceSurvivesSpawnBookkeeping(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "slow.py"), []byte(spawnThenSilentAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()
	oldSilence := silenceTimeout
	silenceTimeout = 200 * time.Millisecond
	defer func() { silenceTimeout = oldSilence }()
	oldGrace := adapterStartupGrace
	adapterStartupGrace = 600 * time.Millisecond
	defer func() { adapterStartupGrace = oldGrace }()
	oldHB := silenceHeartbeat
	silenceHeartbeat = 100 * time.Millisecond
	defer func() { silenceHeartbeat = oldHB }()

	start := time.Now()
	res := runAdapterProcess(context.Background(), "slow.py", "x", "", nil)
	elapsed := time.Since(start)
	if res.OK {
		t.Fatalf("silent adapter reported success")
	}
	if res.ExitCode != 124 || !strings.Contains(res.Result, "startup grace") {
		t.Fatalf("res = %+v, want exit-124 startup grace; the spawn frame must not close the window", res)
	}
	if elapsed < 550*time.Millisecond {
		t.Fatalf("killed at %v, before startup grace 600ms — the spawn frame counted as output", elapsed)
	}
}

// TestProgressWriterOutputTracking separates liveness from output: spawn
// bookkeeping, progress heartbeats and session handles only mark activity,
// while raw stderr and real agent events mark output.
func TestProgressWriterOutputTracking(t *testing.T) {
	cases := []struct {
		name   string
		line   string
		output bool
	}{
		{"spawn bookkeeping", `{"type":"event","ev":"tool_use","phase":"spawn","id":"t"}`, false},
		{"progress heartbeat", `{"type":"progress","note":"still running"}`, false},
		{"session handle", `{"type":"event","ev":"session","id":"s1"}`, false},
		{"agent text", `{"type":"event","ev":"text","text":"hello"}`, true},
		{"agent tool use", `{"type":"event","ev":"tool_use","id":"t","name":"Bash"}`, true},
		{"raw stderr", "cli started", true},
	}
	for _, tc := range cases {
		var activity, output bool
		w := &progressWriter{
			onActivity: func() { activity = true },
			onOutput:   func() { output = true },
		}
		if _, err := w.Write([]byte(tc.line + "\n")); err != nil {
			t.Fatalf("%s: write: %v", tc.name, err)
		}
		if !activity {
			t.Fatalf("%s: no activity recorded", tc.name)
		}
		if output != tc.output {
			t.Fatalf("%s: output=%v, want %v", tc.name, output, tc.output)
		}
	}
}

// TestSessionWatchdogRespectsTurnState pins the session-mode silence rules the
// one-shot path already proved: the kill only applies while a turn is in
// flight (a pooled session resting between rounds is not stalled), and a
// turn's pre-first-output window gets the startup grace while mid-turn
// silence keeps the tight limit.
func TestSessionWatchdogRespectsTurnState(t *testing.T) {
	oldGrace := adapterStartupGrace
	adapterStartupGrace = 250 * time.Millisecond
	defer func() { adapterStartupGrace = oldGrace }()

	newSess := func() *agentSession {
		s := &agentSession{stderr: &progressWriter{}}
		return s
	}

	// Idle between turns: stale lastAct must never kill — inTurn is false.
	idle := newSess()
	ictx, icancel := context.WithCancel(context.Background())
	idle.cancel = icancel
	idle.lastAct.Store(time.Now().Add(-time.Hour).UnixNano())
	go idle.watchSilence(ictx, 100*time.Millisecond, 80*time.Millisecond, adapterStartupGrace)
	time.Sleep(300 * time.Millisecond)
	if idle.isDead() {
		t.Fatalf("idle session killed — the watchdog must only guard in-flight turns")
	}
	icancel()

	// In-flight turn, nothing emitted yet: the startup grace — not the
	// silence limit — bounds the kill.
	startup := newSess()
	sctx, scancel := context.WithCancel(context.Background())
	defer scancel()
	startup.cancel = scancel
	startup.inTurn.Store(true)
	startup.lastAct.Store(time.Now().UnixNano())
	start := time.Now()
	go startup.watchSilence(sctx, 100*time.Millisecond, 80*time.Millisecond, adapterStartupGrace)
	deadline := time.After(3 * time.Second)
	for !startup.isDead() {
		select {
		case <-deadline:
			t.Fatalf("startup-stalled session never killed")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if e := time.Since(start); e < 200*time.Millisecond {
		t.Fatalf("startup window killed at %v — silence limit 100ms beat the 250ms grace", e)
	}

	// Mid-turn silence after output began: the tight limit applies.
	mid := newSess()
	mctx, mcancel := context.WithCancel(context.Background())
	defer mcancel()
	mid.cancel = mcancel
	mid.inTurn.Store(true)
	mid.turnSeen.Store(true)
	mid.lastAct.Store(time.Now().UnixNano())
	mstart := time.Now()
	go mid.watchSilence(mctx, 100*time.Millisecond, 80*time.Millisecond, adapterStartupGrace)
	mdeadline := time.After(3 * time.Second)
	for !mid.isDead() {
		select {
		case <-mdeadline:
			t.Fatalf("mid-turn-stalled session never killed")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if e := time.Since(mstart); e > 2*time.Second {
		t.Fatalf("mid-turn kill took %v — silence limit 100ms not enforced", e)
	}
}

func TestSessionWatchdogStallReturnsExit124AndSessionID(t *testing.T) {
	for _, tc := range []struct {
		name     string
		turnSeen bool
		limit    time.Duration
		grace    time.Duration
		wantMsg  string
	}{
		{"mid_turn_silence", true, 80 * time.Millisecond, 250 * time.Millisecond, "silence timeout"},
		{"startup_grace", false, 60 * time.Millisecond, 120 * time.Millisecond, "startup grace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatalf("pipe: %v", err)
			}
			defer w.Close()
			sctx, scancel := context.WithCancel(context.Background())
			defer scancel()
			s := &agentSession{
				stdout: r,
				dec:    json.NewDecoder(r),
				stderr: &progressWriter{tools: &toolCounter{}},
				cancel: scancel,
			}
			if _, err := s.stderr.Write([]byte(`{"type":"event","ev":"session","id":"sess-123"}` + "\n")); err != nil {
				t.Fatalf("write session event: %v", err)
			}
			s.inTurn.Store(true)
			s.turnSeen.Store(tc.turnSeen)
			s.lastAct.Store(time.Now().UnixNano())

			go s.watchSilence(sctx, tc.limit, 50*time.Millisecond, tc.grace)
			res := s.await(context.Background(), func() {})
			if res.OK {
				t.Fatalf("res.OK = true, want false")
			}
			if res.ExitCode != 124 {
				t.Fatalf("ExitCode = %d, want 124 (result=%q)", res.ExitCode, res.Result)
			}
			if res.SessionID != "sess-123" {
				t.Fatalf("SessionID = %q, want sess-123", res.SessionID)
			}
			if !strings.Contains(res.Result, tc.wantMsg) {
				t.Fatalf("Result = %q, want substring %q", res.Result, tc.wantMsg)
			}
		})
	}
}

func TestSessionWatchdogResetsHeartbeatAfterActivity(t *testing.T) {
	var count atomic.Int32
	sctx, scancel := context.WithCancel(context.Background())
	defer scancel()
	s := &agentSession{
		stderr: &progressWriter{
			tools: &toolCounter{},
			sink: func(note, _ string) {
				if strings.Contains(note, "agent still running") {
					count.Add(1)
				}
			},
		},
		cancel: scancel,
	}
	s.inTurn.Store(true)
	s.turnSeen.Store(true)
	s.lastAct.Store(time.Now().UnixNano())

	// Use 200ms so the watchdog's 50ms minimum tick runs 4 times per interval
	// (matching production's heartbeat/4 cadence).
	go s.watchSilence(sctx, 0, 200*time.Millisecond, 0)

	deadline := time.After(time.Second)
	for count.Load() < 1 {
		select {
		case <-deadline:
			t.Fatalf("heartbeat count = %d, want >= 1", count.Load())
		case <-time.After(10 * time.Millisecond):
		}
	}
	// Reset activity: nextNote must drop back to 200ms instead of staying at
	// 400ms (2*heartbeat). Wait up to 340ms (strictly under 400ms).
	resetAt := time.Now()
	s.lastAct.Store(resetAt.UnixNano())
	deadline = time.After(340 * time.Millisecond)
	for count.Load() < 2 {
		select {
		case <-deadline:
			t.Fatalf("heartbeat count after activity reset = %d after %v, want >= 2 (nextNote did not reset)", count.Load(), time.Since(resetAt))
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// TestAdapterCandidateDirsFollowsSymlink verifies a packaged install layout:
// the real binary lives at <prefix>/bin/panda with adapters beside it under
// <prefix>/adapters, and a symlink on PATH (~/.local/bin/panda) resolves back
// to it. The candidate list must include <prefix>/adapters when handed the
// symlink path, or the spawned adapter would die with a missing path.
func TestAdapterCandidateDirsFollowsSymlink(t *testing.T) {
	prefix := t.TempDir()
	if err := os.MkdirAll(filepath.Join(prefix, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(prefix, "bin", "panda")
	if err := os.WriteFile(real, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Normalize prefix the same way EvalSymlinks does — on macOS /var is a
	// symlink to /private/var, so the candidate under the real binary reports
	// /private/... while t.TempDir() handed us /var/... .
	if resolved, err := filepath.EvalSymlinks(prefix); err == nil {
		prefix = resolved
	}
	want := filepath.Join(prefix, "adapters")

	// Symlinks are unsupported on Windows without privileges; skip there.
	link := filepath.Join(t.TempDir(), "panda")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	found := false
	for _, cand := range adapterCandidateDirs(link) {
		if sameAbs(cand, want) {
			found = true
		}
	}
	if !found {
		t.Fatalf("adapterCandidateDirs(%q) missing %q (got %v)", link, want, adapterCandidateDirs(link))
	}
}

// TestAdapterCandidateDirsPrefersInstalledCopy pins the order: a stale
// adapters/ next to the PATH symlink must not outrank the scripts shipped
// beside the real binary. It did once, so a leftover ~/.local/adapters from
// an older layout silently kept running old adapter scripts.
func TestAdapterCandidateDirsPrefersInstalledCopy(t *testing.T) {
	prefix := t.TempDir()
	if err := os.MkdirAll(filepath.Join(prefix, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(prefix, "bin", "panda")
	if err := os.WriteFile(real, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(prefix); err == nil {
		prefix = resolved
	}
	installed := filepath.Join(prefix, "adapters")

	// Symlinks are unsupported on Windows without privileges; skip there.
	link := filepath.Join(t.TempDir(), "panda")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	// The stale sibling a previous layout leaves behind: dir(link)/../adapters.
	stale := filepath.Join(filepath.Dir(filepath.Dir(link)), "adapters")

	idxInstalled, idxStale := -1, -1
	for i, cand := range adapterCandidateDirs(link) {
		if idxInstalled < 0 && sameAbs(cand, installed) {
			idxInstalled = i
		}
		if idxStale < 0 && sameAbs(cand, stale) {
			idxStale = i
		}
	}
	if idxInstalled < 0 || idxStale < 0 {
		t.Fatalf("candidates must name both the install and the stale sibling: %v", adapterCandidateDirs(link))
	}
	if idxInstalled > idxStale {
		t.Fatalf("installed adapters rank after the stale sibling: %v", adapterCandidateDirs(link))
	}
}

// sameAbs compares two paths after absolutizing + cleaning, so the test works
// whether the caller hands an absolute or relative link path.
func sameAbs(a, b string) bool {
	aa, err := filepath.Abs(a)
	if err != nil {
		return a == b
	}
	bb, err := filepath.Abs(b)
	if err != nil {
		return a == b
	}
	return filepath.Clean(aa) == filepath.Clean(bb)
}

// loopingAdapter streams tool_use events forever — the non-converging model
// the Go-side tool-call fuse exists for. Without a kill, the run would hang
// until the hard timeout.
const loopingAdapter = `#!/usr/bin/env python3
import json, sys, time
req = json.loads(sys.stdin.read())
i = 0
while True:
    sys.stderr.write(json.dumps({"type": "event", "ev": "tool_use", "name": "loop", "id": "c%d" % i}) + "\n")
    sys.stderr.flush()
    i += 1
    time.sleep(0.01)
`

// TestAdapterToolCallCapKillsRunaway: an adapter emitting tool calls past the
// fuse gets killed — the wall-clock timeout is a corpse bound, not a loop
// bound, and adapters that ignore max_turns otherwise burn tokens until it.
func TestAdapterToolCallCapKillsRunaway(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "loop.py"), []byte(loopingAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()
	oldCap := adapterToolCallCap
	adapterToolCallCap = 8
	defer func() { adapterToolCallCap = oldCap }()

	var seen atomic.Int64
	ctx := WithAgentEvents(context.Background(), func(ev AgentEvent) { seen.Add(1) })
	start := time.Now()
	res := runAdapterProcess(ctx, "loop.py", "p", "", nil)
	if res.OK {
		t.Fatal("runaway adapter must not report ok")
	}
	if res.ExitCode != 124 || !strings.Contains(res.Result, "tool-call budget") {
		t.Fatalf("capped result = code %d %q, want 124 + budget reason", res.ExitCode, res.Result)
	}
	if time.Since(start) > 30*time.Second {
		t.Fatalf("fuse did not kill promptly: %v", time.Since(start))
	}
	if seen.Load() > 8 {
		t.Fatalf("events past the cap still forwarded: %d", seen.Load())
	}
}

func TestAdapterToolCallCapKillsRunawayNilSink(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "loop.py"), []byte(loopingAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()
	oldCap := adapterToolCallCap
	adapterToolCallCap = 4
	defer func() { adapterToolCallCap = oldCap }()

	res := runAdapterProcess(context.Background(), "loop.py", "p", "", nil)
	if res.OK || res.ExitCode != 124 || res.Result != toolCallBudgetExhaustedMsg {
		t.Fatalf("nil-sink one-shot fuse = %+v, want exit 124 and %q", res, toolCallBudgetExhaustedMsg)
	}
}

const sessionLoopingAdapter = `#!/usr/bin/env python3
import json, sys, time
req = json.loads(sys.stdin.readline())
sys.stderr.write("diag before loop\n")
sys.stderr.write(json.dumps({"type": "event", "ev": "session", "id": "ses_loop"}) + "\n")
sys.stderr.flush()
i = 0
while True:
    sys.stderr.write(json.dumps({"type": "event", "ev": "tool_use", "name": "loop", "id": "c%d" % i}) + "\n")
    sys.stderr.flush()
    i += 1
    time.sleep(0.01)
`

func TestAdapterSessionToolCallFuseContractAndNilSink(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "claude_code.py"), []byte(sessionLoopingAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()
	oldCap := adapterToolCallCap
	adapterToolCallCap = 4
	defer func() { adapterToolCallCap = oldCap }()

	for _, tc := range []struct {
		name    string
		nilSink bool
	}{
		{name: "with sink", nilSink: false},
		{name: "nil sink", nilSink: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			poolCtx, pool := WithSessionPool(context.Background())
			defer pool.CloseAll()
			ctx := WithAgentName(poolCtx, "claude_code")
			var seen atomic.Int64
			if !tc.nilSink {
				ctx = WithAgentEvents(ctx, func(ev AgentEvent) {
					if ev.Ev == "tool_use" {
						seen.Add(1)
					}
				})
			}
			res, ok := pool.turn(ctx, "claude_code|claude_code.py", "claude_code.py", AdapterRequest{Prompt: "p", TimeoutS: 30, Session: true}, t.TempDir(), nil, func() {})
			if !ok {
				t.Fatal("expected session turn to return fuse verdict rather than falling back one-shot")
			}
			if res.OK || res.ExitCode != 124 || res.Result != toolCallBudgetExhaustedMsg {
				t.Fatalf("session fuse = %+v, want exit 124 and %q", res, toolCallBudgetExhaustedMsg)
			}
			if !res.WorkObserved {
				t.Fatalf("session fuse must report WorkObserved=true: %+v", res)
			}
			if res.SessionID != "ses_loop" {
				t.Fatalf("session fuse lost SessionID: %+v", res)
			}
			if !strings.Contains(res.Stderr, "diag before loop") {
				t.Fatalf("session fuse lost Stderr: %q", res.Stderr)
			}
			if !tc.nilSink && seen.Load() > 4 {
				t.Fatalf("events past session cap still forwarded: %d", seen.Load())
			}
		})
	}
}

const sessionOnceAdapter = `#!/usr/bin/env python3
import json, sys, time
_ = json.loads(sys.stdin.readline())
sys.stdout.write(json.dumps({"ok": True, "result": "done", "exit_code": 0}) + "\n")
sys.stdout.flush()
time.sleep(0.5)
`

func TestAdapterSessionClearsEvSinkOnExit(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "claude_code.py"), []byte(sessionOnceAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()

	poolCtx, pool := WithSessionPool(context.Background())
	defer pool.CloseAll()
	var calls atomic.Int64
	ctx := WithAgentEvents(WithAgentName(poolCtx, "claude_code"), func(ev AgentEvent) {
		calls.Add(1)
	})
	const key = "claude_code|claude_code.py"
	res, ok := pool.turn(ctx, key, "claude_code.py", AdapterRequest{Prompt: "p", TimeoutS: 30, Session: true}, t.TempDir(), nil, func() {})
	if !ok || !res.OK {
		t.Fatalf("turn failed: ok=%v res=%+v", ok, res)
	}
	pool.mu.Lock()
	s := pool.live[key]
	pool.mu.Unlock()
	if s == nil {
		t.Fatal("expected live session after successful turn")
	}
	s.stderr.mu.Lock()
	sink := s.stderr.evSink
	s.stderr.mu.Unlock()
	if sink != nil {
		t.Fatal("s.stderr.evSink must be cleared when turn exits")
	}
	_, _ = s.stderr.Write([]byte(`{"type":"event","ev":"text","text":"late"}` + "\n"))
	if calls.Load() != 0 {
		t.Fatalf("finished turn's sink invoked after turn exit: %d calls", calls.Load())
	}
}

const sessionFastResultAdapter = `#!/usr/bin/env python3
import json, sys, time
_ = json.loads(sys.stdin.readline())
sys.stderr.write(json.dumps({"type": "event", "ev": "session", "id": "ses-fast-1"}) + "\n")
sys.stderr.flush()
sys.stdout.write(json.dumps({"ok": True, "result": "done", "exit_code": 0, "session_id": "ses-fast-1"}) + "\n")
sys.stdout.flush()
time.sleep(0.5)
`

func TestAdapterSessionDeliversEnvelopeSessionBeforeClear(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "claude_code.py"), []byte(sessionFastResultAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()

	poolCtx, pool := WithSessionPool(context.Background())
	defer pool.CloseAll()
	var sessionCalls atomic.Int64
	ctx := WithAgentEvents(WithAgentName(poolCtx, "claude_code"), func(ev AgentEvent) {
		if ev.Ev == "session" && ev.ID == "ses-fast-1" {
			sessionCalls.Add(1)
		}
	})
	const key = "claude_code|claude_code.py"
	res, ok := pool.turn(ctx, key, "claude_code.py", AdapterRequest{Prompt: "p", TimeoutS: 30, Session: true}, t.TempDir(), nil, func() {})
	if !ok || !res.OK {
		t.Fatalf("turn failed: ok=%v res=%+v", ok, res)
	}
	if got := sessionCalls.Load(); got != 1 {
		t.Fatalf("expected session event exactly once before turn exit, got %d", got)
	}
	time.Sleep(150 * time.Millisecond)
	if got := sessionCalls.Load(); got != 1 {
		t.Fatalf("expected session event not to duplicate after stderr drain, got %d", got)
	}
}

// sessionAnnouncingAdapter announces its minted session as an event (the
// adapter-side contract for checkpointing a killed run) and then hangs — so
// only the Go-side kill can end it, and the envelope never gets written.
const sessionAnnouncingAdapter = `#!/usr/bin/env python3
import json, sys, time
req = json.loads(sys.stdin.read())
sys.stderr.write(json.dumps({"type": "event", "ev": "session", "id": "ses_ann123"}) + "\n")
sys.stderr.flush()
time.sleep(3600)
print(json.dumps({"ok": True, "result": "done", "exit_code": 0}))
`

// TestAdapterKillPathsKeepAnnouncedSession: a run killed before its result
// envelope — startup watchdog here — must still report the session the
// adapter announced mid-stream. Without the latch the checkpoint was dropped
// and the orchestrator's retry cold-started, re-burning the whole run.
func TestAdapterKillPathsKeepAnnouncedSession(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ann.py"), []byte(sessionAnnouncingAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()
	oldSilence := silenceTimeout
	silenceTimeout = 200 * time.Millisecond
	defer func() { silenceTimeout = oldSilence }()
	// A session announcement is liveness, not model output. The startup grace
	// still applies; leaving its production value here made this test wait 180s.
	oldGrace := adapterStartupGrace
	adapterStartupGrace = 600 * time.Millisecond
	defer func() { adapterStartupGrace = oldGrace }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res := runAdapterProcess(ctx, "ann.py", "p", "", nil)
	if res.OK || res.ExitCode != 124 || !strings.Contains(res.Result, "startup grace") {
		t.Fatalf("killed run = %+v, want startup watchdog failure 124", res)
	}
	if res.SessionID != "ses_ann123" {
		t.Fatalf("session = %q, want the announced ses_ann123", res.SessionID)
	}
}

// TestAdapterSessionEventWithoutSinkIsLatched: the checkpoint latch must not
// depend on a transcript consumer — a run with no WithAgentEvents sink still
// reports its announced session when killed.
func TestAdapterSessionEventWithoutSinkIsLatched(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ann.py"), []byte(sessionAnnouncingAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()
	oldTimeout := adapterHardTimeout
	adapterHardTimeout = 300 * time.Millisecond
	defer func() { adapterHardTimeout = oldTimeout }()
	oldAdvertised := adapterTimeoutS
	adapterTimeoutS = 1
	defer func() { adapterTimeoutS = oldAdvertised }()
	oldGrace := hardTimeoutGrace
	hardTimeoutGrace = 100 * time.Millisecond
	defer func() { hardTimeoutGrace = oldGrace }()

	// No WithAgentEvents — the latch lives on the writer, not the sink.
	res := runAdapterProcess(context.Background(), "ann.py", "p", "", nil)
	if res.ExitCode != 124 || res.SessionID != "ses_ann123" {
		t.Fatalf("hard-killed run = code %d session %q, want 124 + ses_ann123", res.ExitCode, res.SessionID)
	}
}

// TestAdapterSessionEventReachesSink: the minted session must reach the
// structured-event sink mid-run — the run loop persists it as the task's
// resume checkpoint the moment it arrives, so a kill before the result
// envelope still leaves a consumable handle. The sink copy also carries the
// adapter file that minted it (checkpoint resume is adapter-affine).
func TestAdapterSessionEventReachesSink(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ann.py"), []byte(sessionAnnouncingAdapter), 0o755); err != nil {
		t.Fatalf("write adapter: %v", err)
	}
	oldDir := adapterDir
	adapterDir = dir
	defer func() { adapterDir = oldDir }()
	oldTimeout := adapterHardTimeout
	adapterHardTimeout = 300 * time.Millisecond
	defer func() { adapterHardTimeout = oldTimeout }()
	oldAdvertised := adapterTimeoutS
	adapterTimeoutS = 1
	defer func() { adapterTimeoutS = oldAdvertised }()
	oldGrace := hardTimeoutGrace
	hardTimeoutGrace = 100 * time.Millisecond
	defer func() { hardTimeoutGrace = oldGrace }()

	var gotID, gotAdapter string
	ctx := WithAgentEvents(context.Background(), func(ev AgentEvent) {
		if ev.Ev == "session" {
			gotID, gotAdapter = ev.ID, ev.Adapter
		}
	})
	res := runAdapterProcess(ctx, "ann.py", "p", "", nil)
	if res.ExitCode != 124 || res.SessionID != "ses_ann123" {
		t.Fatalf("hard-killed run = code %d session %q, want 124 + ses_ann123", res.ExitCode, res.SessionID)
	}
	if gotID != "ses_ann123" {
		t.Fatalf("sink session id = %q, want ses_ann123 (checkpoint must persist mid-run)", gotID)
	}
	if gotAdapter != "ann.py" {
		t.Fatalf("sink adapter = %q, want ann.py (resume is adapter-affine)", gotAdapter)
	}
}

// TestResumeAdapterAffinity: buildAdapterRequest only sends the resume handle
// to the adapter that minted it — a fallback onto a different adapter must
// drop the foreign id instead of feeding it a session it cannot parse.
func TestResumeAdapterAffinity(t *testing.T) {
	ctx := WithResume(context.Background(), "sess-9", "opencode.py")

	req, _, refusal := buildAdapterRequest(ctx, "opencode.py", "p", "")
	if refusal != nil || req.Resume != "sess-9" {
		t.Fatalf("same-adapter resume = %q refusal %v, want sess-9", req.Resume, refusal)
	}
	req, _, refusal = buildAdapterRequest(ctx, "claude_code.py", "p", "")
	if refusal != nil || req.Resume != "" {
		t.Fatalf("foreign-adapter resume = %q refusal %v, want dropped", req.Resume, refusal)
	}
	// Unknown producer (legacy row): the offer stands — dropping it would
	// strand every session checkpoint written before the column existed.
	req, _, refusal = buildAdapterRequest(WithResume(context.Background(), "sess-old", ""), "claude_code.py", "p", "")
	if refusal != nil || req.Resume != "sess-old" {
		t.Fatalf("legacy resume = %q refusal %v, want sess-old", req.Resume, refusal)
	}
}

// TestBuildAdapterRequestCarriesConsent: the operator's tier-2 consent must
// reach the adapter subprocess, or a CLI that gates its own tool calls keeps
// auto-denying what a human just approved (issue #165). Restricted is the
// narrower promise and outranks consent.
func TestBuildAdapterRequestCarriesConsent(t *testing.T) {
	req, _, refusal := buildAdapterRequest(WithAuthorized(context.Background()), "claude_code.py", "p", "")
	if refusal != nil || !req.Authorized {
		t.Fatalf("consented request: authorized=%v refusal=%v, want true", req.Authorized, refusal)
	}
	req, _, refusal = buildAdapterRequest(context.Background(), "claude_code.py", "p", "")
	if refusal != nil || req.Authorized {
		t.Fatalf("unconsented request: authorized=%v refusal=%v, want false", req.Authorized, refusal)
	}
	req, _, refusal = buildAdapterRequest(WithAuthorized(WithRestricted(context.Background())), "claude_code.py", "p", "")
	if refusal != nil || !req.Restricted || req.Authorized {
		t.Fatalf("restricted consent: restricted=%v authorized=%v refusal=%v, want restricted only",
			req.Restricted, req.Authorized, refusal)
	}
}

// TestAdapterScriptNamesTheMissingFile: the spawn site used to hand an
// unresolved path to Python, which answered with its own ENOENT — no directory,
// no hint, and indistinguishable from a real agent failure to the retry loop.
// adapterScript answers first, and the message carries the three facts a user
// needs: which adapter, which path, which directory was searched.
func TestAdapterScriptNamesTheMissingFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(adapterDirEnv, dir)

	path, err := adapterScript("claude_code.py")
	if err == nil {
		t.Fatalf("resolved %q for a script that does not exist", path)
	}
	msg := err.Error()
	if !errors.Is(err, ErrAdapterUnavailable) {
		t.Fatalf("error = %v, want ErrAdapterUnavailable", err)
	}
	if !strings.Contains(msg, filepath.Join(dir, "claude_code.py")) {
		t.Fatalf("message %q does not name the expected path", msg)
	}
	if !strings.Contains(msg, dir) {
		t.Fatalf("message %q does not name the adapter dir", msg)
	}

	// A directory in the script's place is the same class of problem: the
	// interpreter would fail on it and say nothing useful.
	if err := os.Mkdir(filepath.Join(dir, "dir.py"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := adapterScript("dir.py"); !errors.Is(err, ErrAdapterUnavailable) {
		t.Fatalf("directory-in-place error = %v, want ErrAdapterUnavailable", err)
	}

	// And the happy path still resolves, so the check cannot fail closed.
	if err := os.WriteFile(filepath.Join(dir, "real.py"), []byte("#!/usr/bin/env python3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := adapterScript("real.py"); err != nil || got != filepath.Join(dir, "real.py") {
		t.Fatalf("adapterScript(real.py) = %q, %v", got, err)
	}
}

// TestAdapterUnavailableClassifier pins the strings that reach it after a
// round-trip through AgentResult → Result.Stderr, where no error value survives.
func TestAdapterUnavailableClassifier(t *testing.T) {
	unavailable := []string{
		"adapter unavailable: \"claude_code.py\" is not at /opt/x/adapters/claude_code.py (adapter dir /opt/x/adapters — …)",
		"no Python 3 interpreter found for adapter claude_code.py — install Python 3 or set OPENPANDA_PYTHON",
		"python3: can't open file '/private/tmp/adapters/claude_code.py': [Errno 2] No such file or directory",
	}
	for _, text := range unavailable {
		if !AdapterUnavailable(text) {
			t.Fatalf("AdapterUnavailable(%q) = false, want true", text)
		}
	}
	// An agent reporting its own missing file is a task failure, not an
	// install problem: retrying and reviewing must both stay available.
	failures := []string{
		"",
		"flaky",
		"open config/app.yaml: no such file or directory",
		"cannot find module ./src/index.ts",
	}
	for _, text := range failures {
		if AdapterUnavailable(text) {
			t.Fatalf("AdapterUnavailable(%q) = true, want false", text)
		}
	}
}

func TestClaudeNativeProviderEnvironmentSurvivesSandbox(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "native-key")
	t.Setenv("ANTHROPIC_BASE_URL", "https://relay.example")
	t.Setenv("ANTHROPIC_MODEL", "custom-model")
	t.Setenv("ANTHROPIC_DEFAULT_SONNET_MODEL", "custom-sonnet")
	t.Setenv("OPENAI_API_KEY", "unrelated")
	got := adapterCredentialEnv("claude_code", "claude_code.py")
	assertEnv(t, got, map[string]string{"ANTHROPIC_API_KEY": "native-key", "ANTHROPIC_BASE_URL": "https://relay.example", "ANTHROPIC_MODEL": "custom-model", "ANTHROPIC_DEFAULT_SONNET_MODEL": "custom-sonnet"})
	for _, entry := range got {
		if strings.HasPrefix(entry, "OPENAI_API_KEY=") {
			t.Fatal("unrelated credential forwarded")
		}
	}
}

func TestClaudeInjectionClearsNativeModelAliases(t *testing.T) {
	native := []string{"ANTHROPIC_AUTH_TOKEN=native", "ANTHROPIC_DEFAULT_OPUS_MODEL=native", "ANTHROPIC_DEFAULT_SONNET_MODEL=native", "ANTHROPIC_DEFAULT_HAIKU_MODEL=native", "CLAUDE_CODE_SUBAGENT_MODEL=native"}
	injected := modelEnv(config.ModelConfig{BaseURL: "https://api.deepseek.com/anthropic", APIKey: "new-key", Model: "deepseek-chat"})
	merged := mergeAdapterEnv(native, injected)
	assertEnv(t, merged, map[string]string{"ANTHROPIC_AUTH_TOKEN": "", "ANTHROPIC_DEFAULT_OPUS_MODEL": "", "ANTHROPIC_DEFAULT_SONNET_MODEL": "", "ANTHROPIC_DEFAULT_HAIKU_MODEL": "", "CLAUDE_CODE_SUBAGENT_MODEL": "", "OPENPANDA_INJECTED_MODEL": "1"})
}

// A run that never launched must not announce a hand-off: the round stamps its
// steer notes read on that announcement, and a refused launch never handed the
// prompt to anything. An unregistered context stays silent (probes, non-task
// runs), so the announcement is opt-in.
func TestRefusedLaunchDoesNotAnnounceDelivery(t *testing.T) {
	PromptDelivered(context.Background()) // no callback registered: must not panic
	var calls int
	ctx := WithPromptDelivered(context.Background(), func() { calls++ })
	res := runAdapterProcess(ctx, "definitely-not-an-adapter.py", "hello", t.TempDir(), nil)
	if res.OK {
		t.Fatal("a missing adapter reported success")
	}
	if calls != 0 {
		t.Fatalf("a refused launch announced delivery %d times", calls)
	}
}

func TestPythonAdapterDoesNotAcknowledgeStartupFailure(t *testing.T) {
	for _, mode := range []string{"one-shot", "session"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(adapterDirEnv, dir)
			name := "claude_code.py"
			harness, err := os.ReadFile(filepath.Join("..", "..", "adapters", "_harness.py"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "_harness.py"), harness, 0o600); err != nil {
				t.Fatal(err)
			}
			claude, err := os.ReadFile(filepath.Join("..", "..", "adapters", name))
			if err != nil {
				t.Fatal(err)
			}
			// Route the real adapter's agent launcher to an absent binary in
			// the fixture directory without consulting the developer's PATH.
			failedChild := strings.Replace(string(claude),
				"return harness.resolve_binary(BINARIES, default=\"claude\")",
				"return os.path.abspath('absent-panda-test-cli.exe')", 1)
			if failedChild == string(claude) {
				t.Fatal("failed to isolate the Claude CLI launcher")
			}
			for _, script := range []string{
				"def broken(\n",
				`print('{"ok":false,"result":"adapter initialization failed","exit_code":1}')`,
				`import json, sys
req = json.loads(sys.stdin.readline())
print('{"type":"prompt_delivered"}', file=sys.stdout if req.get("session") else sys.stderr, flush=True)
print('{"ok":false,"result":"legacy parser receipt before missing CLI","exit_code":127}', flush=True)`,
				failedChild,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o600); err != nil {
					t.Fatal(err)
				}
				ctx := WithAgentName(context.Background(), "claude_code")
				if mode == "session" {
					var pool *AgentSessions
					ctx, pool = WithSessionPool(WithSessionMode(ctx))
					t.Cleanup(pool.CloseAll)
				}
				calls := 0
				ctx = WithPromptDelivered(ctx, func() { calls++ })
				res := runAdapterProcess(ctx, name, "prompt is still queued", dir, nil)
				if res.OK || calls != 0 {
					t.Fatalf("startup failure result = %+v, delivery callbacks = %d", res, calls)
				}
			}
		})
	}
}

func TestPythonAdapterRejectsPromptBeforeTransport(t *testing.T) {
	const script = `
import json, pathlib, sys
req = json.loads(sys.stdin.readline())
pathlib.Path(req["cwd"], "prompt.txt").write_text(req["prompt"], encoding="utf-8")
print('{"ok":true,"result":"received","exit_code":0}', flush=True)
`
	for _, session := range []bool{false, true} {
		name := "one-shot"
		if session {
			name = "session"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(adapterDirEnv, dir)
			const adapter = "claude_code.py"
			if err := os.WriteFile(filepath.Join(dir, adapter), []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := WithAgentName(context.Background(), "claude_code")
			if session {
				var pool *AgentSessions
				ctx, pool = WithSessionPool(WithSessionMode(ctx))
				defer pool.CloseAll()
			}
			ctx = WithPromptHandoff(ctx, func() error { return errors.New("pending note withdrawn") })
			calls := 0
			ctx = WithPromptDelivered(ctx, func() { calls++ })
			res := runAdapterProcess(ctx, adapter, "withdrawn text", dir, nil)
			if res.OK || res.Result != "pending note withdrawn" || calls != 0 {
				t.Fatalf("refused handoff = %+v, acknowledgements = %d", res, calls)
			}
			marker := filepath.Join(dir, "prompt.txt")
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("adapter received withheld prompt: %v", err)
			}
			ctx = WithPromptHandoff(ctx, func() error { return nil })
			if res := runAdapterProcess(ctx, adapter, "approved text", dir, nil); !res.OK || calls != 1 {
				t.Fatalf("allowed handoff = %+v, acknowledgements = %d", res, calls)
			}
			got, err := os.ReadFile(marker)
			if err != nil || string(got) != "approved text" {
				t.Fatalf("received prompt = %q, %v", got, err)
			}
		})
	}
}

func TestLegacyPythonAdapterAcknowledgesObservedWork(t *testing.T) {
	const script = `
import json, pathlib, sys, time
req = json.loads(sys.stdin.readline())
print('{"type":"event","ev":"tool_use","name":"dummy"}', file=sys.stderr, flush=True)
deadline = time.monotonic() + 4
while not pathlib.Path("tool-seen").exists() and time.monotonic() < deadline:
    time.sleep(0.02)
if not req.get("session"):
    sys.exit(2)
print('{"ok":false,"result":"failed after tool use","exit_code":2}', flush=True)
for line in sys.stdin:
    print('{"ok":false,"result":"next turn failed before work","exit_code":2}', flush=True)
`
	for _, mode := range []string{"one-shot", "session"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(adapterDirEnv, dir)
			const name = "claude_code.py"
			if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := WithAgentName(context.Background(), "claude_code")
			ctx = WithAgentEvents(ctx, func(ev AgentEvent) {
				if ev.Ev == "tool_use" {
					if err := os.WriteFile(filepath.Join(dir, "tool-seen"), nil, 0o600); err != nil {
						t.Error(err)
					}
				}
			})
			calls := 0
			ctx = WithPromptDelivered(ctx, func() { calls++ })
			if mode == "session" {
				var pool *AgentSessions
				ctx, pool = WithSessionPool(WithSessionMode(ctx))
				t.Cleanup(pool.CloseAll)
			}
			res := runAdapterProcess(ctx, name, "first", dir, nil)
			if res.OK || res.ExitCode != 2 || !res.WorkObserved || calls != 1 {
				t.Fatalf("failed result after tool use = %+v, delivery callbacks = %d", res, calls)
			}
			if mode == "session" {
				res = runAdapterProcess(ctx, name, "next", dir, nil)
				if res.OK || res.Result != "next turn failed before work" || calls != 1 {
					t.Fatalf("next turn without work = %+v, delivery callbacks = %d", res, calls)
				}
			}
		})
	}
}

func TestPythonAdapterAcknowledgesReadBeforeReturning(t *testing.T) {
	const script = `
import os, sys, time
import _harness as harness

def reply(prompt, session=False, receipt=False):
    code, out, _ = harness.run_plain(
        [sys.executable, "-c", "import sys; print(sys.stdin.read())"], input=prompt)
    if code or out.strip() != prompt:
        harness.emit(False, "child did not receive the prompt", 1)
        return
    if session:
        harness.session_prompt_delivered(receipt)
    marker = prompt + ".ack"
    until = time.monotonic() + 4
    while not os.path.isfile(marker) and time.monotonic() < until:
        time.sleep(0.02)
    if not os.path.isfile(marker):
        harness.emit(False, "delivery callback did not run", 1)
    else:
        harness.emit(True, prompt, 0)

request = harness.read_request_lined()
reply(request.prompt, request.session, request.prompt_receipt)
if request.session:
    for turn in harness.read_turn_lines():
        reply(turn["text"], True, turn.get("prompt_receipt"))
`
	dir := t.TempDir()
	t.Setenv(adapterDirEnv, dir)
	harness, err := os.ReadFile(filepath.Join("..", "..", "adapters", "_harness.py"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "_harness.py"), harness, 0o600); err != nil {
		t.Fatal(err)
	}
	const adapter = "claude_code.py"
	if err := os.WriteFile(filepath.Join(dir, adapter), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	base := WithAgentName(context.Background(), "claude_code")
	check := func(ctx context.Context, prompt string) {
		t.Helper()
		calls := 0
		ctx = WithPromptDelivered(ctx, func() {
			calls++
			if err := os.WriteFile(filepath.Join(workDir, prompt+".ack"), []byte("delivered"), 0o600); err != nil {
				t.Error(err)
			}
		})
		res := runAdapterProcess(ctx, adapter, prompt, workDir, nil)
		if !res.OK || res.Result != prompt || calls != 1 {
			t.Fatalf("run %q: %+v, delivery callbacks = %d", prompt, res, calls)
		}
	}
	check(base, "one-shot")
	sessionCtx, pool := WithSessionPool(WithSessionMode(base))
	defer pool.CloseAll()
	check(sessionCtx, "fresh-session")
	check(sessionCtx, "follow-up")
}

func TestSessionReceiptSurvivesAdapterExit(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(adapterDirEnv, dir)
	const name = "claude_code.py"
	const script = `
import sys, json
req = json.loads(sys.stdin.readline())
if not req.get("session"):
    print('{"ok":false,"result":"unexpected one-shot replay","exit_code":1}', flush=True)
    sys.exit()
print('{"type":"prompt_delivered","stage":"agent"}', flush=True)
print('{"ok":true,"result":"first turn","exit_code":0}', flush=True)
sys.stdin.readline()
print('{"type":"prompt_delivered","stage":"agent"}', flush=True)
print('{"ok":false,"result":"terminal failure after read","exit_code":1,"tokens":1}', flush=True)
`
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, pool := WithSessionPool(WithSessionMode(WithAgentName(context.Background(), "claude_code")))
	defer pool.CloseAll()
	calls := 0
	ctx = WithPromptDelivered(ctx, func() { calls++ })
	if res := runAdapterProcess(ctx, name, "first", dir, nil); !res.OK || calls != 1 {
		t.Fatalf("first result %+v, delivery callbacks %d", res, calls)
	}
	pool.mu.Lock()
	session := pool.live["claude_code|"+name]
	pool.mu.Unlock()
	if session == nil {
		t.Fatal("first turn did not keep a session")
	}
	ctx = WithExecutionProfiles(ctx, func(p AdapterExecutionProfile) {
		if p.Transport == "session_turn" {
			// Let the exit watcher finish before await reads stdout.
			deadline := time.Now().Add(4 * time.Second)
			for !session.isDead() && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if !session.isDead() {
				t.Error("adapter did not exit after flushing the second result")
			}
		}
	})
	res := runAdapterProcess(ctx, name, "second", dir, nil)
	if res.OK || res.Result != "terminal failure after read" || res.Tokens != 1 || calls != 2 {
		t.Fatalf("second result %+v, delivery callbacks %d", res, calls)
	}
}

func TestAdapterReceiptWithoutResultPreventsReplay(t *testing.T) {
	const name = "claude_code.py"
	dir := t.TempDir()
	t.Setenv(adapterDirEnv, dir)
	const script = `
import json, sys
req = json.loads(sys.stdin.readline())
if req.get("session") and req["prompt"] == "before handoff":
    sys.exit(1)
with open("launches", "a") as f:
    f.write(("session" if req.get("session") else "one-shot") + "\n")
if req["prompt"] != "before handoff":
    receipt = '{"type":"prompt_delivered","stage":"agent"}'
    print(receipt, file=sys.stdout if req.get("session") else sys.stderr, flush=True)
    print("503 Service unavailable", file=sys.stderr, flush=True)
    sys.exit(1)
print('{"ok":true,"result":"compatibility fallback","exit_code":0}', flush=True)
`
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, prompt, launch string
		session, wantOK      bool
	}{
		{"session after handoff", "after handoff", "session", true, false},
		{"one-shot after handoff", "after handoff", "one-shot", false, false},
		{"session before handoff", "before handoff", "one-shot", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			log := filepath.Join(workspace, "launches")
			ctx := WithAgentName(context.Background(), "claude_code")
			if tc.session {
				sessionCtx, pool := WithSessionPool(WithSessionMode(ctx))
				defer pool.CloseAll()
				ctx = sessionCtx
			}
			var atDelivery []byte
			receipts := 0
			ctx = WithPromptDelivered(ctx, func() {
				atDelivery, _ = os.ReadFile(log)
				receipts++
			})
			res := runAdapterProcess(ctx, name, tc.prompt, workspace, nil)
			launches, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if res.OK != tc.wantOK || receipts != 1 ||
				strings.TrimSpace(string(atDelivery)) != tc.launch || strings.TrimSpace(string(launches)) != tc.launch {
				t.Fatalf("result=%+v receipts=%d during=%q launches=%q", res, receipts, atDelivery, launches)
			}
			if !tc.wantOK && (replayableFailure(res) || agentFallbackEligible(res) || providerRescueEligible(ctx, name, res)) {
				t.Fatalf("unconfirmed prompt outcome eligible for fresh execution: %+v", res)
			}
		})
	}
}
