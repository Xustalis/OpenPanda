// SPDX-License-Identifier: AGPL-3.0-or-later

// Git worktree management for sessions: each session that will touch files
// gets its own worktree + branch (panda/<session-id>) carved out of HEAD, so
// agent work is isolated from the user's checkout and reviewable as a diff —
// the model codex and claude code use for sandboxed work.
package sessions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/executil"
	"github.com/Xustalis/OpenPanda/internal/fslock"
)

// worktreeDir is the directory (inside the repo) where session worktrees
// live. The whole runtime tree (worktrees, composer uploads, task scratch) is
// added to .git/info/exclude: `git add -A` in a session worktree used to pick
// up .openpanda/uploads and merge a user's pasted files into their branch.
const (
	worktreeDir = ".openpanda/worktrees"
	runtimeDir  = ".openpanda"
)

// ErrNotARepo is returned when the work path is not inside a git work tree;
// the caller degrades to running without isolation.
var ErrNotARepo = errors.New("sessions: work path is not a git repository")

// ErrMergeConflict is returned by Merge when the session branch cannot be
// merged cleanly; the merge is aborted and the repository left untouched.
var ErrMergeConflict = errors.New("sessions: merge conflict (aborted, your checkout is unchanged)")

// ErrMergeInProgress protects a merge already started in the checkout.
var ErrMergeInProgress = errors.New("sessions: a Git merge is already in progress in the checkout")

// maxDiffBytes caps the diff payload returned to the panel — a huge generated
// diff would otherwise stall the browser.
const maxDiffBytes = 128 * 1024

// Worktrees manages session worktrees under one repository.
type Worktrees struct {
	repo string // absolute path to the repository
}

// OpenWorktrees returns a Worktrees for repo, or ErrNotARepo when repo is not
// a git work tree.
func OpenWorktrees(repo string) (*Worktrees, error) {
	abs, err := filepath.Abs(repo)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("git", "-C", abs, "rev-parse", "--is-inside-work-tree")
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "true" {
		return nil, ErrNotARepo
	}
	return &Worktrees{repo: abs}, nil
}

// Branch is the isolation branch name for a session id.
func Branch(id string) string { return "panda/" + id }

// Path is the worktree filesystem path for a session id.
func (w *Worktrees) Path(id string) string {
	return filepath.Join(w.repo, worktreeDir, id)
}

// Ensure creates the session's worktree if absent and returns its path.
// The branch is created from the repository's current HEAD.
func (w *Worktrees) Ensure(ctx context.Context, id string) (string, error) {
	return w.EnsureFrom(ctx, id, "HEAD")
}

// EnsureFrom is Ensure with an explicit base ref: a forked session branches
// its worktree off the parent's branch so it inherits the parent's code
// state, while a fresh session branches off HEAD.
func (w *Worktrees) EnsureFrom(ctx context.Context, id, base string) (string, error) {
	if !ValidID(id) {
		return "", ErrNotFound
	}
	path := w.Path(id)
	if st, err := os.Stat(filepath.Join(path, ".git")); err == nil && !st.IsDir() {
		// git worktrees use a .git *file* pointing at the admin dir
		return path, nil
	} else if err == nil {
		return path, nil
	}
	if err := w.excludeWorktreeDir(); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if base == "" {
		base = "HEAD"
	}
	// add is one creation attempt: branch-new first, then attach to a branch
	// an earlier session run may already have created.
	add := func() error {
		cmd := executil.CommandContext(ctx, "git", "-C", w.repo, "worktree", "add", "-b", Branch(id), path, base)
		if out, err := cmd.CombinedOutput(); err != nil {
			retry := executil.CommandContext(ctx, "git", "-C", w.repo, "worktree", "add", path, Branch(id))
			if out2, err2 := retry.CombinedOutput(); err2 != nil {
				return fmt.Errorf("sessions: git worktree add: %w / %s / %v", err, strings.TrimSpace(string(out)), wrapErr(err2, out2))
			}
		}
		return nil
	}
	if err := add(); err != nil {
		// A crashed earlier attempt can leave a .git/worktrees/<id>
		// registration whose directory is half-deleted, or a residue dir git
		// refuses to adopt — reaching here means path/.git is gone, so what
		// is left is debris, not a live worktree: drop it, prune the stale
		// registration, and retry once.
		_ = os.RemoveAll(path)
		_ = executil.CommandContext(ctx, "git", "-C", w.repo, "worktree", "prune").Run()
		if err2 := add(); err2 != nil {
			return "", err2
		}
	}
	return path, nil
}

func wrapErr(err error, out []byte) string {
	msg := strings.TrimSpace(string(out))
	if msg != "" {
		return msg
	}
	return err.Error()
}

func wrapCmdErr(err error, out []byte) error {
	if msg := strings.TrimSpace(string(out)); msg != "" {
		return fmt.Errorf("%s: %w", msg, err)
	}
	return err
}

// Fork carves a child worktree out of the parent's code state rather than
// just its branch tip: the base ref plus everything the parent has not
// committed yet. A transcript that says "I edited src/x.go" while the child's
// checkout sits at the baseline commit hands the model two contradictory
// facts, and an agent's newest work — almost always still uncommitted when
// the reader forks — is exactly what the fork was made to continue.
//
// The returned path is usable even when err reports a partial copy: the child
// still has a worktree at the parent's branch, which is what the caller had
// before. Callers should record the path and surface the error.
func (w *Worktrees) Fork(ctx context.Context, parentID, childID, base string) (string, error) {
	path, err := w.EnsureFrom(ctx, childID, base)
	if err != nil {
		return "", err
	}
	if err := w.copyWorkingState(ctx, parentID, childID); err != nil {
		return path, err
	}
	return path, nil
}

// copyWorkingState replays the parent's uncommitted work into the child
// worktree: modified files, deletions, and the files the index has never seen.
//
// Files are copied byte for byte rather than replayed as a patch. A patch is
// normalized by git on the way out and re-checked-out on the way in, so on a
// repository with core.autocrlf set the child would get different line endings
// than the parent — a fork is supposed to continue the same bytes, not a
// re-materialized approximation of them.
func (w *Worktrees) copyWorkingState(ctx context.Context, parentID, childID string) error {
	parent, child := w.Path(parentID), w.Path(childID)
	if _, err := os.Stat(parent); err != nil {
		return nil // the parent ran without a worktree: nothing to carry
	}
	if _, err := os.Stat(child); err != nil {
		return nil
	}
	// One status/path pair per NUL-separated field. Renames are reported as a
	// delete plus an add (--no-renames), which is the same end state without
	// the old/new pair to parse.
	out, err := executil.CommandContext(ctx, "git", "-C", parent,
		"diff", "--name-status", "-z", "--no-renames", "HEAD").Output()
	if err != nil {
		return fmt.Errorf("sessions: fork diff: %w", err)
	}
	fields := strings.Split(string(out), "\x00")
	// One path that cannot be carried must not cost the rest of the fork: a
	// stale directory or an unreadable file used to abort the loop, and every
	// later edit — including files the parent created after it — silently
	// stayed behind. Each failure is collected and reported together; the
	// caller turns that into a partial-success warning.
	var errs []error
	for i := 0; i+1 < len(fields); i += 2 {
		status, rel := fields[i], fields[i+1]
		if rel == "" {
			continue
		}
		if strings.HasPrefix(status, "D") {
			if err := removeWorktreeFile(child, rel); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if err := copyWorktreeFile(parent, child, rel); err != nil {
			errs = append(errs, err)
		}
	}
	// Untracked files are in no diff at all: an agent's brand-new module is
	// the most common thing a fork would otherwise lose. --exclude-standard
	// keeps .openpanda/ (uploads, task scratch, the worktrees themselves) out
	// of the copy — those bytes belong to the parent's run, not to the code
	// state a fork inherits.
	untracked, err := executil.CommandContext(ctx, "git", "-C", parent, "ls-files", "-z", "--others", "--exclude-standard").Output()
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("sessions: fork ls-files: %w", err))...)
	}
	for _, rel := range strings.Split(string(untracked), "\x00") {
		if rel == "" {
			continue
		}
		if err := copyWorktreeFile(parent, child, rel); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// worktreePath resolves a repo-relative path inside root. rel comes from git
// and is already repo-relative, but this is a write driven by file names, so
// the join still has to be proved to stay inside the worktree.
func worktreePath(root, rel string) (string, error) {
	dst := filepath.Join(root, filepath.FromSlash(rel))
	inside, err := filepath.Rel(root, dst)
	if err != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("sessions: fork path %q escapes the worktree", rel)
	}
	return dst, nil
}

// prepareWorktreePath resolves rel inside root and makes every directory on
// the way to it a real directory.
//
// worktreePath only proves the *string* stays inside the worktree; the inode
// it names can still leave. A checkout is free to leave a symlink where the
// parent now has a directory (or the other way round), and writing through
// that link lands wherever it points — including files outside the repository.
// So each ancestor is checked after its parent has been made safe, and a link
// or file found where a directory must be is replaced by a real directory: the
// parent's shape is the one the fork is copying.
func prepareWorktreePath(root, rel string) (string, error) {
	dst, err := worktreePath(root, rel)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(filepath.FromSlash(rel))
	cur := root
	if dir != "." && dir != string(filepath.Separator) {
		for _, part := range strings.Split(dir, string(filepath.Separator)) {
			cur = filepath.Join(cur, part)
			fi, err := os.Lstat(cur)
			switch {
			case os.IsNotExist(err):
				if err := os.MkdirAll(cur, 0o755); err != nil {
					return "", fmt.Errorf("sessions: fork mkdir %s: %w", rel, err)
				}
			case err != nil:
				return "", fmt.Errorf("sessions: fork stat %s: %w", rel, err)
			case fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir():
				if err := os.RemoveAll(cur); err != nil {
					return "", fmt.Errorf("sessions: fork replace %s: %w", rel, err)
				}
				if err := os.MkdirAll(cur, 0o755); err != nil {
					return "", fmt.Errorf("sessions: fork mkdir %s: %w", rel, err)
				}
			}
		}
	}
	return dst, nil
}

// resolveWorktreeAncestors walks the directories between root and rel and
// reports whether every one of them is a real directory inside the worktree.
// A link anywhere on the way means the path being named does not live here at
// all: os.Remove would follow it and delete whatever it points at. The caller
// gets ok=false for both "already gone" and "not a directory any more" — in
// either case there is nothing of the parent's shape left to remove.
func resolveWorktreeAncestors(root, rel string) (string, bool, error) {
	dst, err := worktreePath(root, rel)
	if err != nil {
		return "", false, err
	}
	dir := filepath.Dir(filepath.FromSlash(rel))
	cur := root
	if dir != "." && dir != string(filepath.Separator) {
		for _, part := range strings.Split(dir, string(filepath.Separator)) {
			cur = filepath.Join(cur, part)
			fi, err := os.Lstat(cur)
			switch {
			case os.IsNotExist(err):
				return "", false, nil
			case err != nil:
				return "", false, fmt.Errorf("sessions: fork stat %s: %w", rel, err)
			case fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir():
				return "", false, nil
			}
		}
	}
	return dst, true, nil
}

// removeWorktreeFile drops a path the parent deleted, so the child does not
// keep a file the parent's history says is gone.
func removeWorktreeFile(child, rel string) error {
	dst, ok, err := resolveWorktreeAncestors(child, rel)
	if err != nil || !ok {
		return err
	}
	// os.Remove drops a link itself, never what it points at.
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("sessions: fork remove %s: %w", rel, err)
	}
	return nil
}

// copyWorktreeFile mirrors one path into the child worktree, keeping the
// executable bit and symlinks: a script that arrives without +x is a fork that
// no longer runs.
func copyWorktreeFile(parent, child, rel string) error {
	src, err := worktreePath(parent, rel)
	if err != nil {
		return err
	}
	dst, err := prepareWorktreePath(child, rel)
	if err != nil {
		return err
	}
	// The child's checkout can still hold what the parent replaced: a directory
	// where the parent now has a file, the symlink the parent turned into a
	// regular file, or a junction an agent created. Anything that is not a
	// regular file is removed first — writing "through" it reaches the wrong
	// inode, and a link's target may be anywhere on disk.
	if fi, err := os.Lstat(dst); err == nil && !fi.Mode().IsRegular() {
		if err := os.RemoveAll(dst); err != nil {
			return fmt.Errorf("sessions: fork replace %s: %w", rel, err)
		}
	}
	if fi, err := os.Lstat(src); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if target, err := os.Readlink(src); err == nil {
			_ = os.Remove(dst)
			if err := os.Symlink(target, dst); err == nil {
				return nil
			}
		}
		// A Windows box without developer mode cannot create a symlink; fall
		// through and copy the bytes so the fork still has the file.
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("sessions: fork copy %s: %w", rel, err)
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(src); err == nil {
		mode = fi.Mode().Perm()
	}
	if err := os.WriteFile(dst, data, mode); err != nil {
		return fmt.Errorf("sessions: fork write %s: %w", rel, err)
	}
	// WriteFile applies mode only when it creates the file. Every tracked path
	// already exists in the child's checkout, so a parent-side chmod — adding
	// +x to a script, or dropping it — would be silently lost and the fork
	// would inherit the committed bit instead of the parent's.
	if err := os.Chmod(dst, mode); err != nil {
		return fmt.Errorf("sessions: fork chmod %s: %w", rel, err)
	}
	return nil
}

// Change is one modified path in a session worktree relative to its HEAD:
// Status is the porcelain code (M/A/D/??…), Path is repo-relative.
type Change struct {
	Status string `json:"status"`
	Path   string `json:"path"`
}

// Status lists every change in the session worktree — staged, unstaged, and
// untracked — so the panel can show "what did this session do" before merging.
// Returns an empty slice (not nil-safe error) for a session without changes.
func (w *Worktrees) Status(ctx context.Context, id string) ([]Change, error) {
	if err := w.ensureExists(id); err != nil {
		return nil, err
	}
	cmd := executil.CommandContext(ctx, "git", "-C", w.Path(id), "status", "--porcelain")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("sessions: git status: %w", err)
	}
	var changes []Change
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if len(line) < 4 {
			continue
		}
		changes = append(changes, Change{
			Status: strings.TrimSpace(line[:2]),
			Path:   line[3:],
		})
	}
	return changes, nil
}

// Diff returns the unified diff of the worktree's working tree (tracked and
// untracked files) against its HEAD, capped at maxDiffBytes.
func (w *Worktrees) Diff(ctx context.Context, id string) (string, error) {
	if err := w.ensureExists(id); err != nil {
		return "", err
	}
	wt := w.Path(id)
	// Stage nothing permanently — use a scratch index? Simpler and safe here:
	// `git add -A` is idempotent for diffing purposes and Merge re-adds anyway.
	// But avoid mutating state on a read path: use `git diff HEAD` plus
	// per-untracked-file diffs against /dev/null.
	buf := &strings.Builder{}
	if out, err := executil.CommandContext(ctx, "git", "-C", wt, "diff", "HEAD", "--no-color").Output(); err == nil {
		buf.Write(out)
	}
	untracked, err := executil.CommandContext(ctx, "git", "-C", wt, "ls-files", "--others", "--exclude-standard").Output()
	if err != nil {
		return "", fmt.Errorf("sessions: git ls-files: %w", err)
	}
	for _, f := range strings.Split(strings.TrimSpace(string(untracked)), "\n") {
		if f == "" {
			continue
		}
		out, err := executil.CommandContext(ctx, "git", "-C", wt, "diff", "--no-color", "--no-index", "--", "/dev/null", f).Output()
		if err != nil && len(out) == 0 { // diff exits 1 when files differ; output is still valid
			return "", fmt.Errorf("sessions: git diff --no-index %s: %w", f, err)
		}
		buf.Write(out)
	}
	diff := buf.String()
	if len(diff) > maxDiffBytes {
		diff = diff[:maxDiffBytes] + "\n… (diff truncated)"
	}
	return diff, nil
}

// Merge lands the session's work on the repository's current branch: any
// uncommitted changes in the worktree are committed on the session branch,
// then the branch is merged into HEAD. The merge is always a real merge
// commit (--no-ff): a fast-forward would smear the session's commits into the
// mainline with no boundary to undo, and Revert relies on that boundary. On
// conflict the merge is aborted and ErrMergeConflict returned — the checkout
// is left exactly as it was. The return value is the merge commit's subject
// ("" for an up-to-date no-op).
//
// Every merge that moves HEAD records two refs for Revert:
// refs/openpanda/merged/<id> (the merge commit) and
// refs/openpanda/premerge/<id> (the pre-merge HEAD). A no-op merge touches
// neither — overwriting premerge with the previous merge commit would erase
// the only copy of the rollback target.
func (w *Worktrees) Merge(ctx context.Context, id string, message string) (string, error) {
	release, err := w.lockMergeState(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	if err := w.ensureExists(id); err != nil {
		return "", err
	}
	if _, err := requireIdleGitOperation(ctx, w.repo); err != nil {
		return "", err
	}
	wt := w.Path(id)
	if _, err := requireIdleGitOperation(ctx, wt); err != nil {
		return "", err
	}
	// Commit uncommitted session work on its branch first. The commit identity
	// is fixed via -c flags so a machine without git user.name configured can
	// still merge.
	add := executil.CommandContext(ctx, "git", "-C", wt, "add", "-A")
	if out, err := add.CombinedOutput(); err != nil {
		return "", fmt.Errorf("sessions: git add: %w", wrapCmdErr(err, out))
	}
	staged := executil.CommandContext(ctx, "git", "-C", wt, "diff", "--cached", "--quiet", "HEAD")
	if err := staged.Run(); err != nil { // exit 1 = something staged, commit it
		if message == "" {
			message = "openpanda session " + id
		}
		commit := executil.CommandContext(ctx, "git", "-C", wt,
			"-c", "user.name=OpenPanda", "-c", "user.email=openpanda@localhost",
			"commit", "-m", message)
		if out, err := commit.CombinedOutput(); err != nil {
			return "", fmt.Errorf("sessions: git commit: %w", wrapCmdErr(err, out))
		}
	}
	preSHA := w.revParse(ctx, "HEAD")
	branchSHA := w.revParse(ctx, Branch(id))
	if preSHA == "" || branchSHA == "" {
		return "", fmt.Errorf("sessions: cannot resolve the merge parents")
	}
	state, err := requireIdleGitOperation(ctx, w.repo)
	if err != nil {
		return "", err
	}
	headRef, err := w.checkoutRef(ctx)
	if err != nil {
		return "", err
	}
	// Keep the index's conflict entries even if rerere knows a resolution.
	// Automatic staging would hide that this invocation created a conflict.
	merge := executil.CommandContext(ctx, "git", "-C", w.repo, "-c", "user.name=OpenPanda", "-c", "user.email=openpanda@localhost", "merge", "--no-ff", "--no-edit", "--no-rerere-autoupdate", Branch(id))
	if out, err := merge.CombinedOutput(); err != nil {
		// Git exits 128 when it refuses an existing merge. Only clean up a
		// conflict created by this invocation for these two commits.
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			pending, readErr := os.ReadFile(state.mergeHead)
			if readErr == nil && strings.TrimSpace(string(pending)) == branchSHA &&
				w.revParse(cleanup, "HEAD") == preSHA {
				unmerged, listErr := executil.CommandContext(cleanup, "git", "-C", w.repo, "ls-files", "--unmerged", "-z").Output()
				if listErr == nil && len(unmerged) > 0 {
					abort := executil.CommandContext(cleanup, "git", "-C", w.repo, "merge", "--abort")
					if abortOut, abortErr := abort.CombinedOutput(); abortErr != nil {
						return "", fmt.Errorf("sessions: abort conflicted session merge: %w", wrapCmdErr(abortErr, abortOut))
					}
					return "", ErrMergeConflict
				}
			}
		}
		return "", fmt.Errorf("sessions: git merge: %w", wrapCmdErr(err, out))
	}
	// Finish bookkeeping even if the request ends after Git commits the
	// merge. A retry only sees an up-to-date branch once HEAD is advanced.
	recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancelRecord()
	mergedSHA := w.revParse(recordCtx, "HEAD")
	if mergedSHA != preSHA {
		parents := w.parents(recordCtx, mergedSHA)
		if len(parents) != 2 || parents[0] != preSHA || parents[1] != branchSHA {
			return "", fmt.Errorf("sessions: checkout changed during merge; cannot record its rollback")
		}
		record := executil.CommandContext(recordCtx, "git", "-C", w.repo, "update-ref", "--stdin")
		record.Stdin = strings.NewReader(fmt.Sprintf("update %s %s\nupdate %s %s\n", mergedRef(id), mergedSHA, premergeRef(id), preSHA))
		if out, err := record.CombinedOutput(); err != nil {
			restoreCtx, cancelRestore := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancelRestore()
			// A timeout may have landed just after the transaction committed.
			if w.revParse(restoreCtx, mergedRef(id)) != mergedSHA || w.revParse(restoreCtx, premergeRef(id)) != preSHA {
				return "", w.restoreUnrecordedMerge(restoreCtx, headRef, preSHA, mergedSHA, wrapErr(err, out))
			}
		}
	}
	subject, err := executil.CommandContext(ctx, "git", "-C", w.repo, "log", "-1", "--format=%s").Output()
	if err != nil {
		return "", nil // merge succeeded; subject is cosmetic
	}
	return strings.TrimSpace(string(subject)), nil
}

func (w *Worktrees) checkoutRef(ctx context.Context) (string, error) {
	out, err := executil.CommandContext(ctx, "git", "-C", w.repo, "rev-parse", "--symbolic-full-name", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("sessions: resolve checkout reference: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (w *Worktrees) restoreUnrecordedMerge(ctx context.Context, headRef, preSHA, mergedSHA, recordError string) error {
	currentRef, err := w.checkoutRef(ctx)
	if err != nil || currentRef != headRef || w.revParse(ctx, "HEAD") != mergedSHA {
		return fmt.Errorf("sessions: record merge rollback: %s; checkout changed before it could be restored", recordError)
	}
	if _, err := requireIdleGitOperation(ctx, w.repo); err != nil {
		return fmt.Errorf("sessions: record merge rollback: %s; %w", recordError, err)
	}
	// Git merge permits unrelated local edits. Reset only the merge's
	// changes, and let Git refuse to overwrite newly conflicting edits.
	if out, err := executil.CommandContext(ctx, "git", "-C", w.repo, "reset", "--merge", preSHA).CombinedOutput(); err != nil {
		return fmt.Errorf("sessions: record merge rollback: %s; restore checkout: %w", recordError, wrapCmdErr(err, out))
	}
	return fmt.Errorf("sessions: record merge rollback: %s; checkout restored", recordError)
}

// mergedRef / premergeRef are the rollback bookkeeping refs a successful
// Merge writes — see Merge's doc. They live under refs/openpanda/ so `git
// branch -a` stays clean while gc still treats them as reachable roots.
func mergedRef(id string) string   { return "refs/openpanda/merged/" + safeRefPart(id) }
func premergeRef(id string) string { return "refs/openpanda/premerge/" + safeRefPart(id) }

var unsafeRefChars = regexp.MustCompile(`[^a-zA-Z0-9_\-]`)

func safeRefPart(id string) string { return unsafeRefChars.ReplaceAllString(id, "-") }

// ErrNothingToRevert is Revert's answer when no recorded merge exists for the
// session — never merged, already reverted, or merged before the bookkeeping
// refs existed.
var ErrNothingToRevert = errors.New("sessions: no recorded merge to revert")

// ErrRevertDirty is Revert's refusal when the checkout has uncommitted work:
// both rollback paths (reset --hard, git revert) would entangle it.
var ErrRevertDirty = errors.New("sessions: checkout has uncommitted changes — commit or stash them first")

// ErrRevertConflict is returned once a failed session revert has been aborted.
var ErrRevertConflict = errors.New("sessions: revert could not be applied (aborted, your checkout is unchanged)")

// ErrRevertInProgress protects an existing sequencer operation or rebase.
var ErrRevertInProgress = errors.New("sessions: a Git revert, cherry-pick or rebase is already in progress in the checkout")

// ErrInvalidMergeRecord is returned for inconsistent rollback references.
var ErrInvalidMergeRecord = errors.New("sessions: recorded merge does not match its rollback target")

// Revert undoes a previously recorded session Merge. When HEAD is still the
// merge commit the rollback is a clean `git reset --hard <pre-merge>`; when
// later commits sit on top it becomes a `git revert -m 1` of the merge commit
// instead, so intervening work survives. Returns the resulting HEAD subject.
func (w *Worktrees) Revert(ctx context.Context, id string) (string, error) {
	if !ValidID(id) {
		return "", ErrNotFound
	}
	release, err := w.lockMergeState(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	merged := w.revParse(ctx, mergedRef(id))
	if merged == "" {
		return "", ErrNothingToRevert
	}
	state, err := requireIdleGitOperation(ctx, w.repo)
	if err != nil {
		return "", err
	}
	dirty, err := executil.CommandContext(ctx, "git", "-C", w.repo, "status", "--porcelain").Output()
	if err != nil {
		return "", fmt.Errorf("sessions: check checkout before revert: %w", err)
	}
	if strings.TrimSpace(string(dirty)) != "" {
		return "", ErrRevertDirty
	}
	head := w.revParse(ctx, "HEAD")
	parents := w.parents(ctx, merged)
	pre := w.revParse(ctx, premergeRef(id))
	if len(parents) == 0 || (pre != "" && pre != parents[0]) {
		return "", ErrInvalidMergeRecord
	}
	if len(parents) > 1 && w.revParse(ctx, Branch(id)) != "" && !w.isAncestor(ctx, parents[1], Branch(id)) {
		return "", ErrInvalidMergeRecord
	}
	// Older records may omit the first parent reference.
	pre = parents[0]
	switch {
	case head == merged && pre != "":
		// Nothing landed on top of the merge — erasing it is exact.
		if out, err := executil.CommandContext(ctx, "git", "-C", w.repo, "reset", "--hard", pre).CombinedOutput(); err != nil {
			return "", fmt.Errorf("sessions: git reset: %w", wrapCmdErr(err, out))
		}
	case w.isAncestor(ctx, merged, "HEAD"):
		// Later work sits on top: revert the merge commit so history and the
		// follow-up commits stay intact. A non-merge commit (a fast-forward
		// recorded before --no-ff) reverts plainly.
		argv := []string{"-C", w.repo, "-c", "user.name=OpenPanda", "-c", "user.email=openpanda@localhost", "revert", "--no-edit"}
		if len(parents) > 1 {
			argv = append(argv, "-m", "1")
		}
		argv = append(argv, merged)
		if out, err := executil.CommandContext(ctx, "git", argv...).CombinedOutput(); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 {
				// The request can end during Git's failure handling. Keep the
				// lock while restoring the checkout, with a bounded cleanup.
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				pending, readErr := os.ReadFile(state.revertHead)
				if readErr == nil && strings.TrimSpace(string(pending)) == merged &&
					w.revParse(cleanup, "HEAD") == head {
					abort := executil.CommandContext(cleanup, "git", "-C", w.repo, "revert", "--abort")
					if abortOut, abortErr := abort.CombinedOutput(); abortErr != nil {
						return "", fmt.Errorf("sessions: abort failed session revert: %w", wrapCmdErr(abortErr, abortOut))
					}
					return "", ErrRevertConflict
				}
			}
			return "", fmt.Errorf("sessions: git revert: %w", wrapCmdErr(err, out))
		}
	default:
		return "", errors.New("sessions: merge commit is no longer on this branch — history was rewritten; revert by hand")
	}
	_ = executil.CommandContext(ctx, "git", "-C", w.repo, "update-ref", "-d", mergedRef(id)).Run()
	_ = executil.CommandContext(ctx, "git", "-C", w.repo, "update-ref", "-d", premergeRef(id)).Run()
	subject := ""
	if out, err := executil.CommandContext(ctx, "git", "-C", w.repo, "log", "-1", "--format=%s").Output(); err == nil {
		subject = strings.TrimSpace(string(out))
	}
	return subject, nil
}

func (w *Worktrees) revParse(ctx context.Context, rev string) string {
	out, err := executil.CommandContext(ctx, "git", "-C", w.repo, "rev-parse", "--verify", rev).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

type gitOperationState struct {
	mergeHead  string
	revertHead string
}

// A manual operation reserves its own index and worktree until the user
// finishes it. Git stores these markers in the checkout's private git dir,
// including when the checkout is a linked worktree.
func requireIdleGitOperation(ctx context.Context, checkout string) (gitOperationState, error) {
	out, err := executil.CommandContext(ctx, "git", "-C", checkout, "rev-parse", "--absolute-git-dir").Output()
	if err != nil {
		return gitOperationState{}, fmt.Errorf("sessions: resolve checkout git directory: %w", err)
	}
	gitDir := strings.TrimRight(string(out), "\r\n")
	for _, name := range []string{"MERGE_HEAD", "REVERT_HEAD", "CHERRY_PICK_HEAD", "sequencer", "rebase-merge", "rebase-apply"} {
		if _, err := os.Lstat(filepath.Join(gitDir, name)); err == nil {
			if name == "MERGE_HEAD" {
				return gitOperationState{}, ErrMergeInProgress
			}
			return gitOperationState{}, ErrRevertInProgress
		} else if !errors.Is(err, os.ErrNotExist) {
			return gitOperationState{}, fmt.Errorf("sessions: inspect %s: %w", name, err)
		}
	}
	return gitOperationState{
		mergeHead:  filepath.Join(gitDir, "MERGE_HEAD"),
		revertHead: filepath.Join(gitDir, "REVERT_HEAD"),
	}, nil
}

// lockMergeState shares the Git common directory across independently opened
// Worktrees, linked checkouts, and the CLI and panel processes.
func (w *Worktrees) lockMergeState(ctx context.Context) (func(), error) {
	gitDir, err := w.commonGitDir(ctx)
	if err != nil {
		return nil, err
	}
	release, err := fslock.AcquireStrict(ctx, filepath.Join(gitDir, "openpanda-session-merge.lock"))
	if err != nil {
		return nil, fmt.Errorf("sessions: lock merge state: %w", err)
	}
	return release, nil
}

func (w *Worktrees) isAncestor(ctx context.Context, anc, desc string) bool {
	return executil.CommandContext(ctx, "git", "-C", w.repo, "merge-base", "--is-ancestor", anc, desc).Run() == nil
}

func (w *Worktrees) parents(ctx context.Context, rev string) []string {
	out, err := executil.CommandContext(ctx, "git", "-C", w.repo, "rev-list", "--parents", "-n", "1", rev).Output()
	if err != nil {
		return nil
	}
	if f := strings.Fields(string(out)); len(f) > 1 {
		return f[1:]
	}
	return nil
}

// DiffStat summarizes what a session's worktree would land on merge: the
// numstat roll-up plus the risk signals a reviewer wants BEFORE merging —
// sensitive paths (.env, keys), binary files line counts can't describe, and
// deletions, which are the changes that hurt most when wrong.
type DiffStat struct {
	FilesChanged int      `json:"files_changed"`
	Insertions   int      `json:"insertions"`
	Deletions    int      `json:"deletions"`
	Untracked    int      `json:"untracked"`
	Binary       []string `json:"binary,omitempty"`
	Sensitive    []string `json:"sensitive,omitempty"`
}

// sensitiveFileNames flags exact basenames whose merge should never be silent:
// credential material and environment files that agents love to "helpfully"
// touch.
var sensitiveFileNames = map[string]bool{
	".env": true, ".env.local": true, ".envrc": true,
	"id_rsa": true, "id_dsa": true, "id_ecdsa": true, "id_ed25519": true,
	".netrc": true, ".kubeconfig": true, ".htpasswd": true,
	"credentials": true, "secrets": true, "shadow": true,
}

// sensitiveFileExts flags extension-based credential material.
var sensitiveFileExts = map[string]bool{
	".pem": true, ".key": true, ".p12": true, ".pfx": true,
	".jks": true, ".keystore": true, ".kdbx": true,
}

// isSensitivePath reports whether path names a file a merge should flag:
// an exact sensitive basename, a credential extension, or an ".env" variant
// (.env.production, prod.env).
func isSensitivePath(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	if sensitiveFileNames[base] || sensitiveFileExts[filepath.Ext(base)] {
		return true
	}
	return strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env")
}

// Stat computes the merge-preview summary for the session worktree: changed
// tracked files with +/- counts, untracked file count, and the flagged paths.
// It reads exactly what Merge would commit — `git add -A` semantics — so the
// preview is honest about untracked files, which plain `git diff` hides.
func (w *Worktrees) Stat(ctx context.Context, id string) (DiffStat, error) {
	var st DiffStat
	if err := w.ensureExists(id); err != nil {
		return st, err
	}
	wt := w.Path(id)
	out, err := executil.CommandContext(ctx, "git", "-C", wt, "diff", "HEAD", "--numstat", "-z").Output()
	if err != nil {
		return st, fmt.Errorf("sessions: git numstat: %w", err)
	}
	seen := map[string]bool{}
	fields := strings.Split(string(out), "\x00")
	for i := 0; i < len(fields); i++ {
		rec := fields[i]
		if rec == "" {
			continue
		}
		f := strings.SplitN(rec, "\t", 3)
		if len(f) != 3 {
			continue
		}
		path := f[2]
		if path == "" {
			// -z rename record: "<add>\t<del>\t\0<new>\0<old>" — the pathname
			// pair follows as the next two fields.
			if i+1 < len(fields) {
				path = fields[i+1]
			}
			i += 2
		}
		if path == "" {
			continue
		}
		st.FilesChanged++
		seen[path] = true
		if f[0] == "-" { // binary files report -/-
			st.Binary = append(st.Binary, path)
		} else {
			if n, _ := strconv.Atoi(f[0]); n > 0 {
				st.Insertions += n
			}
			if n, _ := strconv.Atoi(f[1]); n > 0 {
				st.Deletions += n
			}
		}
		if isSensitivePath(path) {
			st.Sensitive = append(st.Sensitive, path)
		}
	}
	untracked, err := executil.CommandContext(ctx, "git", "-C", wt, "ls-files", "-z", "--others", "--exclude-standard").Output()
	if err != nil {
		return st, fmt.Errorf("sessions: git ls-files: %w", err)
	}
	for _, p := range strings.Split(string(untracked), "\x00") {
		if p == "" || seen[p] {
			continue
		}
		st.Untracked++
		if isSensitivePath(p) {
			st.Sensitive = append(st.Sensitive, p)
		}
	}
	return st, nil
}

// ensureExists verifies the session worktree is present (created by Ensure
// during the session's first ask).
func (w *Worktrees) ensureExists(id string) error {
	if !ValidID(id) {
		return ErrNotFound
	}
	if _, err := os.Stat(w.Path(id)); err != nil {
		return fmt.Errorf("sessions: no worktree for session %s (run a prompt first)", id)
	}
	return nil
}

// Remove deletes the session's worktree and its branch. Uncommitted changes
// are discarded (the worktree was the session's sandbox).
func (w *Worktrees) Remove(ctx context.Context, id string) error {
	if !ValidID(id) {
		return ErrNotFound
	}
	// Rewind snapshots live in the repository's ref namespace and become
	// unreachable the moment the worktree directory is gone: `git -C <deleted
	// dir>` cannot run, so a cleanup attempted after this point fails silently
	// and leaves one whole-tree commit per turn pinned forever. This is the last
	// moment they can be cleared, and every caller removes the worktree before
	// deleting the session row.
	dropCheckpoints(ctx, w.repo, id)
	path := w.Path(id)
	if _, err := os.Stat(path); err == nil {
		cmd := executil.CommandContext(ctx, "git", "-C", w.repo, "worktree", "remove", "--force", path)
		if _, err := cmd.CombinedOutput(); err != nil {
			// Fall back to pruning a half-deleted worktree.
			_ = os.RemoveAll(path)
			prune := executil.CommandContext(ctx, "git", "-C", w.repo, "worktree", "prune")
			_, _ = prune.CombinedOutput()
		}
	}
	del := executil.CommandContext(ctx, "git", "-C", w.repo, "branch", "-D", Branch(id))
	_, _ = del.CombinedOutput()
	// Rollback bookkeeping must not outlive the session it describes.
	_ = executil.CommandContext(ctx, "git", "-C", w.repo, "update-ref", "-d", mergedRef(id)).Run()
	_ = executil.CommandContext(ctx, "git", "-C", w.repo, "update-ref", "-d", premergeRef(id)).Run()
	return nil
}

func (w *Worktrees) commonGitDir(ctx context.Context) (string, error) {
	admin, err := executil.CommandContext(ctx, "git", "-C", w.repo, "rev-parse", "--git-common-dir").Output()
	if err != nil {
		return "", fmt.Errorf("sessions: rev-parse --git-common-dir: %w", err)
	}
	gitDir := strings.TrimSpace(string(admin))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(w.repo, gitDir)
	}
	return gitDir, nil
}

// excludeWorktreeDir adds the runtime directory to the repository's local Git
// excludes. The common directory also covers linked worktrees.
func (w *Worktrees) excludeWorktreeDir() error {
	gitDir, err := w.commonGitDir(context.Background())
	if err != nil {
		return err
	}
	excludePath := filepath.Join(gitDir, "info", "exclude")
	existing, _ := os.ReadFile(excludePath)
	for _, line := range strings.Split(string(existing), "\n") {
		if strings.TrimSpace(line) == worktreeDir+"/" {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(excludePath), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(excludePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if len(existing) > 0 && !strings.HasSuffix(string(existing), "\n") {
		if _, err := f.WriteString("\n"); err != nil {
			return err
		}
	}
	// The whole runtime tree, not just worktrees/. Repos that already carry
	// the old narrower line get the broader one appended; git honours both.
	present := false
	for _, line := range strings.Split(string(existing), "\n") {
		if strings.TrimSpace(line) == runtimeDir+"/" {
			present = true
			break
		}
	}
	if present {
		return nil
	}
	_, err = fmt.Fprintf(f, "# openpanda runtime state (worktrees, uploads, task scratch)\n%s/\n", runtimeDir)
	return err
}
