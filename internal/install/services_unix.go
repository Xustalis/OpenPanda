// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !windows

package install

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// StopServices best-effort stops and removes the user-level daemon unit
// (LaunchAgent on macOS, user systemd unit on Linux — matching install.sh)
// as well as the console unit written by `panda service install`. Without
// removing the unit file, launchd reloads the plist on next login and spawns
// a deleted binary.
func StopServices() {
	_ = exec.Command("launchctl", "bootout", fmt.Sprintf("gui/%d/%s", os.Getuid(), NodeServiceLabel)).Run()
	_ = exec.Command("systemctl", "--user", "disable", "--now", NodeServiceUnitName).Run()
	if path := nodeServiceUnitPath(); path != "" {
		if err := os.Remove(path); err == nil && runtime.GOOS != "darwin" {
			_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		}
	}
	stopWebService()
}

func nodeServiceUnitPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "LaunchAgents", NodeServiceLabel+".plist")
	}
	return filepath.Join(home, ".config", "systemd", "user", NodeServiceUnitName)
}

// RestartDaemon best-effort bounces a registered node daemon so it picks up a
// freshly swapped binary (self-update replaces the file on disk, but a running
// daemon keeps its old image until the service manager restarts it).
//
// It only ever touches services that are already running: launchd kickstart -k
// runs only when the agent is loaded and reports "state = running", and
// systemctl's try-restart is a no-op for inactive or absent units. A daemon
// started by hand in a terminal is intentionally left alone — there is no
// service to bounce — so the update surfaces the restart hint instead.
// Failures are ignored for the same reason as StopServices.
func RestartDaemon() {
	svc := fmt.Sprintf("gui/%d/%s", os.Getuid(), NodeServiceLabel)
	if out, err := exec.Command("launchctl", "print", svc).Output(); err == nil &&
		strings.Contains(string(out), "state = running") {
		_ = exec.Command("launchctl", "kickstart", "-k", svc).Run()
	}
	if _, err := exec.LookPath("systemctl"); err == nil {
		_ = exec.Command("systemctl", "--user", "try-restart", NodeServiceUnitName).Run()
	}
}

// RestartWebService bounces the console's own unit after a binary swap. Without
// it an updated install keeps serving the old image from the panel process,
// and the version that answers the browser is not the version on disk. Same
// running-only contract as RestartDaemon.
func RestartWebService() {
	svc := fmt.Sprintf("gui/%d/%s", os.Getuid(), WebServiceLabel)
	if out, err := exec.Command("launchctl", "print", svc).Output(); err == nil &&
		strings.Contains(string(out), "state = running") {
		_ = exec.Command("launchctl", "kickstart", "-k", svc).Run()
	}
	if _, err := exec.LookPath("systemctl"); err == nil {
		_ = exec.Command("systemctl", "--user", "try-restart", WebServiceUnitName).Run()
	}
}

// webServiceUnitPath mirrors the path `panda service install` writes. The two
// must agree or StopServices removes nothing and the unit survives the binary.
func webServiceUnitPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "LaunchAgents", WebServiceLabel+".plist")
	}
	return filepath.Join(home, ".config", "systemd", "user", WebServiceUnitName)
}

func stopWebService() {
	_ = exec.Command("launchctl", "bootout", fmt.Sprintf("gui/%d/%s", os.Getuid(), WebServiceLabel)).Run()
	_ = exec.Command("systemctl", "--user", "disable", "--now", WebServiceUnitName).Run()
	if path := webServiceUnitPath(); path != "" {
		if err := os.Remove(path); err == nil && runtime.GOOS != "darwin" {
			_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		}
	}
}
