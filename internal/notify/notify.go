// SPDX-License-Identifier: AGPL-3.0-or-later

// Package notify delivers short desktop notifications through the platform's
// native mechanism (osascript on macOS, notify-send on Linux, a balloon tip
// on Windows). Delivery is best-effort: a missing helper is a no-op.
package notify

import (
	"os/exec"
	"runtime"
	"strings"
)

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

// OS shows a desktop notification. It blocks until the platform helper exits;
// callers on request or sweep paths should use OSAsync.
func OS(title, body string) {
	title = strings.TrimSpace(title)
	body = strings.TrimSpace(body)
	if body == "" {
		return
	}
	if title == "" {
		title = "OpenPanda"
	}
	switch runtime.GOOS {
	case "darwin":
		// Pass notification fields as argv so quotes or control sequences inside
		// peer/calendar text can never break out of the AppleScript literal.
		_ = exec.Command(
			"osascript",
			"-e", "on run argv",
			"-e", "display notification (item 1 of argv) with title (item 2 of argv)",
			"-e", "end run",
			"--", body, title,
		).Run()
	case "linux":
		if p, err := exec.LookPath("notify-send"); err == nil {
			_ = exec.Command(p, title, body).Run()
		}
	case "windows":
		// Pass title/body via environment variables into a single-quoted
		// PowerShell script so untrusted text cannot trigger $(...) expansion.
		ps := `Add-Type -AssemblyName System.Windows.Forms; $n = New-Object System.Windows.Forms.NotifyIcon; $n.Icon = [System.Drawing.SystemIcons]::Information; $n.Visible = $true; $n.ShowBalloonTip(4000, $env:OPENPANDA_NOTIFY_TITLE, $env:OPENPANDA_NOTIFY_BODY, [System.Windows.Forms.ToolTipIcon]::Info); Start-Sleep -Milliseconds 4200; $n.Dispose()`
		cmd := exec.Command("powershell", "-NoProfile", "-Command", ps)
		cmd.Env = append(cmd.Environ(),
			"OPENPANDA_NOTIFY_TITLE="+title,
			"OPENPANDA_NOTIFY_BODY="+body,
		)
		_ = cmd.Run()
	}
}

// OSAsync runs OS in its own goroutine so a slow platform helper never blocks
// a request handler or a background sweep.
func OSAsync(title, body string) {
	go OS(title, body)
}
