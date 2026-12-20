// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestAccessibilityCommandInjectionSafety(t *testing.T) {
	payloads := []string{
		`Finder"; doShellScript("id"); //`,
		`App' + $(whoami) + "\nrm -rf /`,
		"Backslash\\and\nnewline\r`calc`",
	}
	for _, p := range payloads {
		macCmd := macOSAccessibilityCmd(context.Background(), p, 9999)
		args := macCmd.Args
		if len(args) < 7 || args[4] != macOSAccessibilityScript || args[5] != "--" {
			t.Fatalf("unexpected macOS osascript args shape: %v", args)
		}
		if strings.Contains(args[4], p) {
			t.Fatalf("macOS JXA script interpolated untrusted appName %q", p)
		}
		if args[6] != strings.TrimSpace(p) {
			t.Fatalf("macOS argv appName = %q, want %q", args[6], strings.TrimSpace(p))
		}
		if args[7] != "500" {
			t.Fatalf("macOS maxElements not clamped: got %q, want 500", args[7])
		}

		winCmd := windowsUIACmd(context.Background(), p, -5)
		if len(winCmd.Args) < 4 || winCmd.Args[3] != windowsUIAScript {
			t.Fatalf("unexpected Windows PowerShell args shape: %v", winCmd.Args)
		}
		if strings.Contains(winCmd.Args[3], p) {
			t.Fatalf("Windows PowerShell script interpolated untrusted appName %q", p)
		}
		if !slices.Contains(winCmd.Env, "OPENPANDA_UIA_APP="+strings.TrimSpace(p)) {
			t.Fatalf("Windows env missing OPENPANDA_UIA_APP for %q", p)
		}
		if !slices.Contains(winCmd.Env, "OPENPANDA_UIA_MAX=60") {
			t.Fatalf("Windows maxElements not clamped to default 60: %v", winCmd.Env)
		}
	}
}
