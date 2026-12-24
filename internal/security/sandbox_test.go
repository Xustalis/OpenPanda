// SPDX-License-Identifier: AGPL-3.0-or-later

package security

import (
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

// The allow-list has to match the platform the adapter actually runs on. A
// Windows python started with only the POSIX names set cannot find its own
// install root (SYSTEMROOT) or user site-packages (APPDATA), which surfaces as
// "the compute node cannot launch agents" rather than as a missing variable.
func TestSandboxEnvCarriesThisPlatformsEssentials(t *testing.T) {
	want := []string{"PATH"}
	if runtime.GOOS == "windows" {
		want = append(want, "SYSTEMROOT", "PATHEXT", "TEMP", "APPDATA", "USERPROFILE")
	} else {
		want = append(want, "HOME")
	}
	for _, k := range want {
		t.Setenv(k, "x")
	}
	env := NewSandbox("").Env()
	for _, k := range want {
		found := false
		for _, kv := range env {
			if strings.EqualFold(kv, k+"=x") {
				found = true
			}
		}
		if !found {
			t.Errorf("%s missing from the %s sandbox env: %v", k, runtime.GOOS, env)
		}
	}
}

// An unset variable must be omitted, not forwarded as empty: HOME="" reads as a
// configured-but-broken home to several CLIs, which then fail instead of
// falling back to the OS default.
func TestSandboxEnvOmitsUnsetVariables(t *testing.T) {
	for _, kv := range NewSandbox("").Env("INJECTED=v") {
		if strings.HasSuffix(kv, "=") {
			t.Errorf("empty variable forwarded to the child: %q", kv)
		}
	}
}

func TestSandboxEnvDoesNotLeakSecrets(t *testing.T) {
	// Simulate unrelated secrets in the parent process env; the sandbox env
	// allowlist must not forward them to the (potentially remote) subprocess.
	t.Setenv("OPENPANDA_TEST_SECRET", "hunter2")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "topsecret")

	env := NewSandbox("").Env("ANTHROPIC_API_KEY=k")
	for _, kv := range env {
		if strings.HasPrefix(kv, "OPENPANDA_TEST_SECRET=") || strings.HasPrefix(kv, "AWS_SECRET_ACCESS_KEY=") {
			t.Fatalf("sandbox env leaked a parent secret: %q", kv)
		}
	}
	// The explicitly injected credential is present.
	found := false
	for _, kv := range env {
		if kv == "ANTHROPIC_API_KEY=k" {
			found = true
		}
	}
	if !found {
		t.Fatalf("injected credential missing from sandbox env: %v", env)
	}
}

func TestSandboxApplySetsDirAndEnv(t *testing.T) {
	cmd := exec.Command("true")
	dir := t.TempDir() // native separators — Apply normalizes via filepath
	NewSandbox(dir).Apply(cmd, "FOO=bar")

	if cmd.Dir != dir {
		t.Fatalf("cmd.Dir = %q, want %q", cmd.Dir, dir)
	}
	hasFoo := false
	hasPath := false
	for _, kv := range cmd.Env {
		if kv == "FOO=bar" {
			hasFoo = true
		}
		if strings.HasPrefix(kv, "PATH=") {
			hasPath = true
		}
	}
	if !hasFoo {
		t.Fatalf("extra env not applied: %v", cmd.Env)
	}
	if !hasPath {
		t.Fatalf("PATH missing from sandbox env: %v", cmd.Env)
	}
}

// TestBackendMissingFailsClosed pins what a missing backend means per mode:
// both standard and strict promise OS confinement and must refuse to run the
// child without it. Only off permits an unconfined subprocess.
func TestBackendMissingFailsClosed(t *testing.T) {
	for _, mode := range []Mode{ModeOff, ModeStandard, ModeStrict} {
		t.Run(string(mode), func(t *testing.T) {
			err := backendMissing(mode, "bwrap is not on PATH")
			if mode == ModeOff {
				if err != nil {
					t.Fatalf("off must remain usable without a backend: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrSandboxUnavailable) {
				t.Fatalf("err = %v, want ErrSandboxUnavailable", err)
			}
			if !strings.Contains(err.Error(), "bwrap") || !strings.Contains(err.Error(), string(mode)) {
				t.Fatalf("err = %v, want the requested mode and missing binary named", err)
			}
		})
	}
}

func TestBasePolicyClonesSlices(t *testing.T) {
	before := BasePolicy()
	t.Cleanup(func() { SetBasePolicy(before) })

	wp := make([]string, 1, 4)
	wp[0] = "/a"
	SetBasePolicy(Policy{Mode: ModeStandard, AllowNetwork: true, WritablePaths: wp})
	wp[0] = "/mutated"

	p1 := BasePolicy()
	p1.WritablePaths = append(p1.WritablePaths, "/b")
	p2 := BasePolicy()
	if len(p2.WritablePaths) != 1 || p2.WritablePaths[0] != "/a" {
		t.Fatalf("BasePolicy shared slice backing array: got %v, want [/a]", p2.WritablePaths)
	}
}
