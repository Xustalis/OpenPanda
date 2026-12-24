// SPDX-License-Identifier: AGPL-3.0-or-later

package updater

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/commander"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/guard"
	"github.com/Xustalis/OpenPanda/internal/install"
)

// exeName is the installed binary's file name for this platform.
func exeName() string {
	if runtime.GOOS == "windows" {
		return "panda.exe"
	}
	return "panda"
}

// applyRelease installs the staged release over the running install: the
// binary is swapped atomically, adapter scripts are refreshed in place, and
// the process is restarted so the newly written code runs. It is only reached
// once the queue is idle (Apply gates on it).
func applyRelease(ctx context.Context, m *Manager, s *stagedRelease) error {
	// Replace the running binary. Follow a PATH symlink so the real installed
	// file is what gets swapped, not the link.
	dst := runningBinary()
	newBin := filepath.Join(s.root, "bin", exeName())
	if _, err := os.Stat(newBin); err != nil {
		return fmt.Errorf("release missing binary: %w", err)
	}
	if err := checkStagedSchema(ctx, m, newBin); err != nil {
		return err
	}
	if err := replaceBinary(newBin, dst); err != nil {
		return fmt.Errorf("replace binary: %w", err)
	}
	// Keep the latest official-release binary on disk as the self-evolution
	// rollback target (docs/design/self-evolution.md): after every RELEASE-channel swap the fresh
	// binary is copied beside the install as panda.release. A StageLocal
	// (self-built) apply deliberately skips this — a self build overwriting
	// the fallback would leave nothing signed to roll back to.
	if !s.local {
		if err := copyFile(newBin, ReleaseFallbackPath(), 0o755); err != nil {
			m.opts.Logger.Warn("update: release fallback copy failed", "err", err)
		}
	}

	// Refresh the agent adapters and voice sidecars beside the running binary.
	// They are secondary to the binary, so a failure here is logged, not fatal
	// — the swap already succeeded (and a bare-binary install legitimately has
	// none).
	if err := installAdapters(s); err != nil {
		m.opts.Logger.Warn("update: adapter install failed", "err", err)
	}
	if err := installVoiceScripts(s); err != nil {
		m.opts.Logger.Warn("update: voice sidecar install failed", "err", err)
	}
	if err := installDrivers(s); err != nil {
		m.opts.Logger.Warn("update: drivers install failed", "err", err)
	}

	// The file swap alone leaves a service-managed `panda daemon` and the
	// console's own unit running the old image: a service restart is what makes
	// "the update applied" true for the node kernel and for the panel, not just
	// for this console process. Apply gated on the shared store being idle, so
	// the bounce cannot interrupt in-flight work. Best-effort — a hand-run
	// daemon or an unregistered service is normal. A caller that must finish
	// bookkeeping first (self-evolution) defers it.
	if !m.opts.SkipDaemonRestart {
		install.RestartDaemon()
		install.RestartWebService()
	}

	// Restart on a slight delay so the HTTP apply response can flush before
	// the process image is replaced. If NoRestart is requested (CLI one-shot),
	// skip restarting.
	if !m.opts.NoRestart {
		guard.Go(m.opts.Logger, "updater: delayed restart", nil, func() { delayedRestart(m) })
	}
	return nil
}

// RestartAfterSwap bounces the daemon after a swap whose caller deferred the
// restart to finish its own bookkeeping. A one-shot CLI must not re-exec
// itself; the service bounce is still the daemon's path back to the new
// image. A hand-run daemon falls through to the delayed self-exec.
func RestartAfterSwap(logger *slog.Logger, oneShot bool) {
	install.RestartDaemon()
	install.RestartWebService()
	if oneShot {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	guard.Go(logger, "updater: delayed restart", nil, func() {
		time.Sleep(300 * time.Millisecond)
		if err := restartSelf(); err != nil {
			logger.Error("update: restart failed", "err", err)
		}
	})
}

// runningBinary returns the executable path, resolved through symlinks, so the
// file we replace is the installed copy rather than a PATH link.
func runningBinary() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved
	}
	return exe
}

// ReleaseFallbackPath is where the last applied official-release binary is
// kept for `panda self rollback` — a sibling of the running binary named
// panda.release (panda.release.exe on Windows). The resource manifest sync
// only touches adapters/ and extensions/voice/, so the file survives every
// update; Windows' SweepResidue only targets .old sidecars, likewise.
func ReleaseFallbackPath() string {
	bin := runningBinary()
	if bin == "" {
		return ""
	}
	name := "panda.release"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(filepath.Dir(bin), name)
}

// RollbackToRelease swaps the retained release binary back over the running
// install — the escape hatch for a self-built binary gone wrong. It uses the
// same atomic replaceBinary the update path does. The caller handles process
// restart (applyRelease's delayedRestart/install.RestartDaemon are not
// invoked here — a CLI rollback asks the operator or bounces the service).
//
// floor is the schema version the live data directory already carries. The
// caller must pass it: the fallback binary is probed in isolation and cannot
// see the data directory it would be rolled back onto.
func RollbackToRelease(floor int) error {
	fallback := ReleaseFallbackPath()
	if fallback == "" {
		return fmt.Errorf("cannot locate the running binary")
	}
	if _, err := os.Stat(fallback); err != nil {
		return fmt.Errorf("no release fallback at %s — nothing signed to roll back to (run a release-channel update first)", fallback)
	}
	dst := runningBinary()
	if dst == "" {
		return fmt.Errorf("cannot locate the running binary")
	}
	if err := checkSelfRollbackSchema(fallback, floor); err != nil {
		return err
	}
	if err := replaceBinary(fallback, dst); err != nil {
		return fmt.Errorf("restore release binary: %w", err)
	}
	return nil
}

// checkSelfRollbackSchema refuses a rollback whose fallback binary predates
// the data directory's schema floor — rolling back to a binary that cannot
// open the store bricks the node as surely as a bad update would.
//
// The guard fails closed: when the data directory is at a non-zero schema and
// the fallback cannot report its ceiling, the rollback is refused. The
// fallback's own db_schema reading describes whatever data directory IT
// opened (the probe runs without the caller's --config), so it is only used
// when the caller knows no floor.
func checkSelfRollbackSchema(fallback string, floor int) error {
	out, err := exec.Command(fallback, "version", "--json").Output()
	if err != nil {
		return fmt.Errorf("probe fallback binary: %w", err)
	}
	var info struct {
		Schema   int `json:"schema"`
		DBSchema int `json:"db_schema"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return fmt.Errorf("probe fallback binary: unreadable version JSON")
	}
	if floor <= 0 {
		// The caller knows no floor: fall back to the probe's own reading.
		floor = info.DBSchema
	}
	if floor <= 0 {
		return nil // nothing to protect — the data directory is at schema v0
	}
	if info.Schema <= 0 {
		return fmt.Errorf("release fallback cannot report its schema ceiling but the data directory is at schema v%d — rollback refused", floor)
	}
	if info.Schema < floor {
		return fmt.Errorf("release fallback supports schema v%d but the data directory is at v%d — rollback refused", info.Schema, floor)
	}
	return nil
}

// checkStagedSchema guards the swap: the staged binary must support at least
// the schema version the data directory already carries, or the freshly
// installed binary dies at startup with "schema version newer than binary"
// and the update looks like it bricked the install. The probe runs
// `panda version --json` on the staged file; a release that predates the flag
// cannot prove compatibility and is refused whenever the floor is non-zero —
// Options.Force overrides for deliberate downgrades.
func checkStagedSchema(ctx context.Context, m *Manager, newBin string) error {
	if m.opts.SchemaFloor == nil || m.opts.Force {
		return nil
	}
	floor, err := m.opts.SchemaFloor(ctx)
	if err != nil {
		return fmt.Errorf("check schema floor: %w (use --force to override)", err)
	}
	if floor <= 0 {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, newBin, "version", "--json").Output()
	if err != nil {
		return fmt.Errorf("probe staged binary: %w", err)
	}
	var info struct {
		Schema   int `json:"schema"`
		DBSchema int `json:"db_schema"`
	}
	parseErr := json.Unmarshal(out, &info)
	if parseErr == nil && info.DBSchema > floor {
		// A staged binary new enough to report db_schema read the data
		// directory itself — trust its observation over the caller's floor.
		floor = info.DBSchema
	}
	if parseErr != nil || info.Schema <= 0 {
		return fmt.Errorf("staged release cannot report its schema ceiling but the data directory is already at schema v%d — refusing to install a binary that may be unable to open it (use --force to override)", floor)
	}
	if info.Schema < floor {
		return fmt.Errorf("staged release supports schema v%d but the data directory is already at v%d — it would fail to start (use --force to override)", info.Schema, floor)
	}
	return nil
}

// adapterManifest records the adapter filenames the last update installed.
// A file in the old manifest but absent from the new release was dropped
// upstream and gets removed; files never listed (user-added scripts) are
// left alone — the manifest is what makes deletion safe.
const adapterManifest = ".adapters.manifest"

// voiceManifest plays the same role for extensions/voice.
const voiceManifest = ".voice.manifest"

// driversManifest tracks installed reference actuator drivers under drivers/.
const driversManifest = ".drivers.manifest"

// installAdapters copies the release's adapters/*.py over the adapter dir the
// running process resolves scripts from, so the updated binary and its adapters
// stay in lock-step. A missing release adapters dir (or an unresolvable target)
// is a no-op.
func installAdapters(s *stagedRelease) error {
	return installResourceDir(s, "adapters", commander.AdapterDir(), "adapters", adapterManifest)
}

// installVoiceScripts does the same refresh for the release's
// extensions/voice/*.py, targeting the directory the voice pipeline resolves
// (see entry.VoiceDir) — a packaged install keeps them at
// <prefix>/extensions/voice.
//
// Unlike adapters, extensions/voice did not ship in older releases, so the
// resolved dir may legitimately not exist yet: when the running binary sits
// in a <prefix>/bin layout the target is created there rather than letting a
// cwd-relative fallback write a stray extensions/ under the daemon's
// working directory.
func installVoiceScripts(s *stagedRelease) error {
	dst := entry.VoiceDir()
	if st, err := os.Stat(dst); err != nil || !st.IsDir() {
		dst = ""
		if exe := runningBinary(); exe != "" && filepath.Base(filepath.Dir(exe)) == "bin" {
			cand := filepath.Join(filepath.Dir(filepath.Dir(exe)), "extensions", "voice")
			if st, err := os.Stat(filepath.Dir(cand)); err == nil && st.IsDir() {
				dst = cand
			}
		}
	}
	if dst == "" {
		return nil
	}
	return installResourceDir(s, filepath.Join("extensions", "voice"), dst, filepath.Join("extensions", "voice"), voiceManifest)
}

// installDrivers syncs the release's drivers/ directory over the installed
// drivers directory, tracking installed filenames in .drivers.manifest.
func installDrivers(s *stagedRelease) error {
	dst := install.BundledDir("drivers")
	if st, err := os.Stat(dst); err != nil || !st.IsDir() {
		dst = ""
		if exe := runningBinary(); exe != "" && filepath.Base(filepath.Dir(exe)) == "bin" {
			cand := filepath.Join(filepath.Dir(filepath.Dir(exe)), "drivers")
			if st, err := os.Stat(filepath.Dir(cand)); err == nil && st.IsDir() {
				dst = cand
			}
		}
	}
	if dst == "" {
		return nil
	}
	include := func(e os.DirEntry) bool {
		return !e.IsDir() && !strings.HasPrefix(e.Name(), ".")
	}
	modeOf := func(e os.DirEntry) os.FileMode {
		if info, err := e.Info(); err == nil {
			if perm := info.Mode().Perm(); perm != 0 {
				return perm
			}
		}
		return 0o755
	}
	return installResourceDirWith(s, "drivers", dst, "drivers", driversManifest, include, modeOf)
}

// installResourceDir syncs one resource dir (adapters/, extensions/voice/)
// from the staged release over dst, tracking installed filenames in manifest
// so files a new release dropped are removed instead of lingering.
// relFallback is the unresolved relative name the resolver returns when no
// installed dir exists; dst equal to it means "nothing to update".
func installResourceDir(s *stagedRelease, srcRel, dst, relFallback, manifest string) error {
	return installResourceDirWith(s, srcRel, dst, relFallback, manifest,
		func(e os.DirEntry) bool { return !e.IsDir() && filepath.Ext(e.Name()) == ".py" },
		func(os.DirEntry) os.FileMode { return 0o644 },
	)
}

func installResourceDirWith(s *stagedRelease, srcRel, dst, relFallback, manifest string,
	include func(os.DirEntry) bool, modeOf func(os.DirEntry) os.FileMode) error {
	src := filepath.Join(s.root, srcRel)
	if dst == "" || dst == relFallback {
		return nil
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	keep := make(map[string]bool, len(entries))
	for _, e := range entries {
		if !include(e) {
			continue
		}
		keep[e.Name()] = true
		if err := copyFile(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()), modeOf(e)); err != nil {
			return err
		}
	}
	// Reconcile against the previous manifest before writing the new one: a
	// release that drops a script must not leave the old file answering
	// requests forever.
	if old, err := os.ReadFile(filepath.Join(dst, manifest)); err == nil {
		for _, name := range strings.Split(strings.TrimSpace(string(old)), "\n") {
			// The manifest is ours, but only ever holds bare filenames —
			// refuse anything pathlike so a corrupted list cannot remove
			// files outside the resource dir.
			if name == "" || filepath.Base(name) != name {
				continue
			}
			if !keep[name] {
				_ = os.Remove(filepath.Join(dst, name))
			}
		}
	}
	names := make([]string, 0, len(keep))
	for name := range keep {
		names = append(names, name)
	}
	sort.Strings(names)
	return os.WriteFile(filepath.Join(dst, manifest), []byte(strings.Join(names, "\n")+"\n"), 0o644)
}

// copyFile streams src to dst via an exclusive random temp file + rename so a
// partial copy never sits at the destination and predictable temp names cannot
// be pre-created as symlinks.
func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := out.Name()
	if err := os.Chmod(tmp, mode); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// delayedRestart gives the HTTP server a beat to flush the apply response,
// then replaces this process with the freshly written binary.
func delayedRestart(m *Manager) {
	time.Sleep(300 * time.Millisecond)
	if err := restartSelf(); err != nil {
		m.opts.Logger.Error("update: restart failed", "err", err)
	}
}
