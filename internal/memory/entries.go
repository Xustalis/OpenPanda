// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/util"
	"github.com/google/uuid"
)

// EntryFilter selects curated entries. An empty Status means active only.
// When Visibility is empty, private entries are excluded by default.
type EntryFilter struct {
	Subjects   []string
	Status     string
	ProjectKey string
	Shareable  *bool
	Visibility []Visibility
	Lifecycle  string
	BundleID   string
	Limit      int
}

// EntryLineHash returns the canonical content hash kept in memory_entries for
// one curated Vault line so SyncEntriesFromVault detects out-of-band edits.
func EntryLineHash(e Entry) string {
	return entryLineHash(e)
}

// entryLineHash is the content hash the index keeps for one curated line. It
// is what SyncEntriesFromVault compares to decide whether a file line changed.
func entryLineHash(e Entry) string {
	sum := sha256.Sum256([]byte(FormatEntryLine(e)))
	return hex.EncodeToString(sum[:])
}

// UpsertEntry indexes one curated entry. When the entry carries a stable key,
// every active entry with the same (subject, key) is superseded rather than
// overwritten, so preference history stays inspectable. S0 content is refused;
// S1 content is indexed for FTS5 but never vectorized.
func (s *LongTermStore) UpsertEntry(ctx context.Context, e Entry) (Entry, error) {
	docVec, trigVec := s.precomputeEntryVectors(ctx, e)
	return s.upsertEntryWithVecs(ctx, e, docVec, trigVec)
}

func (s *LongTermStore) upsertEntryWithVecs(ctx context.Context, e Entry, docVec, trigVec precomputedVec) (Entry, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Entry{}, err
	}
	defer tx.Rollback()
	e, err = s.upsertEntryTx(ctx, tx, e, docVec, trigVec)
	if err != nil {
		return Entry{}, err
	}
	return e, tx.Commit()
}

func (s *LongTermStore) precomputeEntryVectors(ctx context.Context, e Entry) (docVec, trigVec precomputedVec) {
	if s == nil || s.embedder == nil || strings.TrimSpace(e.Content) == "" || !ValidSubject(e.Subject) {
		return precomputedVec{}, precomputedVec{}
	}
	if security.ClassifySensitivity(e.Content) == security.SensitivityS0 {
		return precomputedVec{}, precomputedVec{}
	}
	if NormalizeVisibility(e.Visibility) == VisibilityPrivate {
		return precomputedVec{}, precomputedVec{}
	}
	if security.ClassifySensitivity(e.Content) == security.SensitivityS2 &&
		security.ClassifySensitivity(e.AttrKey) == security.SensitivityS2 {
		docVec = s.precomputeEmbed(ctx, e.AttrKey+" "+e.Content)
	}
	if len(e.Triggers) > 0 {
		triggerText := strings.Join(e.Triggers, " ")
		if security.ClassifySensitivity(triggerText) == security.SensitivityS2 {
			trigVec = s.precomputeEmbed(ctx, triggerText)
		}
	}
	return docVec, trigVec
}

func (s *LongTermStore) upsertEntryTx(ctx context.Context, tx *sql.Tx, e Entry, docVec, trigVec precomputedVec) (Entry, error) {
	if strings.TrimSpace(e.Content) == "" {
		return Entry{}, errors.New("memory: entry content must not be empty")
	}
	if !ValidSubject(e.Subject) {
		return Entry{}, fmt.Errorf("memory: invalid entry subject %q", e.Subject)
	}
	if security.ClassifySensitivity(e.Content) == security.SensitivityS0 {
		return Entry{}, security.ErrS0Blocked
	}
	now := s.now().Unix()
	if e.EntryID == "" {
		e.EntryID = "ent-" + uuid.NewString()
	}
	if e.Status == "" {
		e.Status = EntryStatusActive
	}
	if e.Confidence <= 0 {
		e.Confidence = 0.85
	}
	if e.ValidFrom == 0 {
		e.ValidFrom = now
	}
	if e.OriginClass == "" {
		e.OriginClass = "agent"
	}
	if e.SessionKind == "" {
		e.SessionKind = "interactive"
	}
	e.Visibility = NormalizeVisibility(e.Visibility)
	if e.Lifecycle == "" {
		e.Lifecycle = LifecycleDurable
	}
	e.UpdatedAt = now
	e.ContentSHA256 = entryLineHash(e)

	if e.AttrKey != "" {
		var staleIDs []string
		rows, qerr := tx.QueryContext(ctx,
			`SELECT entry_id FROM memory_entries WHERE subject = ? AND attr_key = ? AND status = 'active' AND entry_id != ?`,
			e.Subject, e.AttrKey, e.EntryID)
		if qerr != nil {
			return Entry{}, qerr
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return Entry{}, err
			}
			staleIDs = append(staleIDs, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return Entry{}, err
		}
		_ = rows.Close()
		if _, err := tx.ExecContext(ctx,
			`UPDATE memory_entries SET status = 'superseded', superseded_by = ?, valid_to = ?, updated_at = ?
			 WHERE subject = ? AND attr_key = ? AND status = 'active' AND entry_id != ?`,
			e.EntryID, now, now, e.Subject, e.AttrKey, e.EntryID); err != nil {
			return Entry{}, err
		}
		for _, id := range staleIDs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, id); err != nil {
				return Entry{}, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, id); err != nil {
				return Entry{}, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, triggerVectorDocID(id)); err != nil {
				return Entry{}, err
			}
		}
	}

	triggers, _ := json.Marshal(nonNilStrings(e.Triggers))
	projects, _ := json.Marshal(nonNilStrings(e.ProjectKeys))
	sources, _ := json.Marshal(nonNilStrings(e.SourceIDs))
	shareable := 0
	if e.Shareable {
		shareable = 1
	}
	asserted := 0
	if e.Asserted {
		asserted = 1
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_entries(entry_id, file, line_no, subject, category, attr_key, content, status,
			observed_at, superseded_by, importance, triggers, project_keys, origin_class, session_kind,
			source_ids, content_sha256, confidence, shareable, valid_from, valid_to, asserted,
			recall_count, last_recalled_at, updated_at,
			visibility, lifecycle, recheck_at, source_peer_id, bundle_id)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(entry_id) DO UPDATE SET
			file=excluded.file, line_no=excluded.line_no, subject=excluded.subject, category=excluded.category,
			attr_key=excluded.attr_key, content=excluded.content, status=excluded.status,
			observed_at=excluded.observed_at, superseded_by=excluded.superseded_by, importance=excluded.importance,
			triggers=excluded.triggers, project_keys=excluded.project_keys, origin_class=excluded.origin_class,
			session_kind=excluded.session_kind, source_ids=excluded.source_ids, content_sha256=excluded.content_sha256,
			confidence=excluded.confidence, shareable=excluded.shareable, valid_from=excluded.valid_from,
			valid_to=excluded.valid_to, asserted=excluded.asserted, updated_at=excluded.updated_at,
			visibility=excluded.visibility, lifecycle=excluded.lifecycle, recheck_at=excluded.recheck_at,
			source_peer_id=excluded.source_peer_id, bundle_id=excluded.bundle_id`,
		e.EntryID, e.File, e.LineNo, e.Subject, e.Category, e.AttrKey, e.Content, e.Status,
		e.ObservedAt, e.SupersededBy, e.Importance, string(triggers), string(projects), e.OriginClass, e.SessionKind,
		string(sources), e.ContentSHA256, e.Confidence, shareable, e.ValidFrom, e.ValidTo, asserted,
		e.RecallCount, e.LastRecalledAt, e.UpdatedAt,
		string(e.Visibility), e.Lifecycle, e.RecheckAt, e.SourcePeerID, e.BundleID); err != nil {
		return Entry{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, e.EntryID); err != nil {
		return Entry{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_fts(doc_id, kind, scope, tokens) VALUES(?, 'entry', ?, ?)`,
		e.EntryID, e.Subject, PreTokenizeFTS(e.AttrKey+" "+e.Content)); err != nil {
		return Entry{}, err
	}
	// Privacy boundary: private entries and S0/S1 content are never vectorized.
	if e.Visibility != VisibilityPrivate && len(docVec.vec) > 0 {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
			 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
			e.EntryID, docVec.tag, len(docVec.vec), docVec.vec, now); err != nil {
			return Entry{}, err
		}
	} else if e.Visibility == VisibilityPrivate {
		if _, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id IN (?, ?)`, e.EntryID, triggerVectorDocID(e.EntryID)); err != nil {
			return Entry{}, err
		}
	}
	// Trigger phrases get their own vector so MatchTriggers can prefilter
	// against the message without embedding the whole entry.
	if e.Visibility != VisibilityPrivate && len(trigVec.vec) > 0 {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
			 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
			triggerVectorDocID(e.EntryID), trigVec.tag, len(trigVec.vec), trigVec.vec, now); err != nil {
			return Entry{}, err
		}
	}
	return e, nil
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

const entryColumns = `entry_id, file, line_no, subject, category, attr_key, content, status,
	observed_at, superseded_by, importance, triggers, project_keys, origin_class, session_kind,
	source_ids, content_sha256, confidence, shareable, valid_from, valid_to, asserted,
	recall_count, last_recalled_at, updated_at,
	visibility, lifecycle, recheck_at, source_peer_id, bundle_id`

func scanEntry(rows interface{ Scan(...any) error }) (Entry, error) {
	var e Entry
	var triggers, projects, sources string
	var shareable, asserted int
	var vis string
	if err := rows.Scan(&e.EntryID, &e.File, &e.LineNo, &e.Subject, &e.Category, &e.AttrKey, &e.Content, &e.Status,
		&e.ObservedAt, &e.SupersededBy, &e.Importance, &triggers, &projects, &e.OriginClass, &e.SessionKind,
		&sources, &e.ContentSHA256, &e.Confidence, &shareable, &e.ValidFrom, &e.ValidTo, &asserted,
		&e.RecallCount, &e.LastRecalledAt, &e.UpdatedAt,
		&vis, &e.Lifecycle, &e.RecheckAt, &e.SourcePeerID, &e.BundleID); err != nil {
		return Entry{}, err
	}
	e.Triggers = decodeStringList(triggers)
	e.ProjectKeys = decodeStringList(projects)
	e.SourceIDs = decodeStringList(sources)
	e.Shareable = shareable != 0
	e.Asserted = asserted != 0
	e.Visibility = NormalizeVisibility(Visibility(vis))
	if e.Lifecycle == "" {
		e.Lifecycle = LifecycleDurable
	}
	return e, nil
}

func decodeStringList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

// ListEntries returns curated entries matching the filter, most important and
// most recently updated first.
func (s *LongTermStore) ListEntries(ctx context.Context, f EntryFilter) ([]Entry, error) {
	status := f.Status
	if status == "" {
		status = EntryStatusActive
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 200
	}
	query := `SELECT ` + entryColumns + ` FROM memory_entries WHERE status = ?`
	args := []any{status}
	if len(f.Subjects) > 0 {
		query += ` AND subject IN (` + strings.TrimSuffix(strings.Repeat("?,", len(f.Subjects)), ",") + `)`
		for _, sub := range f.Subjects {
			args = append(args, sub)
		}
	}
	if f.ProjectKey != "" {
		query += ` AND project_keys LIKE ? ESCAPE '\'`
		args = append(args, `%"`+escapeLike(f.ProjectKey)+`"%`)
	}
	if f.Shareable != nil {
		v := 0
		if *f.Shareable {
			v = 1
		}
		query += ` AND shareable = ?`
		args = append(args, v)
	}
	if len(f.Visibility) == 0 {
		query += ` AND visibility != 'private'`
	} else {
		query += ` AND visibility IN (` + strings.TrimSuffix(strings.Repeat("?,", len(f.Visibility)), ",") + `)`
		for _, v := range f.Visibility {
			args = append(args, string(v))
		}
	}
	if f.Lifecycle != "" {
		query += ` AND lifecycle = ?`
		args = append(args, f.Lifecycle)
	}
	if f.BundleID != "" {
		query += ` AND bundle_id = ?`
		args = append(args, f.BundleID)
	}
	query += ` ORDER BY importance DESC, updated_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		e, serr := scanEntry(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// GetEntry fetches one curated entry by id, whatever its status.
func (s *LongTermStore) GetEntry(ctx context.Context, entryID string) (Entry, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+entryColumns+` FROM memory_entries WHERE entry_id = ?`, strings.TrimSpace(entryID))
	e, err := scanEntry(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Entry{}, sql.ErrNoRows
	}
	return e, err
}

// SetVisibility updates an entry's visibility tier without rewriting
// content_sha256 or FTS. Marking an entry private also purges its vector rows
// so private text never lingers in the semantic index.
func (s *LongTermStore) SetVisibility(ctx context.Context, entryID string, v Visibility) error {
	if !ValidVisibility(v) {
		return fmt.Errorf("memory: invalid visibility %q", v)
	}
	id := strings.TrimSpace(entryID)
	res, err := s.db.ExecContext(ctx,
		`UPDATE memory_entries SET visibility = ?, updated_at = ? WHERE entry_id = ?`,
		string(v), s.now().Unix(), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	if v == VisibilityPrivate {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ? OR doc_id = ?`, id, triggerVectorDocID(id))
	}
	return nil
}

// AppendEntryToVault writes one curated entry into the Vault file that owns its
// subject, then indexes it. An active line with the same (subject, key) is
// replaced in place; otherwise the line is appended.
func (s *LongTermStore) AppendEntryToVault(ctx context.Context, v *Vault, e Entry) (Entry, error) {
	return s.AppendEntryToVaultCAS(ctx, v, e, "")
}

// AppendEntryToVaultCAS is AppendEntryToVault with a content-hash guard: when
// expectedFileSHA256 is non-empty and the file changed underneath (an Obsidian
// edit, another writer), nothing is written to the live file and the entry is
// parked as a *.conflict-<ts>.md sibling instead.
func (s *LongTermStore) AppendEntryToVaultCAS(ctx context.Context, v *Vault, e Entry, expectedFileSHA256 string) (Entry, error) {
	if v == nil {
		return Entry{}, errors.New("memory: nil vault")
	}
	// The curated file is written by the primary brain alone. A replica
	// receives the file through Vault replication and indexes it; a local
	// write here would be overwritten by the next sync and could never win.
	if !s.isPrimary() {
		return Entry{}, ErrNotPrimaryBrain
	}
	if security.ClassifySensitivity(e.Content) == security.SensitivityS0 {
		return Entry{}, security.ErrS0Blocked
	}
	if !Promotable(OriginClass(e.OriginClass), SessionKind(e.SessionKind)) {
		return Entry{}, fmt.Errorf("memory: origin %q / session %q cannot be written to curated vault", e.OriginClass, e.SessionKind)
	}
	path, err := v.CuratedPath(e.Subject, e.Category)
	if err != nil {
		return Entry{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return Entry{}, err
	}
	if !isRealPathConfined(path, v.Root()) {
		return Entry{}, errors.New("memory: curated entry path escapes vault root")
	}
	if fi, lerr := os.Lstat(path); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return Entry{}, errors.New("memory: refusing symlink curated vault path")
	}
	// Precompute embeddings before acquiring the vault lock so lockRoot is
	// never held across HTTP embedding calls, then keep file write + DB upsert
	// serialized under the same lock against SyncEntriesFromVault.
	docVec, trigVec := s.precomputeEntryVectors(ctx, e)
	release, err := lockRoot(v.Root())
	if err != nil {
		return Entry{}, err
	}
	defer release()
	existing, rerr := os.ReadFile(path)
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return Entry{}, rerr
	}
	if expectedFileSHA256 != "" && rerr == nil && sha256Hex(existing) != expectedFileSHA256 {
		conflict := strings.TrimSuffix(path, ".md") + ".conflict-" + v.now().UTC().Format("20060102T150405Z") + ".md"
		_ = util.WriteFileAtomic(conflict, []byte(FormatEntryLine(e)+"\n"), 0o600)
		return Entry{}, ErrVaultConflict
	}

	body := string(existing)
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	if body == "" {
		lines = nil
	}
	rendered := FormatEntryLine(e)
	ln := 0
	if e.AttrKey != "" {
		for i, line := range lines {
			parsed, ok := ParseEntryLine(line)
			if !ok || parsed.Status != EntryStatusActive {
				continue
			}
			if parsed.Subject == e.Subject && parsed.AttrKey == e.AttrKey {
				lines[i] = rendered
				ln = i + 1
				break
			}
		}
	}
	if ln == 0 {
		lines = append(lines, rendered)
		ln = len(lines)
	}
	next := strings.Join(lines, "\n") + "\n"
	if err := util.WriteFileAtomic(path, []byte(next), 0o600); err != nil {
		return Entry{}, err
	}

	if rel, rerr := filepath.Rel(v.Root(), path); rerr == nil {
		e.File = filepath.ToSlash(rel)
	}
	e.LineNo = ln
	return s.upsertEntryWithVecs(ctx, e, docVec, trigVec)
}

// SyncEntriesFromVault re-indexes the curated files. A line whose hash differs
// from the indexed row is upserted; an indexed active entry whose line no
// longer exists in any file is retired (superseded), never silently dropped.
func (s *LongTermStore) SyncEntriesFromVault(ctx context.Context, v *Vault) (int, error) {
	if v == nil {
		return 0, errors.New("memory: nil vault")
	}
	if err := v.EnsureScaffold(); err != nil {
		return 0, err
	}
	release, err := lockRoot(v.Root())
	if err != nil {
		return 0, err
	}
	defer release()
	files, err := v.CuratedFiles()
	if err != nil {
		return 0, err
	}
	changed := 0
	seen := map[string]bool{}
	for _, rel := range files {
		raw, rerr := os.ReadFile(filepath.Join(v.Root(), filepath.FromSlash(rel)))
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				continue
			}
			return changed, rerr
		}
		for i, line := range strings.Split(string(raw), "\n") {
			parsed, ok := ParseEntryLine(line)
			// A line without a subject annotation is free-form prose, not a
			// curated entry: it is neither indexed nor allowed to retire one.
			if !ok || parsed.Status != EntryStatusActive || parsed.Subject == "" {
				continue
			}
			parsed.File = rel
			parsed.LineNo = i + 1
			hash := entryLineHash(parsed)
			existing, ferr := s.findActiveForLine(ctx, parsed, hash)
			if ferr != nil {
				return changed, ferr
			}
			if existing != nil {
				seen[existing.EntryID] = true
				continue
			}
			stored, uerr := s.UpsertEntry(ctx, parsed)
			if uerr != nil {
				if errors.Is(uerr, security.ErrS0Blocked) || strings.Contains(uerr.Error(), "memory: invalid") || strings.Contains(uerr.Error(), "must not be empty") {
					log.Printf("memory: skipping malformed or blocked vault line %s:%d: %v", rel, i+1, uerr)
					continue
				}
				return changed, uerr
			}
			seen[stored.EntryID] = true
			changed++
		}
	}
	const retirePageSize = 500
	var retireIDs []string
	lastID := ""
	for {
		rows, qerr := s.db.QueryContext(ctx,
			`SELECT entry_id, file FROM memory_entries WHERE status = 'active' AND entry_id > ? ORDER BY entry_id ASC LIMIT ?`,
			lastID, retirePageSize)
		if qerr != nil {
			return changed, qerr
		}
		batch := 0
		for rows.Next() {
			batch++
			var id, file string
			if err := rows.Scan(&id, &file); err != nil {
				_ = rows.Close()
				return changed, err
			}
			lastID = id
			if !seen[id] && strings.TrimSpace(file) != "" {
				retireIDs = append(retireIDs, id)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return changed, err
		}
		_ = rows.Close()
		if batch < retirePageSize {
			break
		}
	}
	if len(retireIDs) > 0 {
		now := s.now().Unix()
		tx, terr := s.db.BeginTx(ctx, nil)
		if terr != nil {
			return changed, terr
		}
		defer tx.Rollback()
		for _, id := range retireIDs {
			if _, err := tx.ExecContext(ctx,
				`UPDATE memory_entries SET status = 'superseded', valid_to = ?, updated_at = ? WHERE entry_id = ?`,
				now, now, id); err != nil {
				return changed, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, id); err != nil {
				return changed, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, id); err != nil {
				return changed, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, triggerVectorDocID(id)); err != nil {
				return changed, err
			}
		}
		if err := tx.Commit(); err != nil {
			return changed, err
		}
		changed += len(retireIDs)
	}
	return changed, nil
}

// RemoveEntryFromVault removes a retired, revoked, or deleted entry's line from
// its backing Vault file so subsequent SyncEntriesFromVault runs never
// resurrect it. Best-effort when vault is nil or entry has no backing file.
func RemoveEntryFromVault(v *Vault, e Entry) {
	if v == nil || strings.TrimSpace(e.File) == "" {
		return
	}
	removeEntryLines(v, []Entry{e})
}

func confinedVaultPath(v *Vault, rel string) (string, error) {
	root := filepath.Clean(v.Root())
	path := filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))
	if !isRealPathConfined(path, root) {
		return "", errors.New("memory: curated entry path escapes vault root")
	}
	return path, nil
}

// ReplaceEntryLineInVault rewrites an existing curated entry line in place,
// matching against prev (so keyless entries whose content changed still match)
// and enforcing path confinement inside the Vault root.
func ReplaceEntryLineInVault(v *Vault, prev, next Entry) error {
	if v == nil || strings.TrimSpace(prev.File) == "" {
		return nil
	}
	release, err := lockRoot(v.Root())
	if err != nil {
		return err
	}
	defer release()
	path, err := confinedVaultPath(v, prev.File)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	rendered := FormatEntryLine(next)
	replaced := false
	for i, line := range lines {
		parsed, ok := ParseEntryLine(line)
		if !ok {
			continue
		}
		if (prev.AttrKey != "" && parsed.Subject == prev.Subject && parsed.AttrKey == prev.AttrKey) ||
			(parsed.Subject == prev.Subject && parsed.Content == prev.Content) {
			lines[i] = rendered
			replaced = true
			break
		}
	}
	if !replaced {
		return nil
	}
	return util.WriteFileAtomic(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// UpdateEntryLineInVault rewrites an existing curated entry line in place when
// metadata (such as status, lifecycle, or recheck_at) changes in SQLite,
// preventing Vault sync from overwriting the updated state.
func UpdateEntryLineInVault(v *Vault, e Entry) error {
	if v == nil || strings.TrimSpace(e.File) == "" {
		return nil
	}
	release, err := lockRoot(v.Root())
	if err != nil {
		return err
	}
	defer release()
	path, err := confinedVaultPath(v, e.File)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	rendered := FormatEntryLine(e)
	replaced := false
	for i, line := range lines {
		parsed, ok := ParseEntryLine(line)
		if !ok {
			continue
		}
		if (e.AttrKey != "" && parsed.Subject == e.Subject && parsed.AttrKey == e.AttrKey) ||
			(parsed.Subject == e.Subject && parsed.Content == e.Content) {
			lines[i] = rendered
			replaced = true
			break
		}
	}
	if !replaced {
		return nil
	}
	return util.WriteFileAtomic(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// RestoreEntryToVault ensures a restored curated entry is present in its
// backing Vault file: updating in place when a matching line still exists, or
// appending the formatted entry line if a prior cancel removed it.
func RestoreEntryToVault(v *Vault, e Entry) error {
	if v == nil || strings.TrimSpace(e.File) == "" {
		return nil
	}
	release, err := lockRoot(v.Root())
	if err != nil {
		return err
	}
	defer release()
	path, err := confinedVaultPath(v, e.File)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return util.WriteFileAtomic(path, []byte(FormatEntryLine(e)+"\n"), 0o600)
	}
	trimmed := strings.TrimRight(string(raw), "\n")
	var lines []string
	if trimmed != "" {
		lines = strings.Split(trimmed, "\n")
	}
	rendered := FormatEntryLine(e)
	for i, line := range lines {
		parsed, ok := ParseEntryLine(line)
		if !ok {
			continue
		}
		if (e.AttrKey != "" && parsed.Subject == e.Subject && parsed.AttrKey == e.AttrKey) ||
			(parsed.Subject == e.Subject && parsed.Content == e.Content) {
			lines[i] = rendered
			return util.WriteFileAtomic(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
		}
	}
	lines = append(lines, rendered)
	return util.WriteFileAtomic(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// DeleteEntry removes one curated entry from the index for good: the row, its
// FTS tokens and both of its vectors. The curated file is the authority for
// what exists, so this is the index side of a line the caller already took out
// (or replaced) in the Vault.
func (s *LongTermStore) DeleteEntry(ctx context.Context, entryID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_entries WHERE entry_id = ?`, entryID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, entryID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM memory_vectors WHERE doc_id IN (?, ?)`, entryID, triggerVectorDocID(entryID)); err != nil {
		return err
	}
	return tx.Commit()
}

// entryLineKnown reports whether a curated line needs no migration: either it
// was indexed before (whatever became of it since — a line the user retired
// must not come back), or its key already carries a different active value,
// which is the newer one and must not be overwritten by an older file.
func (s *LongTermStore) entryLineKnown(ctx context.Context, e Entry) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memory_entries WHERE subject = ? AND attr_key = ? AND (content_sha256 = ? OR status = 'active')`,
		e.Subject, e.AttrKey, entryLineHash(e)).Scan(&n)
	return n > 0, err
}

// findActiveForLine returns the indexed active entry that already represents
// this file line: same key and same line hash, or for a keyless line the same
// file and hash.
func (s *LongTermStore) findActiveForLine(ctx context.Context, parsed Entry, hash string) (*Entry, error) {
	var row *sql.Row
	if parsed.AttrKey != "" {
		row = s.db.QueryRowContext(ctx,
			`SELECT `+entryColumns+` FROM memory_entries WHERE subject = ? AND attr_key = ? AND status = 'active' AND content_sha256 = ? LIMIT 1`,
			parsed.Subject, parsed.AttrKey, hash)
	} else {
		row = s.db.QueryRowContext(ctx,
			`SELECT `+entryColumns+` FROM memory_entries WHERE file = ? AND status = 'active' AND content_sha256 = ? LIMIT 1`,
			parsed.File, hash)
	}
	e, err := scanEntry(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// ftsRebuildKey marks that the lexical index was rebuilt after the V92
// migration dropped memory_fts to add the kind column.
const ftsRebuildKey = "fts_rebuilt_v92"

// EnsureFTSIndex rebuilds the lexical index once on a database that migrated
// to V92 with rows in it. The migration drops memory_fts because FTS5 cannot
// add a column, and nothing else repopulates what was indexed before the
// drop: without this call the lexical recall of those facts, episodes and
// events is gone without a trace. The second call is a no-op.
func (s *LongTermStore) EnsureFTSIndex(ctx context.Context) (int, error) {
	var done string
	if err := s.db.QueryRowContext(ctx, `SELECT meta_value FROM memory_meta WHERE meta_key = ?`, ftsRebuildKey).Scan(&done); err == nil && done != "" {
		return 0, nil
	}
	n, err := s.RebuildFTS(ctx)
	if err != nil {
		return n, err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO memory_meta(meta_key, meta_value, updated_at) VALUES(?, '1', ?)
		 ON CONFLICT(meta_key) DO UPDATE SET meta_value = excluded.meta_value, updated_at = excluded.updated_at`,
		ftsRebuildKey, s.now().Unix())
	return n, err
}

// RebuildFTS repopulates memory_fts from the active entries, the legacy
// time-aware facts, the episodes and the events. The V92 migration drops the
// index to add the kind column; this is what fills it again.
func (s *LongTermStore) RebuildFTS(ctx context.Context) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts`); err != nil {
		return 0, err
	}
	count := 0
	insert := func(docID, kind, scope, tokens string) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memory_fts(doc_id, kind, scope, tokens) VALUES(?, ?, ?, ?)`,
			docID, kind, scope, PreTokenizeFTS(tokens)); err != nil {
			return err
		}
		count++
		return nil
	}

	rows, err := tx.QueryContext(ctx, `SELECT entry_id, subject, attr_key, content FROM memory_entries WHERE status = 'active'`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id, subject, key, content string
		if err := rows.Scan(&id, &subject, &key, &content); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if err := insert(id, "entry", subject, key+" "+content); err != nil {
			_ = rows.Close()
			return 0, err
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	rows, err = tx.QueryContext(ctx, `SELECT fact_id, scope, attr_key, content FROM memory_facts WHERE valid_to = 0`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id, scope, key, content string
		if err := rows.Scan(&id, &scope, &key, &content); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if err := insert(id, "fact", scope, key+" "+content); err != nil {
			_ = rows.Close()
			return 0, err
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	rows, err = tx.QueryContext(ctx, `SELECT episode_id, summary FROM memory_episodes`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id, summary string
		if err := rows.Scan(&id, &summary); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if err := insert(id, "episode", "episode", summary); err != nil {
			_ = rows.Close()
			return 0, err
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	// Events are indexed when they are appended; the ones that predate the
	// drop are indexed here. A tombstoned event has no payload to index.
	rows, err = tx.QueryContext(ctx, `SELECT event_id, scope, payload_json FROM memory_events WHERE deleted_at = 0`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id, scope, payload string
		if err := rows.Scan(&id, &scope, &payload); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if err := insert(id, "event", scope, payload); err != nil {
			_ = rows.Close()
			return 0, err
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}
