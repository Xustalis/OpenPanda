// SPDX-License-Identifier: AGPL-3.0-or-later

// Package projects makes a project a first-class entity rather than a name that
// happens to appear on some tasks.
//
// Before this package a "project" was one Markdown file under projects/. Tasks
// carried a project name, the queue could filter on it, and that was the whole
// model: there was no record of what a project is, no directory where its work
// happens, and no notion of the one you are currently in — so every ask had to
// name it again, and a task delegated to another machine arrived carrying a name
// that machine had never heard of.
//
// Two things live here. The metadata (name, work dir, description, timestamps)
// is what makes a project addressable and portable; the work dir in particular
// is the tree a task runs in and therefore the tree that travels with a
// delegation. And the active-project pointer, which has to be on disk rather
// than in memory because `panda ask` is a one-shot process: a pointer held in
// RAM would be forgotten between two consecutive commands.
//
// The project's *memory* stays where it was, in internal/memory.Projects — this
// package deliberately does not own it. The isolation wall (docs/memory-lifecycle.md) is
// structural, and moving project memory behind a store that also knows about
// work directories and active state would be the first crack in it.
package projects

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// activeKey is the settings row holding the current project. One row, because
// "which project am I in" is a property of this machine, not of a session: the
// REPL, a bare `panda ask` and the web console are all looking at the same node.
const activeKey = "active_project"

// favoritesKey is the settings row holding the directories the console user
// starred in the directory picker. A JSON array of absolute paths, most
// recently starred first. It lives beside active_project rather than in a table
// of its own: a star is a preference of this machine, the same way "which
// project am I in" is, and both are a handful of rows at most.
const favoritesKey = "favorite_dirs"

// ErrNotFound reports a project name that is not in the table.
var ErrNotFound = errors.New("projects: no such project")

// ErrExists reports a create/rename onto a name already taken.
var ErrExists = errors.New("projects: project already exists")

// Approval remember scopes: where an approval card's "remember" writes the
// answer it was given. Once applies the answer to that prompt only.
const (
	ScopeOnce    = "once"
	ScopeSession = "session"
	ScopeProject = "project"
)

// Approval decision values: the remembered answer the tier-2 gate replays.
const (
	DecisionApprove = "approve"
	DecisionDeny    = "deny"
)

// Project is one project's metadata. WorkDir is absolute when set; empty means
// the project has no tree of its own and its tasks run in the node's work
// directory, which is how a memory-only project (every project that existed
// before this table) keeps working.
type Project struct {
	Name        string    `json:"name"`
	WorkDir     string    `json:"work_dir,omitempty"`
	Description string    `json:"description,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	// ApprovalMode is a project-scoped override of the node's approval.mode
	// gate (always|on-request|never); empty inherits the global policy.
	ApprovalMode string `json:"approval_mode,omitempty"`
	// ApprovalScope picks where the "remember" choice on an approval card
	// writes its answer by default (once|session|project); empty reads as
	// session — narrower than the project row itself.
	ApprovalScope string `json:"approval_scope,omitempty"`
	// ApprovalDecision is the remembered project-level answer (approve|deny)
	// the gate replays instead of prompting again; empty remembers nothing.
	ApprovalDecision string `json:"approval_decision,omitempty"`
}

// NormalizedScope reads the configured remember-scope, defaulting to session:
// a project that never picked one remembers approvals for the conversation it
// was granted in — a default narrower than persisting onto the project row.
func (p Project) NormalizedScope() string {
	switch p.ApprovalScope {
	case ScopeOnce, ScopeSession, ScopeProject:
		return p.ApprovalScope
	default:
		return ScopeSession
	}
}

// UsableWorkDir is WorkDir when it still answers to the breadth rule, "" when it
// does not. Rows written before ValidateWorkDir existed can name the home
// directory (home-directory adoption created them), and every reader that took
// WorkDir at face value propagated a path the executor refuses — a task then
// failed at creation with "work dir is too broad" and nothing in the message
// pointed at the project row that produced it. Readers use this instead: a
// too-broad row degrades to "no work dir of its own" (the task falls back to its
// own private directory) rather than poisoning every task under the project.
// The row itself is left alone — `panda project show` reports it, and the
// operator fixes or removes it.
func (p Project) UsableWorkDir() string {
	if p.WorkDir == "" {
		return ""
	}
	if ValidateWorkDir(p.WorkDir) != nil {
		return ""
	}
	return p.WorkDir
}

// ValidateApprovalMode rejects a project approval mode outside the understood
// set. "" means "inherit the global gate" and is always legal; the alias words
// config accepts (strict/auto) are legal here too so a policy can be written in
// the vocabulary the config file already uses — the engine normalizes either
// way. Anything else is a typo that must not silently degrade to on-request.
func ValidateApprovalMode(mode string) error {
	switch mode {
	case "", "always", "on-request", "never", "strict", "auto", "prompt":
		return nil
	default:
		return fmt.Errorf("projects: approval mode %q is invalid (want always, on-request, or never)", mode)
	}
}

// ValidateApprovalScope rejects a remember-scope outside once|session|project.
func ValidateApprovalScope(scope string) error {
	switch scope {
	case "", ScopeOnce, ScopeSession, ScopeProject:
		return nil
	default:
		return fmt.Errorf("projects: approval scope %q is invalid (want once, session, or project)", scope)
	}
}

// ValidateApprovalDecision rejects a remembered answer outside approve|deny.
func ValidateApprovalDecision(decision string) error {
	switch decision {
	case "", DecisionApprove, DecisionDeny:
		return nil
	default:
		return fmt.Errorf("projects: approval decision %q is invalid (want approve or deny)", decision)
	}
}

// Store is the projects table plus the settings row that names the active one.
type Store struct {
	db  *sql.DB
	now func() int64
}

// NewStore wraps an already-migrated database.
func NewStore(db *sql.DB) *Store {
	return &Store{db: db, now: func() int64 { return time.Now().Unix() }}
}

// ValidateName rejects names that cannot be used as a path segment or a wire
// value. A project name reaches the filesystem (its memory file), the bus (the
// delegation payload) and the CLI (as an argument), so the safe set is the
// intersection of all three rather than whatever SQLite would accept.
func ValidateName(name string) error {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return fmt.Errorf("projects: name is empty")
	case len(name) > 64:
		return fmt.Errorf("projects: name is longer than 64 characters")
	case name == "." || name == "..":
		return fmt.Errorf("projects: name %q is a path segment", name)
	case strings.ContainsAny(name, `/\:*?"<>|`):
		return fmt.Errorf("projects: name %q contains a path or shell character", name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("projects: name contains a control character")
		}
	}
	return nil
}

// ErrWorkDirTooBroad reports a work dir that is a filesystem root, the home
// directory, or a system tree — a tree no task "works in".
var ErrWorkDirTooBroad = errors.New("projects: work dir is too broad")

// ValidateWorkDir rejects a work dir that would make the project table a
// read-anything switch. It exists because the web console treats every
// project's work dir as a readable root (/api/fs/read, /api/fs/image), so
// `{"work_dir": "/"}` used to turn one authenticated request into a viewer for
// the whole disk. The panel's own comment calls that boundary the reason reads
// stay inside the node's directories; a boundary the same credential can widen
// is not a boundary.
//
// The rule is deliberately about breadth, not ownership or existence: any
// directory deep enough to be somebody's project passes, while the roots that
// mean "the entire machine" — a volume root, the home directory or one of its
// ancestors, and the system trees every OS keeps — do not. A work dir that does
// not exist yet stays legal, because a project may be created before its tree.
func ValidateWorkDir(abs string) error {
	if abs == "" {
		return nil
	}
	clean := filepath.Clean(abs)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("projects: work dir %q is not absolute", abs)
	}
	if parent := filepath.Dir(clean); parent == clean {
		return fmt.Errorf("%w: %s is a filesystem root", ErrWorkDirTooBroad, clean)
	}
	real, err := evalSymlinksDeepestAncestor(clean)
	if err != nil {
		return fmt.Errorf("projects: resolve work dir %q: %w", abs, err)
	}
	// The same breadth rule on the resolved path: a symlink whose target is a
	// volume root passes the check above (its own parent is an ordinary
	// directory) while every read through it sees the whole disk.
	if parent := filepath.Dir(real); parent == real {
		return fmt.Errorf("%w: %s resolves to the filesystem root", ErrWorkDirTooBroad, clean)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if realHome, err := filepath.EvalSymlinks(home); err == nil {
			home = realHome
		}
		// The home directory itself and every ancestor of it (which includes
		// "/" and "C:\Users") are all wider than any single project.
		if rel, err := filepath.Rel(real, home); err == nil &&
			(rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
			return fmt.Errorf("%w: %s is the home directory or an ancestor of it", ErrWorkDirTooBroad, clean)
		}
	}
	for _, sys := range systemTrees {
		if strings.EqualFold(real, sys) {
			return fmt.Errorf("%w: %s is a system directory", ErrWorkDirTooBroad, clean)
		}
	}
	// Naming a tree *inside* the OS-managed ones is the same statement as
	// naming the tree itself: `C:\Windows\Temp\x` and `/etc/cron.d/y` are not
	// projects either. Only the trees that never host one are matched this
	// way — `C:\Users` and `/var`, `/opt` hold real checkouts, and the home
	// rule above already refuses the wider ancestors.
	for _, sys := range systemSubTrees {
		if withinTree(real, sys) {
			return fmt.Errorf("%w: %s is inside a system directory (%s)", ErrWorkDirTooBroad, clean, sys)
		}
	}
	return nil
}

// evalSymlinksDeepestAncestor resolves symlinks for clean by walking upward
// until an existing ancestor is found, resolving that ancestor with
// filepath.EvalSymlinks, and re-appending the remaining path segments. A
// dangling symlink fails closed instead of walking past it.
func evalSymlinksDeepestAncestor(clean string) (string, error) {
	if clean == "" {
		return "", os.ErrInvalid
	}
	cur := clean
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		// If cur exists as a broken symlink, walking past it would hide its target.
		if _, lerr := os.Lstat(cur); lerr == nil {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// withinTree reports whether path is root itself or lives under it, comparing
// whole path components — `/etcetera` is not inside `/etc`. filepath.Rel folds
// case on Windows and does not on Linux, which is the comparison each platform
// wants.
func withinTree(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// systemSubTrees are the OS-managed trees whose contents are never a project.
// Kept apart from systemTrees because these are refused by containment, not by
// name: a work dir may live under C:\Users or /var/www, but never under
// C:\Windows or /etc. /var is deliberately absent — on macOS it resolves to
// /private/var, and that tree holds /var/folders (the temp root every test and
// every scratch checkout lives in) as well as /var/www. Naming /var itself is
// still refused by the exact-match list above.
var systemSubTrees = []string{
	"/etc", "/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/boot",
	"/dev", "/proc", "/sys", "/System", "/Library", "/private/etc",
	`C:\Windows`, `C:\Program Files`, `C:\Program Files (x86)`, `C:\ProgramData`,
}

// systemTrees are the OS-managed trees that are never a project: naming one as
// a work dir means "read the system", which is the shape this check exists to
// refuse. Compare on the resolved path, so a symlink into one is caught too.
var systemTrees = []string{
	"/etc", "/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/boot",
	"/dev", "/proc", "/sys", "/var", "/opt", "/System", "/Library",
	"/private/etc", "/private/var",
	`C:\Windows`, `C:\Program Files`, `C:\Program Files (x86)`,
	`C:\ProgramData`, `C:\Users`, `C:\Windows\System32`,
}

// Create inserts a project. workDir is resolved to an absolute path so a project
// created from one directory still points at the same tree when a task runs from
// another — the daemon's cwd is not the cwd of whoever typed the command.
//
// A named workDir is CREATED when missing. `panda project new feat-a --dir
// D:/proj/feat-a` reads as "make me a project rooted here", and a project whose
// directory does not exist yet used to leave every task to discover that at run
// time: prepareRunDir would mkdir it anyway, but `project show` claimed a path
// that was not there and an isolate child silently degraded to a plain copy
// (gitRepoRootOf needs a real repository root). Creating it here makes the row
// and the filesystem agree the moment the command returns. An existing
// directory is left untouched — pointing --dir at a live checkout must not
// disturb it — and a failure to create is reported rather than stored as a
// project that cannot run.
func (s *Store) Create(name, workDir, description string) (Project, error) {
	name = strings.TrimSpace(name)
	if err := ValidateName(name); err != nil {
		return Project{}, err
	}
	if workDir != "" {
		abs, err := filepath.Abs(workDir)
		if err != nil {
			return Project{}, fmt.Errorf("projects: resolve work dir: %w", err)
		}
		if err := ValidateWorkDir(abs); err != nil {
			return Project{}, err
		}
		workDir = abs
	}
	// Project memory and skills live under projects/<name>/ on this disk, and
	// APFS and NTFS fold case: "Foo" and "foo" are two rows in SQLite but one
	// directory, so the two projects would share (and overwrite) each other's
	// memory. Refuse the case-folded duplicate here; the BINARY primary key
	// alone cannot see it. This runs after the work-dir validation so a
	// re-create that names a refused directory reports that reason, not a
	// name clash.
	var clash string
	switch err := s.db.QueryRow(
		`SELECT name FROM projects WHERE name = ? COLLATE NOCASE LIMIT 1`, name).Scan(&clash); {
	case err == nil:
		return Project{}, fmt.Errorf("%w: %s", ErrExists, clash)
	case !errors.Is(err, sql.ErrNoRows):
		return Project{}, err
	}
	if workDir != "" {
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			return Project{}, fmt.Errorf("projects: create work dir %s: %w", workDir, err)
		}
	}
	ts := s.now()
	_, err := s.db.Exec(
		`INSERT INTO projects (name, work_dir, description, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?)`, name, workDir, description, ts, ts)
	if err != nil {
		if isUniqueViolation(err) {
			return Project{}, fmt.Errorf("%w: %s", ErrExists, name)
		}
		return Project{}, err
	}
	return s.Get(name)
}

// projectColumns is the SELECT list every project read shares, so the approval
// columns cannot drift out of one query while the others keep working.
const projectColumns = `name, work_dir, description, created_at, updated_at,
	approval_mode, approval_scope, approval_decision`

// scanProject reads one row of projectColumns into a Project.
func scanProject(row interface{ Scan(...any) error }) (Project, error) {
	var p Project
	var created, updated int64
	err := row.Scan(&p.Name, &p.WorkDir, &p.Description, &created, &updated,
		&p.ApprovalMode, &p.ApprovalScope, &p.ApprovalDecision)
	if err != nil {
		return Project{}, err
	}
	p.CreatedAt = time.Unix(created, 0)
	p.UpdatedAt = time.Unix(updated, 0)
	return p, nil
}

// Get reads one project.
func (s *Store) Get(name string) (Project, error) {
	p, err := scanProject(s.db.QueryRow(
		`SELECT `+projectColumns+` FROM projects WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Project{}, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	return p, err
}

// GetFold reads one project matching the name case-insensitively. Task
// inputs carry project names from two sources — the operator's flags, which
// arrive verbatim, and the classifier's spec.project, which arrives in the
// casing the model inferred from the directory ("Needlen" for a "needlen"
// row). Both spell the same tree; the registry answers with the canonical
// stored name so locks, approval policy and the task row agree on one.
func (s *Store) GetFold(name string) (Project, error) {
	// LIMIT 1 is not decorative: an older build could create "Foo" and "foo"
	// as separate rows, and without an order the answer varied between calls.
	p, err := scanProject(s.db.QueryRow(
		`SELECT `+projectColumns+` FROM projects WHERE name = ? COLLATE NOCASE ORDER BY name LIMIT 1`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Project{}, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	return p, err
}

// FindByWorkDir looks up the first project pointing at the given work directory.
func (s *Store) FindByWorkDir(dir string) (Project, error) {
	if dir == "" {
		return Project{}, ErrNotFound
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Project{}, err
	}
	p, err := scanProject(s.db.QueryRow(
		`SELECT `+projectColumns+` FROM projects WHERE work_dir = ? ORDER BY updated_at DESC LIMIT 1`,
		abs))
	if errors.Is(err, sql.ErrNoRows) {
		return Project{}, fmt.Errorf("%w: workdir %s", ErrNotFound, abs)
	}
	return p, err
}

// List returns every project, newest activity first.
func (s *Store) List() ([]Project, error) {
	rows, err := s.db.Query(
		`SELECT ` + projectColumns + ` FROM projects
		 ORDER BY updated_at DESC, name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Update rewrites a project's work dir and description. An empty string clears
// the field, which is how a project gives up its tree.
func (s *Store) Update(name, workDir, description string) (Project, error) {
	if workDir != "" {
		abs, err := filepath.Abs(workDir)
		if err != nil {
			return Project{}, fmt.Errorf("projects: resolve work dir: %w", err)
		}
		if err := ValidateWorkDir(abs); err != nil {
			return Project{}, err
		}
		workDir = abs
	}
	res, err := s.db.Exec(
		`UPDATE projects SET work_dir = ?, description = ?, updated_at = ? WHERE name = ?`,
		workDir, description, s.now(), name)
	if err != nil {
		return Project{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Project{}, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	return s.Get(name)
}

// SetApprovalPolicy writes a project's approval overrides. mode is
// always|on-request|never (or the config's alias spellings); "" inherits the
// global gate. scope is once|session|project; "" restores the session default.
// Unknown values are rejected rather than normalized away — a typo'd policy
// silently reading as a different mode is how gates open by accident. The
// project is adopted when it only exists as a memory file, matching every
// other path that resolves a name to a project.
func (s *Store) SetApprovalPolicy(name, mode, scope string) error {
	if err := ValidateApprovalMode(mode); err != nil {
		return err
	}
	if err := ValidateApprovalScope(scope); err != nil {
		return err
	}
	if _, err := s.EnsureFromName(name); err != nil {
		return err
	}
	_, err := s.db.Exec(
		`UPDATE projects SET approval_mode = ?, approval_scope = ?, updated_at = ? WHERE name = ?`,
		mode, scope, s.now(), name)
	return err
}

// SetApprovalDecision writes the remembered project-level approval answer —
// approve|deny, or "" to forget. This is the write the "remember" choice on an
// approval card lands when its scope is project.
func (s *Store) SetApprovalDecision(name, decision string) error {
	if err := ValidateApprovalDecision(decision); err != nil {
		return err
	}
	if _, err := s.EnsureFromName(name); err != nil {
		return err
	}
	_, err := s.db.Exec(
		`UPDATE projects SET approval_decision = ?, updated_at = ? WHERE name = ?`,
		decision, s.now(), name)
	return err
}

// Rename moves a project to a new name, carrying the active pointer with it. The
// two writes are one transaction: a rename that renamed the row but left the
// pointer behind would leave the user "inside" a project that no longer exists.
//
// The caller is responsible for the project's memory file and for any tasks that
// reference the old name — renaming is metadata here, and the CLI wires the rest.
func (s *Store) Rename(oldName, newName string) (Project, error) {
	newName = strings.TrimSpace(newName)
	if err := ValidateName(newName); err != nil {
		return Project{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Project{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var clash string
	if err := tx.QueryRow(`SELECT name FROM projects WHERE name = ? COLLATE NOCASE AND name != ?`,
		newName, oldName).Scan(&clash); err == nil {
		return Project{}, fmt.Errorf("%w: %s (conflicts with %s)", ErrExists, newName, clash)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Project{}, err
	}

	res, err := tx.Exec(`UPDATE projects SET name = ?, updated_at = ? WHERE name = ?`,
		newName, s.now(), oldName)
	if err != nil {
		if isUniqueViolation(err) {
			return Project{}, fmt.Errorf("%w: %s", ErrExists, newName)
		}
		return Project{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Project{}, fmt.Errorf("%w: %s", ErrNotFound, oldName)
	}
	if _, err := tx.Exec(`UPDATE settings SET value = ? WHERE key = ? AND value = ?`,
		newName, activeKey, oldName); err != nil {
		return Project{}, err
	}
	p, err := scanProject(tx.QueryRow(`SELECT `+projectColumns+` FROM projects WHERE name = ?`, newName))
	if err != nil {
		return Project{}, err
	}
	if err := tx.Commit(); err != nil {
		return Project{}, err
	}
	return p, nil
}

// Delete removes a project's metadata and clears the active pointer when it named
// this one. It does not touch the work directory: deleting a project is an act of
// bookkeeping, and silently removing a tree the user pointed at would be the one
// irreversible thing in this package.
func (s *Store) Delete(name string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(`DELETE FROM projects WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	if _, err := tx.Exec(`DELETE FROM settings WHERE key = ? AND value = ?`, activeKey, name); err != nil {
		return err
	}
	return tx.Commit()
}

// Active returns the current project's name, or "" when none is set. A pointer at
// a project that has since been deleted reads as "" rather than as an error: the
// caller's next question is always "which project am I in", and "none" is the
// honest answer.
func (s *Store) Active() (string, error) {
	var name string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, activeKey).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if _, err := s.Get(name); err != nil {
		if errors.Is(err, ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	return name, nil
}

// SetActive points at a project, which must exist — entering a project that was
// never created would make every later "which project am I in" answer a lie.
func (s *Store) SetActive(name string) error {
	if _, err := s.Get(name); err != nil {
		return err
	}
	_, err := s.db.Exec(
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, activeKey, name)
	return err
}

// ClearActive leaves whatever project was current. Idempotent: leaving when you
// are not in a project is not an error, it is already true.
func (s *Store) ClearActive() error {
	_, err := s.db.Exec(`DELETE FROM settings WHERE key = ?`, activeKey)
	return err
}

// Favorites returns the starred directories, most recently starred first. A
// missing row is an empty list and not an error — nobody has starred anything
// yet — and a row that no longer parses reads the same way: the picker must
// open even if the settings file was hand-edited into nonsense.
func (s *Store) Favorites() ([]string, error) {
	return readFavorites(s.db)
}

// rowQueryer is the read half both the connection and a transaction satisfy:
// the star update reads and writes inside one transaction, and the plain read
// runs the same code on the connection.
type rowQueryer interface {
	QueryRow(query string, args ...any) *sql.Row
}

// execer is the write half, for the same reason.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func readFavorites(q rowQueryer) ([]string, error) {
	var raw string
	err := q.QueryRow(`SELECT value FROM settings WHERE key = ?`, favoritesKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var dirs []string
	if err := json.Unmarshal([]byte(raw), &dirs); err != nil {
		return []string{}, nil
	}
	if dirs == nil {
		return []string{}, nil
	}
	return dirs, nil
}

// SetFavorite stars or unstars one directory and returns the new list. The
// comparison is the picker's own (`favoriteKey`): a trailing separator or a
// different case does not make a second star, because on Windows those are the
// same folder and starring it twice would show two rows for one place.
//
// The read and the write share one transaction. Done as two statements they
// were a lost-update race — every caller read the same list and the last
// writer's copy won, so 24 concurrent stars left five rows — and a star is
// only useful if the next read returns it. The store opens with
// `_txlock=immediate` (internal/storage), so Begin takes the write lock and
// concurrent stars queue on it instead of overwriting each other.
func (s *Store) SetFavorite(path string, on bool) ([]string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("projects: empty favourite path")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	dirs, err := readFavorites(tx)
	if err != nil {
		return nil, err
	}
	key := favoriteKey(path)
	out := make([]string, 0, len(dirs)+1)
	if on {
		// Newest first: the star you just set is the one you are about to use.
		out = append(out, path)
	}
	for _, d := range dirs {
		if favoriteKey(d) == key {
			continue
		}
		out = append(out, d)
	}
	if err := writeFavorites(tx, out); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// favoriteKey is the identity of a starred folder: cleaned, trimmed and
// case-folded, which is what "the same directory" means to the console.
func favoriteKey(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	// A Windows path is case-insensitive, a POSIX one is not: folding
	// unconditionally made /data/Reports and /data/reports one star, and
	// starring the second silently dropped the first.
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

// writeFavorites replaces the row. An empty list deletes it rather than storing
// `[]`, so "no favourites" has one representation on disk.
func writeFavorites(e execer, dirs []string) error {
	if len(dirs) == 0 {
		_, err := e.Exec(`DELETE FROM settings WHERE key = ?`, favoritesKey)
		return err
	}
	raw, err := json.Marshal(dirs)
	if err != nil {
		return err
	}
	_, err = e.Exec(
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, favoritesKey, string(raw))
	return err
}

// Touch moves a project's updated_at, which is what orders `panda project list`.
// Called when work happens in a project rather than when its row is edited, so
// the list reads as "what I have been working on".
func (s *Store) Touch(name string) error {
	_, err := s.db.Exec(`UPDATE projects SET updated_at = ? WHERE name = ?`, s.now(), name)
	return err
}

// EnsureFromName creates a metadata row for a project that only ever existed as a
// memory file. Projects predate this table, so a name that appears on a task or
// in projects/<name>/ must still resolve to a project; this is the adoption path,
// and it is idempotent.
func (s *Store) EnsureFromName(name string) (Project, error) {
	if p, err := s.Get(name); err == nil {
		return p, nil
	} else if !errors.Is(err, ErrNotFound) {
		return Project{}, err
	}
	return s.Create(name, "", "")
}

// isUniqueViolation reports whether err is SQLite's primary-key conflict. The
// pure-Go driver reports it as a message rather than a typed error, so the string
// is what there is to match on.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "constraint failed")
}
