// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !windows

package updater

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// replaceBinary atomically swaps the running binary. On Unix a running image
// is never locked, so a rename onto the live binary is atomic: the old inode
// stays valid for the running process until it exits.
func replaceBinary(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("stage: %w", err)
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".*.new")
	if err != nil {
		return fmt.Errorf("stage: %w", err)
	}
	tmp := out.Name()
	if err := os.Chmod(tmp, 0o755); err != nil {
		out.Close()
		os.Remove(tmp)
		return fmt.Errorf("stage: %w", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return fmt.Errorf("stage: %w", err)
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("stage: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}

// restartSelf re-executes the current binary in place, preserving args and
// environment. Go marks its sockets close-on-exec, so the listener is released
// and the new process re-binds cleanly.
func restartSelf() error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate executable: %w", err)
	}
	if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
		return fmt.Errorf("exec: %w", err)
	}
	return errors.New("unreachable")
}

// SweepResidue is a no-op on Unix: the atomic rename-over leaves no sidecar.
func SweepResidue() {}
