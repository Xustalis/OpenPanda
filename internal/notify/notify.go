// SPDX-License-Identifier: AGPL-3.0-or-later

// Package notify delivers short desktop notifications through the platform's
// native mechanism (osascript on macOS, notify-send on Linux, a balloon tip
// on Windows). Delivery is best-effort: a missing helper is a no-op.
package notify

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

const (
	notifyTimeout = 10 * time.Second
	maxAsyncSent  = 4
)

var osAsyncSem = make(chan struct{}, maxAsyncSent)

// Supported reports whether this build/platform has a way to show an OS
// notification.
func Supported() bool {
	switch runtime.GOOS {
	case "darwin", "windows":
		return true
	case "linux":
		_, err := exec.LookPath("notify-send")
		return err == nil
	default:
		return false
	}
}

func darwinNotifyCmd(ctx context.Context, title, body string) *exec.Cmd {
	// Pass notification fields as argv so quotes or control sequences inside
	// peer/calendar text can never break out of the AppleScript literal.
	return exec.CommandContext(
		ctx,
		"osascript",
		"-e", "on run argv",
		"-e", "display notification (item 1 of argv) with title (item 2 of argv)",
		"-e", "end run",
		"--", body, title,
	)
}

func linuxNotifyCmd(ctx context.Context, bin, title, body string) *exec.Cmd {
	// Separate flags from untrusted title/body strings with "--".
	return exec.CommandContext(ctx, bin, "--", title, body)
}

func windowsNotifyCmd(ctx context.Context, title, body string) *exec.Cmd {
	// Pass title/body via environment variables into a single-quoted
	// PowerShell script so untrusted text cannot trigger $(...) expansion.
	ps := `Add-Type -AssemblyName System.Windows.Forms; $n = New-Object System.Windows.Forms.NotifyIcon; $n.Icon = [System.Drawing.SystemIcons]::Information; $n.Visible = $true; $n.ShowBalloonTip(4000, $env:OPENPANDA_NOTIFY_TITLE, $env:OPENPANDA_NOTIFY_BODY, [System.Windows.Forms.ToolTipIcon]::Info); Start-Sleep -Milliseconds 4200; $n.Dispose()`
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command", ps)
	cmd.Env = append(cmd.Environ(),
		"OPENPANDA_NOTIFY_TITLE="+title,
		"OPENPANDA_NOTIFY_BODY="+body,
	)
	return cmd
}

// OS shows a desktop notification. It blocks until the platform helper exits or
// notifyTimeout elapses; callers on request or sweep paths should use OSAsync.
func OS(title, body string) {
	title = strings.TrimSpace(title)
	body = strings.TrimSpace(body)
	if body == "" {
		return
	}
	if title == "" {
		title = "OpenPanda"
	}
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		_ = darwinNotifyCmd(ctx, title, body).Run()
	case "linux":
		if p, err := exec.LookPath("notify-send"); err == nil {
			_ = linuxNotifyCmd(ctx, p, title, body).Run()
		}
	case "windows":
		_ = windowsNotifyCmd(ctx, title, body).Run()
	}
}

// OSAsync runs OS in a bounded background slot so a slow platform helper never
// blocks a request handler or spawns unbounded goroutines.
func OSAsync(title, body string) {
	select {
	case osAsyncSem <- struct{}{}:
		go func() {
			defer func() { <-osAsyncSem }()
			OS(title, body)
		}()
	default:
		// Best-effort notification: drop when all slots are busy.
	}
}
