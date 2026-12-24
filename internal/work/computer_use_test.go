// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/security"
)

func TestComputerUseTrustZoneAndEphemeralScreenshotCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock scripts used in this test")
	}
	tmp := t.TempDir()

	// Create mock panda-screen and panda-input scripts.
	screenScript := filepath.Join(tmp, "panda-screen")
	if err := os.WriteFile(screenScript, []byte("#!/bin/sh\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = \"--out\" ]; then out=\"$2\"; shift 2; else shift; fi\ndone\nprintf 'PNG_EPHEMERAL_BYTES' > \"$out\"\necho \"$out\"\n"), 0o755); err != nil {
		t.Fatalf("write mock panda-screen: %v", err)
	}
	inputScript := filepath.Join(tmp, "panda-input")
	if err := os.WriteFile(inputScript, []byte("#!/bin/sh\necho \"executed:$*\"\n"), 0o755); err != nil {
		t.Fatalf("write mock panda-input: %v", err)
	}

	ctrl := NewComputerUseController(tmp)
	ctx := context.Background()

	// 1. Public / untrusted zones must be hard-rejected.
	err := ctrl.WithEphemeralScreen(ctx, "public", "", func(string, []byte) error { return nil })
	if !errors.Is(err, ErrTrustZoneDenied) {
		t.Fatalf("expected ErrTrustZoneDenied for public zone, got %v", err)
	}
	if _, err := ctrl.ExecuteInput(ctx, "peer", true, "pos"); !errors.Is(err, ErrTrustZoneDenied) {
		t.Fatalf("expected ErrTrustZoneDenied for peer zone, got %v", err)
	}

	// 2. Ephemeral screenshot succeeds inside mesh zone AND is guaranteed deleted afterward.
	var capturedPath string
	var capturedBytes []byte
	err = ctrl.WithEphemeralScreen(ctx, "mesh", "1", func(path string, b []byte) error {
		capturedPath = path
		capturedBytes = append([]byte(nil), b...)
		if _, statErr := os.Stat(path); statErr != nil {
			return statErr
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithEphemeralScreen mesh: %v", err)
	}
	if string(capturedBytes) != "PNG_EPHEMERAL_BYTES" {
		t.Fatalf("unexpected screenshot bytes: %q", string(capturedBytes))
	}
	if _, statErr := os.Stat(capturedPath); !os.IsNotExist(statErr) {
		t.Fatalf("SECURITY VIOLATION: ephemeral screenshot was NOT deleted: %s (err=%v)", capturedPath, statErr)
	}

	// 3. Desktop input enforces Tier-2 grant and verb allowlist.
	if _, err := ctrl.ExecuteInput(ctx, "mesh", false, "click", "100,200"); !errors.Is(err, ErrInputGrantRequired) {
		t.Fatalf("expected ErrInputGrantRequired without Tier-2 grant, got %v", err)
	}
	if _, err := ctrl.ExecuteInput(ctx, "mesh", true, "rm -rf /"); !errors.Is(err, ErrInvalidInputVerb) {
		t.Fatalf("expected ErrInvalidInputVerb for disallowed verb, got %v", err)
	}
	out, err := ctrl.ExecuteInput(ctx, "local", true, "click", "120,240")
	if err != nil || !strings.Contains(out, "executed:click 120,240") {
		t.Fatalf("expected valid local click to succeed, got out=%q err=%v", out, err)
	}

	// 4. S0 secrets are blocked on "type".
	if _, err := ctrl.ExecuteInput(ctx, "local", true, "type", "ANTHROPIC_API_KEY=sk-ant-super-secret"); !errors.Is(err, security.ErrS0Blocked) {
		t.Fatalf("expected ErrS0Blocked for S0 type input, got %v", err)
	}

	// 5. Subprocess env is filtered and error output is redacted.
	t.Setenv("OPENAI_API_KEY", "sk-openai-env-leak")
	envLog := filepath.Join(tmp, "cu_env.log")
	failInput := filepath.Join(tmp, "panda-input")
	if err := os.WriteFile(failInput, []byte("#!/bin/sh\nenv >> \""+envLog+"\"\necho \"ANTHROPIC_API_KEY=sk-input-err-secret\"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err = ctrl.ExecuteInput(ctx, "local", true, "click", "10,20")
	if err == nil {
		t.Fatal("expected failure from mock panda-input")
	}
	if strings.Contains(out, "sk-input-err-secret") || strings.Contains(err.Error(), "sk-input-err-secret") {
		t.Fatalf("panda-input error leaked secret: out=%q err=%v", out, err)
	}
	if rawEnv, rerr := os.ReadFile(envLog); rerr == nil && strings.Contains(string(rawEnv), "sk-openai-env-leak") {
		t.Fatal("panda-input inherited OPENAI_API_KEY")
	}
}
