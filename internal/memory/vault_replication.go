// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Xustalis/OpenPanda/internal/security"
)

const (
	// MaxVaultSyncFileBytes bounds any single replicated vault text note so a
	// huge file never blows through P2P transit frame limits or local RAM.
	MaxVaultSyncFileBytes = 512 * 1024
	// DefaultVaultSyncBatchBytes leaves generous headroom below P2P transitMaxInner (2 MiB).
	DefaultVaultSyncBatchBytes = 480 * 1024
	// DefaultVaultSyncBatchFiles caps files shipped in one replication page.
	DefaultVaultSyncBatchFiles = 48
	// mountPrefix namespaces opt-in replicated external Obsidian vault mounts.
	mountPrefix = "@mount/"
)

// VaultFileStamp is the lightweight change-detection descriptor for one vault file.
type VaultFileStamp struct {
	RelPath string `json:"rel_path"`
	SHA256  string `json:"sha256"`
	ModTime int64  `json:"mod_time"`
	Size    int64  `json:"size"`
}

// VaultFilePayload carries one changed text file across subnets.
type VaultFilePayload struct {
	RelPath string `json:"rel_path"`
	SHA256  string `json:"sha256"`
	ModTime int64  `json:"mod_time"`
	Content string `json:"content"`
}

// isSyncableVaultExt restricts vault replication to human-readable text/note formats.
func isSyncableVaultExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".md", ".txt", ".json", ".yaml", ".yml":
		return true
	default:
		return false
	}
}

// validateVaultRelPath enforces strict path safety on any replicated relative path.
func validateVaultRelPath(rel string) (string, error) {
	rel = strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	if rel == "" || strings.ContainsRune(rel, 0) {
		return "", fmt.Errorf("memory/vault_sync: empty or invalid rel_path")
	}
	if strings.HasPrefix(rel, "/") || strings.Contains(rel, ":") {
		return "", fmt.Errorf("memory/vault_sync: absolute path not allowed: %q", rel)
	}
	clean := filepath.ToSlash(filepath.Clean(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("memory/vault_sync: path traversal refused: %q", rel)
	}
	parts := strings.Split(clean, "/")
	for i, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("memory/vault_sync: invalid path segment in %q", rel)
		}
		if i == 0 && seg == "@mount" {
			if len(parts) < 3 {
				return "", fmt.Errorf("memory/vault_sync: incomplete mount path %q", rel)
			}
			continue
		}
		if strings.HasPrefix(seg, ".") {
			return "", fmt.Errorf("memory/vault_sync: hidden path segment refused: %q", rel)
		}
	}
	base := parts[len(parts)-1]
	if strings.Contains(base, ".conflict-") || strings.HasSuffix(base, ".tmp") {
		return "", fmt.Errorf("memory/vault_sync: conflict/temp file not syncable: %q", rel)
	}
	if !isSyncableVaultExt(base) {
		return "", fmt.Errorf("memory/vault_sync: unsupported extension: %q", rel)
	}
	return clean, nil
}

// ScanVaultManifest walks the Open Vault root (plus any opt-in read_write + sync
// external mounts) and returns a deterministic folded SHA-256 digest alongside
// each file's content hash. S0 secrets, symlinks, hidden directories, and
// conflict copies are strictly excluded.
func ScanVaultManifest(vaultRoot string, mounts []VaultMount) (string, map[string]VaultFileStamp, error) {
	stamps := make(map[string]VaultFileStamp)

	scanTree := func(root, prefix string) error {
		root = strings.TrimSpace(root)
		if root == "" {
			return nil
		}
		info, err := os.Stat(root)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if !info.IsDir() {
			return nil
		}
		return filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			name := d.Name()
			if d.IsDir() {
				if path != root && (strings.HasPrefix(name, ".") || name == "node_modules" || strings.EqualFold(name, "journal")) {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasPrefix(name, ".") || strings.Contains(name, ".conflict-") || strings.HasSuffix(name, ".tmp") {
				return nil
			}
			if !isSyncableVaultExt(name) {
				return nil
			}
			fi, err := os.Lstat(path)
			if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
				return nil
			}
			if fi.Size() <= 0 || fi.Size() > MaxVaultSyncFileBytes {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil || !utf8.Valid(raw) {
				return nil
			}
			if security.ClassifySensitivity(string(raw)) == security.SensitivityS0 {
				return nil // hard boundary: S0 secrets never leave the device
			}
			sanitized, okSync := sanitizeVaultContentForSync(string(raw))
			if !okSync {
				return nil // hard boundary: private notes never leave the device
			}
			sanBytes := []byte(sanitized)
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return nil
			}
			key := filepath.ToSlash(rel)
			if prefix != "" {
				key = prefix + key
			}
			if _, verr := validateVaultRelPath(key); verr != nil {
				return nil
			}
			stamps[key] = VaultFileStamp{
				RelPath: key,
				SHA256:  sha256Hex(sanBytes),
				ModTime: fi.ModTime().UTC().Unix(),
				Size:    int64(len(sanBytes)),
			}
			return nil
		})
	}

	if err := scanTree(vaultRoot, ""); err != nil {
		return "", nil, err
	}
	for _, m := range mounts {
		if !m.Sync || strings.ToLower(strings.TrimSpace(m.Mode)) != "read_write" {
			continue
		}
		label := sanitizeMountLabel(m.Label, m.Path)
		if label == "" {
			continue
		}
		if err := scanTree(m.Path, mountPrefix+label+"/"); err != nil {
			return "", nil, err
		}
	}
	return FoldVaultDigest(stamps), stamps, nil
}

// hasPrivateAnnotation catches private visibility annotations even on lines
// that omit a subject annotation (so ParseEntryLine declines them).
func hasPrivateAnnotation(line string) bool {
	if parsed, ok := ParseEntryLine(line); ok && parsed.Visibility == VisibilityPrivate {
		return true
	}
	for _, comment := range htmlComments(line) {
		var current string
		var value []string
		flush := func() bool {
			if current == "visibility" && strings.EqualFold(strings.TrimSpace(strings.Join(value, " ")), string(VisibilityPrivate)) {
				return true
			}
			return false
		}
		for _, tok := range strings.Fields(comment) {
			name, rest, found := strings.Cut(tok, ":")
			if found && annotationKeys[name] {
				if flush() {
					return true
				}
				current, value = name, []string{rest}
				continue
			}
			if current != "" {
				value = append(value, tok)
			}
		}
		if flush() {
			return true
		}
	}
	return false
}

// isPrivateVaultContent reports whether a Vault file declares private
// visibility via YAML frontmatter (`visibility: private`) or inline entry
// annotations (`visibility:private` / `visibility: private`).
func isPrivateVaultContent(content string) bool {
	if strings.TrimSpace(content) == "" {
		return false
	}
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)
		if lower == "visibility: private" || lower == "visibility:private" {
			return true
		}
		if hasPrivateAnnotation(line) {
			return true
		}
	}
	return false
}

// sanitizeVaultContentForSync prepares a Vault file for cross-node replication:
//   - Files with file-level `visibility: private` frontmatter/directive are
//     excluded in full (returns "", false).
//   - In shared curated files (such as profile/USER.md), individual lines
//     marked `visibility:private` are stripped while non-private lines continue
//     replicating. If stripping leaves no meaningful content, returns "", false.
func sanitizeVaultContentForSync(content string) (string, bool) {
	if strings.TrimSpace(content) == "" {
		return "", false
	}
	lines := strings.Split(content, "\n")
	kept := make([]string, 0, len(lines))
	strippedAny := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)
		if lower == "visibility: private" || lower == "visibility:private" {
			return "", false
		}
		if hasPrivateAnnotation(line) {
			strippedAny = true
			continue
		}
		kept = append(kept, line)
	}
	if !strippedAny {
		return content, true
	}
	hasMeaningful := false
	for _, line := range kept {
		t := strings.TrimSpace(line)
		if t != "" && !strings.HasPrefix(t, "#") && t != "---" {
			hasMeaningful = true
			break
		}
	}
	if !hasMeaningful {
		return "", false
	}
	out := strings.Join(kept, "\n")
	if strings.HasSuffix(content, "\n") && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out, true
}

func sanitizeMountLabel(label, path string) string {
	s := strings.TrimSpace(label)
	if s == "" {
		s = filepath.Base(strings.TrimSpace(path))
	}
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "\\", "_")
	s = strings.TrimLeft(s, ".")
	if s == "" || s == "." || s == ".." {
		return ""
	}
	return s
}

// FoldVaultDigest folds a vault stamp map into a single deterministic SHA-256 hex digest.
func FoldVaultDigest(stamps map[string]VaultFileStamp) string {
	if len(stamps) == 0 {
		return ""
	}
	keys := make([]string, 0, len(stamps))
	for k := range stamps {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{':'})
		_, _ = h.Write([]byte(stamps[k].SHA256))
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// resolveVaultSyncTarget maps a validated rel_path to an absolute path under either
// vaultRoot or an explicitly matching read_write+sync external VaultMount.
func resolveVaultSyncTarget(vaultRoot string, mounts []VaultMount, rel string) (absPath, confinedRoot string, ok bool) {
	clean, err := validateVaultRelPath(rel)
	if err != nil {
		return "", "", false
	}
	if strings.HasPrefix(clean, mountPrefix) {
		rest := strings.TrimPrefix(clean, mountPrefix)
		label, subRel, hasSlash := strings.Cut(rest, "/")
		if !hasSlash || label == "" || subRel == "" {
			return "", "", false
		}
		for _, m := range mounts {
			if !m.Sync || strings.ToLower(strings.TrimSpace(m.Mode)) != "read_write" {
				continue
			}
			if strings.EqualFold(sanitizeMountLabel(m.Label, m.Path), label) {
				root := filepath.Clean(m.Path)
				target := filepath.Join(root, filepath.FromSlash(subRel))
				if isPathConfined(target, root) {
					return target, root, true
				}
			}
		}
		return "", "", false
	}
	if strings.TrimSpace(vaultRoot) == "" {
		return "", "", false
	}
	root := filepath.Clean(vaultRoot)
	target := filepath.Join(root, filepath.FromSlash(clean))
	if !isPathConfined(target, root) {
		return "", "", false
	}
	return target, root, true
}

func isPathConfined(target, root string) bool {
	absTarget, err1 := filepath.Abs(filepath.Clean(target))
	absRoot, err2 := filepath.Abs(filepath.Clean(root))
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveRealPathWithAncestors resolves p through symlinks by walking up to
// the deepest existing ancestor for paths that do not exist yet. A dangling
// symlink anywhere along the path is refused so writes cannot escape root.
func resolveRealPathWithAncestors(p string) (string, error) {
	abs, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	cur := abs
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
		if fi, lerr := os.Lstat(cur); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("memory: refusing dangling symlink %q", cur)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isRealPathConfined(target, root string) bool {
	if !isPathConfined(target, root) {
		return false
	}
	realRoot, err := resolveRealPathWithAncestors(root)
	if err != nil {
		return false
	}
	realTarget, err := resolveRealPathWithAncestors(target)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// DiffVaultFiles selects vault files that are missing or differ from peerStamps,
// paged strictly after afterPath and bounded by maxFiles / maxBytes.
func DiffVaultFiles(vaultRoot string, mounts []VaultMount, peerStamps map[string]string, afterPath string, maxFiles, maxBytes int) (digest string, files []VaultFilePayload, nextCursor string, hasMore bool, err error) {
	if maxFiles <= 0 {
		maxFiles = DefaultVaultSyncBatchFiles
	}
	if maxBytes <= 0 {
		maxBytes = DefaultVaultSyncBatchBytes
	}
	digest, stamps, err := ScanVaultManifest(vaultRoot, mounts)
	if err != nil {
		return "", nil, "", false, err
	}
	keys := make([]string, 0, len(stamps))
	for k, st := range stamps {
		if afterPath != "" && k <= afterPath {
			continue
		}
		if peerStamps != nil && peerStamps[k] == st.SHA256 {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	totalBytes := 0
	for _, k := range keys {
		target, _, ok := resolveVaultSyncTarget(vaultRoot, mounts, k)
		if !ok {
			continue
		}
		raw, rerr := os.ReadFile(target)
		if rerr != nil || !utf8.Valid(raw) || len(raw) > MaxVaultSyncFileBytes {
			continue
		}
		text := string(raw)
		if security.ClassifySensitivity(text) == security.SensitivityS0 {
			continue
		}
		sanitized, okSync := sanitizeVaultContentForSync(text)
		if !okSync {
			continue
		}
		sanBytes := []byte(sanitized)
		if len(files) >= maxFiles || (len(files) > 0 && totalBytes+len(sanBytes) > maxBytes) {
			hasMore = true
			break
		}
		st := stamps[k]
		files = append(files, VaultFilePayload{
			RelPath: k,
			SHA256:  sha256Hex(sanBytes),
			ModTime: st.ModTime,
			Content: sanitized,
		})
		totalBytes += len(sanBytes)
		nextCursor = k
	}
	return digest, files, nextCursor, hasMore, nil
}

// conflictCopyExists reports whether a conflict sibling of target already
// holds this exact content.
func conflictCopyExists(target, hash string) bool {
	dir := filepath.Dir(target)
	ext := filepath.Ext(target)
	prefix := strings.TrimSuffix(filepath.Base(target), ext) + ".conflict-sync-"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ext) {
			continue
		}
		if raw, rerr := os.ReadFile(filepath.Join(dir, name)); rerr == nil && sha256Hex(raw) == hash {
			return true
		}
	}
	return false
}

// ApplyVaultFilesCAS applies replicated vault files and deletions using SHA-256
// baseline tracking in vault_sync_state:
//   - Clean fast-forward updates overwrite atomically.
//   - Concurrent local human edits (e.g. via Obsidian) are NEVER overwritten;
//     the incoming remote copy is preserved as *.conflict-sync-<ts>.<ext>.
//   - S0 secrets and path-escape payloads are hard-rejected.
func ApplyVaultFilesCAS(
	ctx context.Context,
	db *sql.DB,
	vaultRoot string,
	mounts []VaultMount,
	epoch int64,
	files []VaultFilePayload,
	deletedRelPaths []string,
	now time.Time,
) (applied int, conflicts []string, deleted int, err error) {
	if now.IsZero() {
		now = time.Now()
	}
	nowUnix := now.UTC().Unix()
	if strings.TrimSpace(vaultRoot) != "" {
		_ = NewVault(vaultRoot).EnsureScaffold()
	}
	readSyncedHash := func(rel string) string {
		if db == nil {
			return ""
		}
		var h string
		_ = db.QueryRowContext(ctx, `SELECT synced_sha256 FROM vault_sync_state WHERE rel_path = ?`, rel).Scan(&h)
		return strings.TrimSpace(h)
	}
	writeSyncedHash := func(rel, hash string) {
		if db == nil {
			return
		}
		_, _ = db.ExecContext(ctx,
			`INSERT INTO vault_sync_state(rel_path, synced_sha256, synced_epoch, updated_at)
			 VALUES(?, ?, ?, ?)
			 ON CONFLICT(rel_path) DO UPDATE SET synced_sha256 = excluded.synced_sha256, synced_epoch = excluded.synced_epoch, updated_at = excluded.updated_at`,
			rel, hash, epoch, nowUnix,
		)
	}

	for _, f := range files {
		cleanRel, verr := validateVaultRelPath(f.RelPath)
		if verr != nil {
			continue
		}
		if len(f.Content) > MaxVaultSyncFileBytes || !utf8.ValidString(f.Content) {
			continue
		}
		if security.ClassifySensitivity(f.Content) == security.SensitivityS0 {
			continue // defense-in-depth: never persist S0 secrets
		}
		computed := sha256Hex([]byte(f.Content))
		if f.SHA256 != "" && f.SHA256 != computed {
			continue // tampered or corrupted wire payload
		}
		target, _, ok := resolveVaultSyncTarget(vaultRoot, mounts, cleanRel)
		if !ok {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return applied, conflicts, deleted, err
		}
		// Refuse writing through a symlink.
		if fi, lerr := os.Lstat(target); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			continue
		}

		existing, rerr := os.ReadFile(target)
		if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return applied, conflicts, deleted, rerr
		}
		if rerr == nil {
			localHash := sha256Hex(existing)
			if localHash == computed {
				writeSyncedHash(cleanRel, computed)
				continue
			}
			baseline := readSyncedHash(cleanRel)
			// If local file already existed with non-default human edits and does not
			// match the last synced baseline, preserve user's file and save conflict copy.
			// This holds on a replica too: its curated tier is read-only for the
			// assistant, not for the person who edits the files by hand.
			isStarterDefault := baseline == "" && isDefaultScaffoldProfile(cleanRel, string(existing))
			if !isStarterDefault && baseline != localHash {
				conflicts = append(conflicts, cleanRel)
				// The sync repeats until the conflict is resolved; the same
				// remote version must not leave a new copy each time.
				if !conflictCopyExists(target, computed) {
					ts := now.UTC().Format("20060102T150405Z")
					ext := filepath.Ext(target)
					base := strings.TrimSuffix(target, ext)
					conflictPath := fmt.Sprintf("%s.conflict-sync-%s%s", base, ts, ext)
					_ = os.WriteFile(conflictPath, []byte(f.Content), 0o600)
				}
				continue
			}
		}

		tmp := target + ".tmp"
		if werr := os.WriteFile(tmp, []byte(f.Content), 0o600); werr != nil {
			return applied, conflicts, deleted, werr
		}
		if rerr := os.Rename(tmp, target); rerr != nil {
			_ = os.Remove(tmp)
			return applied, conflicts, deleted, rerr
		}
		writeSyncedHash(cleanRel, computed)
		applied++
	}

	for _, rel := range deletedRelPaths {
		cleanRel, verr := validateVaultRelPath(rel)
		if verr != nil {
			continue
		}
		target, _, ok := resolveVaultSyncTarget(vaultRoot, mounts, cleanRel)
		if !ok {
			continue
		}
		existing, rerr := os.ReadFile(target)
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) && db != nil {
				_, _ = db.ExecContext(ctx, `DELETE FROM vault_sync_state WHERE rel_path = ?`, cleanRel)
			}
			continue
		}
		baseline := readSyncedHash(cleanRel)
		if baseline != "" && sha256Hex(existing) != baseline {
			// User modified this file locally after last sync; never delete human edits.
			continue
		}
		if os.Remove(target) == nil {
			deleted++
			if db != nil {
				_, _ = db.ExecContext(ctx, `DELETE FROM vault_sync_state WHERE rel_path = ?`, cleanRel)
			}
		}
	}

	return applied, conflicts, deleted, nil
}

// isDefaultScaffoldProfile reports whether an un-synced file on a brand-new
// replica still contains only the stock empty starter scaffold from
// EnsureScaffold, so initial replication from the primary can cleanly
// fast-forward it without a false conflict.
func isDefaultScaffoldProfile(relPath, content string) bool {
	stock, ok := scaffoldDefaults()[relPath]
	return ok && content == stock
}

// RecordVaultDeletionTombstone persists a vault file deletion tombstone so
// replicas propagate clean removals across subnets.
func RecordVaultDeletionTombstone(ctx context.Context, db *sql.DB, vaultRoot, absPath string, nowUnix int64) {
	if db == nil || strings.TrimSpace(vaultRoot) == "" || strings.TrimSpace(absPath) == "" {
		return
	}
	rel, err := filepath.Rel(filepath.Clean(vaultRoot), filepath.Clean(absPath))
	if err != nil {
		return
	}
	clean, err := validateVaultRelPath(filepath.ToSlash(rel))
	if err != nil {
		return
	}
	if nowUnix <= 0 {
		nowUnix = time.Now().UTC().Unix()
	}
	_, _ = db.ExecContext(ctx,
		`INSERT INTO memory_sync_tombstones(kind, item_id, deleted_at) VALUES('vault_file', ?, ?)
		 ON CONFLICT(kind, item_id) DO UPDATE SET deleted_at = excluded.deleted_at`,
		clean, nowUnix,
	)
}
