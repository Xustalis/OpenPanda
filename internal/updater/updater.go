// SPDX-License-Identifier: AGPL-3.0-or-later

// Package updater implements the self-update path for the `panda` CLI: it
// checks GitHub for a newer release, downloads and verifies the platform's
// release archive, and — once the task queue is idle — atomically swaps the
// running binary (and its agent adapters) into place and restarts. Everything
// it downloads is staged under a temporary directory that is removed on
// completion, error, or cancel, so a cancelled or deleted update leaves no
// residue behind.
package updater

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/guard"
)

// Manager drives the check → download → apply pipeline and is safe for
// concurrent use from the web panel. All state transitions happen under a
// mutex; the long-running network steps (check, download) release the lock so
// status polls are never blocked.
type Manager struct {
	mu              sync.Mutex
	opts            Options
	stage           Stage
	latest          string
	latestCodename  string
	notes           string
	errMsg          string
	staged          *stagedRelease
	checkGeneration uint64
	transfer        *downloadJob
	notified        string // last version OnAvailable fired for, so ticks don't repeat
}

type downloadJob struct {
	ctx      context.Context
	cancel   context.CancelFunc
	version  string
	received int64
	total    int64
}

// stagedRelease is a downloaded-and-verified release waiting to be applied.
// local marks a tree staged by StageLocal (the self-evolution pipeline's own
// build): it never passed signature verification, so a successful apply of
// it must NOT refresh the panda.release rollback copy — the fallback exists
// to out-live self builds, and letting one overwrite it would leave nothing
// signed to fall back to.
type stagedRelease struct {
	dir     string // temporary staging dir (removed on cleanup)
	root    string // extracted openpanda/ dir inside dir
	version string
	local   bool
}

// New builds a Manager from opts. Empty values fall back to safe defaults:
// repo → DefaultRepo, current → "0.0.0", idle → always true.
func New(opts Options) *Manager {
	if opts.Repo == "" {
		opts.Repo = DefaultRepo
	}
	if opts.Current == "" {
		opts.Current = "0.0.0"
	}
	if opts.Idle == nil {
		opts.Idle = func(context.Context) bool { return true }
	}
	if opts.Logger == nil {
		opts.Logger = defaultLogger()
	}
	return &Manager{opts: opts, stage: StageIdle}
}

// Status returns a point-in-time snapshot for GET /api/update.
func (m *Manager) Status() Status {
	return m.status(context.Background())
}

func (m *Manager) status(ctx context.Context) Status {
	m.mu.Lock()
	idleFn := m.opts.Idle
	st := Status{
		Stage:           m.stage,
		Current:         m.opts.Current,
		CurrentCodename: m.opts.CurrentCodename,
		Latest:          m.latest,
		LatestCodename:  m.latestCodename,
		Notes:           m.notes,
		Error:           m.errMsg,
	}
	if job := m.transfer; job != nil {
		st.DownloadedBytes = job.received
		st.TotalBytes = job.total
	}
	switch m.stage {
	case StageAvailable, StageDownloading, StageStaged, StageApplying:
		st.Available = true
	}
	m.mu.Unlock()
	st.Idle = idleFn(ctx)
	return st
}

// Check queries GitHub for the latest release and updates the stage to
// available (newer) or idle (up to date). A network or GitHub error leaves the
// manager in the error stage with the message recorded; the auto-check loop
// retries on the next tick. When a newer release is found, OnAvailable (if
// set) fires once per version — the headless daemon's update notice.
func (m *Manager) Check(ctx context.Context) error {
	m.mu.Lock()
	if m.transfer != nil || m.stage == StageChecking || m.stage == StageApplying || m.stage == StageStaged {
		m.mu.Unlock()
		return nil
	}
	m.checkGeneration++
	generation := m.checkGeneration
	m.stage = StageChecking
	m.errMsg = ""
	m.latest = ""
	m.latestCodename = ""
	m.notes = ""
	includePre := m.opts.IncludePrerelease || strings.Contains(m.opts.Current, "-")
	repo := m.opts.Repo
	current := m.opts.Current
	m.mu.Unlock()

	rel, err := FindLatest(ctx, repo, includePre, current)

	m.mu.Lock()
	if m.stage != StageChecking || generation != m.checkGeneration {
		m.mu.Unlock()
		return nil
	}
	if err != nil {
		// Rate-limit (429 + 403-w/remaining=0) and access-denied (403/401/404 on
		// a private repo) are conditions the panel must not paint as a red
		// update error: the binary is still functional, the check just isn't
		// reachable right now. Degrade to StageIdle and carry the human hint
		// in Notes so the UI can surface it muted. Any other error (network
		// timeout, bad body, …) retains StageError so the operator can see
		// the real issue.
		switch err.(type) {
		case *RateLimitExceeded, *AccessDenied:
			m.stage = StageIdle
			m.latest = ""
			m.latestCodename = ""
			m.errMsg = ""
			m.notes = "暂无法检查更新：" + err.Error()
			m.opts.Logger.Warn("updater: check degraded to idle", "err", err)
			m.mu.Unlock()
			return nil
		default:
			m.errMsg = err.Error()
			m.stage = StageError
			m.mu.Unlock()
			return err
		}
	}
	m.latest = rel.Version
	m.latestCodename = rel.Codename
	m.notes = summarizeNotes(rel.Notes)
	var onAvail func(string, string)
	if CompareVersion(rel.Version, m.opts.Current) > 0 {
		m.stage = StageAvailable
		if m.opts.OnAvailable != nil && m.notified != rel.Version {
			m.notified = rel.Version
			onAvail = m.opts.OnAvailable
		}
	} else {
		m.stage = StageIdle
	}
	m.mu.Unlock()
	if onAvail != nil {
		onAvail(rel.Version, rel.Codename)
	}
	return nil
}

// Download fetches and verifies the latest release, staging it for Apply. Any
// previously staged release is discarded first. On error the staging dir is
// removed and the manager moves to the error stage.
func (m *Manager) Download(ctx context.Context) error {
	return m.DownloadForce(ctx, false)
}

// DownloadForce fetches and verifies the latest release, staging it for Apply.
// If force is true, it skips the check requiring version to be newer than current.
func (m *Manager) DownloadForce(ctx context.Context, force bool) error {
	job, err := m.beginDownload(ctx, force, false)
	if err != nil {
		return err
	}
	return m.runDownload(job)
}

// StartDownload starts a panel-owned transfer. Repeated requests for the same
// active or staged release return its current status through the polling API.
func (m *Manager) StartDownload(ctx context.Context) error {
	job, err := m.beginDownload(ctx, false, true)
	if err != nil || job == nil {
		return err
	}
	go m.runDownload(job)
	return nil
}

func (m *Manager) beginDownload(ctx context.Context, force, background bool) (*downloadJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if background && (m.transfer != nil || m.stage == StageStaged) {
		return nil, nil
	}
	if m.transfer != nil || m.stage == StageChecking || m.stage == StageApplying {
		return nil, fmt.Errorf("update already in progress")
	}
	if m.latest == "" || (!force && CompareVersion(m.latest, m.opts.Current) <= 0) {
		return nil, fmt.Errorf("no newer release is known; run a check first")
	}
	if m.staged != nil {
		os.RemoveAll(m.staged.dir)
		m.staged = nil
	}
	ctx, cancel := context.WithCancel(ctx)
	job := &downloadJob{ctx: ctx, cancel: cancel, version: m.latest}
	m.transfer = job
	m.stage = StageDownloading
	m.errMsg = ""
	return job, nil
}

func (m *Manager) runDownload(job *downloadJob) error {
	defer job.cancel()
	dir, err := os.MkdirTemp("", "openpanda-update-")
	var root string
	if err == nil {
		root, err = m.fetchAndExtract(job, dir)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if job.ctx.Err() != nil {
		err = job.ctx.Err()
	} else if m.transfer != job {
		err = context.Canceled
	}
	if err != nil {
		if dir != "" {
			os.RemoveAll(dir)
		}
		if m.transfer == job {
			m.transfer = nil
			m.stage = StageError
			m.errMsg = err.Error()
		}
		return err
	}
	m.transfer = nil
	m.staged = &stagedRelease{dir: dir, root: root, version: job.version}
	m.stage = StageStaged
	return nil
}

func (m *Manager) fetchAndExtract(job *downloadJob, dir string) (string, error) {
	progress := func(received, total int64) {
		m.mu.Lock()
		job.received = received
		job.total = total
		m.mu.Unlock()
	}
	archive, err := downloadRelease(job.ctx, m.opts.Repo, job.version, dir, m.opts.ReleaseKey, m.opts.AllowUnsigned, m.opts.DownloadBase, progress)
	if err != nil {
		return "", err
	}
	root, err := extractRelease(archive, dir)
	if err != nil {
		return "", err
	}
	if _, err = os.Stat(filepath.Join(root, "bin", exeName())); err != nil {
		return "", fmt.Errorf("release archive has no %s binary: %w", exeName(), err)
	}
	return root, nil
}

// StageLocal stages a locally built release tree for the same Apply path a
// downloaded release takes — the self-evolution seam (docs/design/self-evolution.md). root must
// already hold the release layout ({root}/bin/panda plus the optional
// adapters/ and extensions/voice/ resource dirs the apply step syncs). The
// tree is COPIED into a Manager-owned staging dir, because Apply and Cancel
// both remove staged.dir — a borrowed worktree would be deleted under the
// caller. No signature check runs: that verification is download-channel
// machinery, bypassed by design rather than punched through.
func (m *Manager) StageLocal(root, version string) error {
	if _, err := os.Stat(filepath.Join(root, "bin", exeName())); err != nil {
		return fmt.Errorf("stage local tree has no %s binary: %w", exeName(), err)
	}
	dir, err := os.MkdirTemp("", "openpanda-selfstage-")
	if err != nil {
		return err
	}
	dst := filepath.Join(dir, "openpanda")
	if err := copyTree(root, dst); err != nil {
		os.RemoveAll(dir)
		return fmt.Errorf("stage local tree: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.transfer != nil || m.stage == StageApplying {
		os.RemoveAll(dir)
		return fmt.Errorf("update already in progress")
	}
	if m.staged != nil {
		os.RemoveAll(m.staged.dir)
	}
	m.staged = &stagedRelease{dir: dir, root: dst, version: version, local: true}
	m.stage = StageStaged
	m.latest = version
	m.errMsg = ""
	return nil
}

// copyTree recursively copies src into dst (created fresh). Symlinks and
// non-regular special files are rejected so a local stage tree cannot escape
// its build root (matching untargz and unzip).
func copyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		mode := info.Mode()
		switch {
		case mode.IsDir():
			return os.MkdirAll(to, 0o755)
		case mode&os.ModeSymlink != 0:
			return fmt.Errorf("local stage tree contains a symlink (%s); refusing", rel)
		case mode.IsRegular():
			return copyFile(path, to, mode.Perm())
		default:
			return fmt.Errorf("local stage tree entry %s has unsupported file mode %s; refusing", rel, mode.Type())
		}
	})
}

// Apply installs the staged release over the running install and restarts the
// process so the new code runs. It refuses to proceed while the task queue is
// busy (opts.Idle returns false), so an update never interrupts live work.
func (m *Manager) Apply(ctx context.Context) error {
	m.mu.Lock()
	if m.transfer != nil || m.stage == StageApplying || m.staged == nil {
		m.mu.Unlock()
		return fmt.Errorf("nothing staged to apply")
	}
	idleFn := m.opts.Idle
	m.mu.Unlock()

	if !idleFn(ctx) {
		return fmt.Errorf("task queue is busy; apply once it is idle")
	}

	m.mu.Lock()
	if m.transfer != nil || m.stage == StageApplying || m.staged == nil {
		m.mu.Unlock()
		return fmt.Errorf("nothing staged to apply")
	}
	s := m.staged
	m.stage = StageApplying
	m.errMsg = ""
	m.mu.Unlock()

	if err := applyRelease(ctx, m, s); err != nil {
		m.fail(err)
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	os.RemoveAll(s.dir)
	m.staged = nil
	m.stage = StageDone
	return nil
}

// Cancel aborts any in-flight step and discards the staged release. It is the
// "delete" path: the staged download (and its archive) are removed from disk,
// leaving no residue.
func (m *Manager) Cancel() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stage == StageApplying {
		return
	}
	if job := m.transfer; job != nil {
		job.cancel()
		m.transfer = nil
		m.stage = StageAvailable
		m.errMsg = ""
		return
	}
	if m.staged == nil {
		return
	}
	os.RemoveAll(m.staged.dir)
	m.staged = nil
	m.latest = ""
	m.latestCodename = ""
	m.notes = ""
	m.errMsg = ""
	m.stage = StageIdle
}

func (m *Manager) fail(err error) {
	m.mu.Lock()
	m.errMsg = err.Error()
	m.stage = StageError
	m.mu.Unlock()
}

// StartAutoCheck runs a background version check every interval, so an update
// is discovered during normal use rather than only on demand. It skips ticks
// while a step is in flight or an update is already staged for the user. A
// network failure merely records the error and retries on the next tick.
func (m *Manager) StartAutoCheck(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 6 * time.Hour
	}
	guard.Go(m.opts.Logger, "updater: autocheck", nil, func() {
		timer := time.NewTimer(10 * time.Second) // gentle startup delay
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				m.mu.Lock()
				skip := m.stage == StageChecking || m.stage == StageDownloading ||
					m.stage == StageApplying || m.stage == StageStaged
				m.mu.Unlock()
				if !skip {
					_ = m.Check(ctx)
				}
				timer.Reset(interval)
			}
		}
	})
}
