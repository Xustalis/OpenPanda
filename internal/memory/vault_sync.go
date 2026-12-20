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
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// ErrMountReadOnly is returned when attempting to write back to a read_only vault mount.
var ErrMountReadOnly = errors.New("memory/vault_sync: mount is read_only")

// VaultMount configures one mounted external Obsidian or Markdown directory.
type VaultMount struct {
	Path  string
	Mode  string // "read_only" (default) | "read_write"
	Label string
	Sync  bool // opt-in cross-device replication for matching read_write mount labels
}

// VaultNoteChange describes one newly discovered or edited Markdown note in a mount.
type VaultNoteChange struct {
	MountLabel string   `json:"mount_label"`
	RelPath    string   `json:"rel_path"`
	AbsPath    string   `json:"abs_path"`
	Title      string   `json:"title"`
	Tags       []string `json:"tags,omitempty"`
	WikiLinks  []string `json:"wiki_links,omitempty"`
	SHA256     string   `json:"sha256"`
	Excerpt    string   `json:"excerpt"`
}

var (
	wikiLinkRe = regexp.MustCompile(`\[\[([^\]|#]+)(?:#[^\]|]+)?(?:\|[^\]]+)?\]\]`)
	hashTagRe  = regexp.MustCompile(`(?:^|\s)#([A-Za-z0-9_\-\p{Han}]{2,32})`)
)

type vaultFileMeta struct {
	mtime int64
	size  int64
	hash  string
}

// VaultSyncer incrementally indexes mounted external Obsidian vaults into
// LongTermStore (FTS5 + optional int8 vectors) using mtime+sha256 change
// detection and provides conflict-safe CAS writeback for read_write mounts.
type VaultSyncer struct {
	db     *sql.DB
	store  *LongTermStore
	mounts []VaultMount
	now    func() time.Time

	mu     sync.Mutex
	hashes map[string]string        // absPath -> last indexed sha256
	metas  map[string]vaultFileMeta // absPath -> last mtime+size+sha256
}

func NewVaultSyncer(db *sql.DB, mounts []VaultMount) *VaultSyncer {
	norm := make([]VaultMount, 0, len(mounts))
	for _, m := range mounts {
		p := strings.TrimSpace(m.Path)
		if p == "" {
			continue
		}
		mode := strings.ToLower(strings.TrimSpace(m.Mode))
		if mode != "read_write" {
			mode = "read_only"
		}
		label := strings.TrimSpace(m.Label)
		if label == "" {
			label = filepath.Base(p)
		}
		norm = append(norm, VaultMount{Path: filepath.Clean(p), Mode: mode, Label: label})
	}
	return &VaultSyncer{
		db:     db,
		store:  NewLongTermStore(db),
		mounts: norm,
		now:    time.Now,
		hashes: make(map[string]string),
		metas:  make(map[string]vaultFileMeta),
	}
}

// SyncOnce scans all mounted vaults for changed Markdown files, skips S0
// secrets and Obsidian metadata directories, updates memory_episodes + FTS5,
// and returns the list of changed notes.
func (s *VaultSyncer) SyncOnce(ctx context.Context) ([]VaultNoteChange, error) {
	if s == nil || len(s.mounts) == 0 {
		return nil, nil
	}
	var changes []VaultNoteChange
	for _, m := range s.mounts {
		info, err := os.Stat(m.Path)
		if err != nil || !info.IsDir() {
			continue
		}
		err = filepath.WalkDir(m.Path, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			name := d.Name()
			if d.IsDir() {
				if strings.HasPrefix(name, ".") || name == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(strings.ToLower(name), ".md") || strings.Contains(name, ".conflict-") {
				return nil
			}
			fi, err := d.Info()
			if err != nil || fi.Size() == 0 || fi.Size() > 512*1024 {
				return nil
			}
			mtime := fi.ModTime().UnixNano()
			size := fi.Size()
			s.mu.Lock()
			if meta, ok := s.metas[path]; ok && meta.mtime == mtime && meta.size == size {
				s.mu.Unlock()
				return nil
			}
			s.mu.Unlock()

			raw, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			sum := sha256.Sum256(raw)
			hashHex := hex.EncodeToString(sum[:])

			s.mu.Lock()
			prev := s.hashes[path]
			s.metas[path] = vaultFileMeta{mtime: mtime, size: size, hash: hashHex}
			if prev == hashHex {
				s.mu.Unlock()
				return nil
			}
			s.hashes[path] = hashHex
			s.mu.Unlock()

			text := string(raw)
			if security.ClassifySensitivity(text) == security.SensitivityS0 {
				return nil // never index notes containing raw secrets
			}
			vis := VisibilityPersonalCircle
			if isPrivateVaultContent(text) {
				vis = VisibilityPrivate
			}
			rel, _ := filepath.Rel(m.Path, path)
			title, tags, links, excerpt := parseMarkdownMetadata(rel, text)
			change := VaultNoteChange{
				MountLabel: m.Label,
				RelPath:    filepath.ToSlash(rel),
				AbsPath:    path,
				Title:      title,
				Tags:       tags,
				WikiLinks:  links,
				SHA256:     hashHex,
				Excerpt:    excerpt,
			}
			changes = append(changes, change)

			if s.store != nil {
				summary := fmt.Sprintf("[Obsidian:%s/%s] %s", m.Label, change.RelPath, excerpt)
				if len(tags) > 0 {
					summary += " #" + strings.Join(tags, " #")
				}
				if len(links) > 0 {
					summary += " [[" + strings.Join(links, "]] [[") + "]]"
				}
				docID := "ep-vault-" + hashHex[:12]
				// Replace previous index entry (FTS + vectors) for same vault_path so indices stay clean.
				_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id IN (SELECT episode_id FROM memory_episodes WHERE granularity = 'vault_note' AND vault_path = ?)`, path)
				_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id IN (SELECT episode_id FROM memory_episodes WHERE granularity = 'vault_note' AND vault_path = ?)`, path)
				_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_episodes WHERE granularity = 'vault_note' AND vault_path = ?`, path)
				_, _ = s.store.RecordEpisode(ctx, Episode{
					EpisodeID:      docID,
					Granularity:    "vault_note",
					PeriodKey:      s.now().UTC().Format("2006-01-02"),
					VaultPath:      path,
					Summary:        summary,
					GeneratorModel: "vault_sync",
					Visibility:     vis,
					CreatedAt:      s.now().UTC().Unix(),
				})
			}
			return nil
		})
		if err != nil {
			return changes, err
		}
	}
	return changes, nil
}

// WriteNoteCAS writes content into a read_write mounted vault using SHA-256
// optimistic locking. If the on-disk file changed concurrently, the existing
// human note is untouched and the incoming content is written as *.conflict-<ts>.md.
func (s *VaultSyncer) WriteNoteCAS(mountLabel, relPath, expectedSHA256, content string) (VaultDoc, error) {
	if security.ClassifySensitivity(content) == security.SensitivityS0 {
		return VaultDoc{}, security.ErrS0Blocked
	}
	var mount *VaultMount
	for i := range s.mounts {
		if strings.EqualFold(s.mounts[i].Label, strings.TrimSpace(mountLabel)) {
			mount = &s.mounts[i]
			break
		}
	}
	if mount == nil {
		return VaultDoc{}, fmt.Errorf("memory/vault_sync: unknown mount %q", mountLabel)
	}
	if mount.Mode != "read_write" {
		return VaultDoc{}, fmt.Errorf("%w: %s", ErrMountReadOnly, mount.Label)
	}
	cleanRel := filepath.Clean(strings.TrimSpace(relPath))
	if cleanRel == "." || cleanRel == "" || strings.HasPrefix(cleanRel, "..") || filepath.IsAbs(cleanRel) {
		return VaultDoc{}, fmt.Errorf("memory/vault_sync: invalid relative path %q", relPath)
	}
	target := filepath.Join(mount.Path, cleanRel)
	if !strings.HasPrefix(target, mount.Path+string(os.PathSeparator)) {
		return VaultDoc{}, fmt.Errorf("memory/vault_sync: path escapes mount root")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return VaultDoc{}, err
	}
	existing, err := os.ReadFile(target)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return VaultDoc{}, err
	}
	curHash := sha256Hex(existing)
	if expectedSHA256 != "" && expectedSHA256 != curHash {
		ts := s.now().UTC().Format("20060102T150405Z")
		base := strings.TrimSuffix(target, ".md")
		conflictPath := fmt.Sprintf("%s.conflict-%s.md", base, ts)
		_ = os.WriteFile(conflictPath, []byte(content), 0o600)
		return VaultDoc{Name: filepath.Base(conflictPath), Path: conflictPath, SHA256: sha256Hex([]byte(content)), Content: content}, ErrVaultConflict
	}
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return VaultDoc{}, err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return VaultDoc{}, err
	}
	newHash := sha256Hex([]byte(content))
	s.mu.Lock()
	s.hashes[target] = newHash
	s.mu.Unlock()
	return VaultDoc{Name: filepath.Base(target), Path: target, SHA256: newHash, Content: content}, nil
}

func parseMarkdownMetadata(relPath, content string) (title string, tags []string, links []string, excerpt string) {
	title = strings.TrimSuffix(filepath.Base(relPath), filepath.Ext(relPath))
	body := content
	tagSet := make(map[string]bool)

	if strings.HasPrefix(content, "---\n") {
		if end := strings.Index(content[4:], "\n---"); end >= 0 {
			fm := content[4 : 4+end]
			body = strings.TrimSpace(content[4+end+4:])
			for _, line := range strings.Split(fm, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "title:") {
					if v := strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "title:")), `"'`); v != "" {
						title = v
					}
				} else if strings.HasPrefix(trimmed, "- ") && strings.Contains(fm, "tags:") {
					tag := strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "- ")), `"'#`)
					if tag != "" && len(tag) <= 32 {
						tagSet[tag] = true
					}
				}
			}
		}
	}

	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "# ") {
			title = strings.TrimSpace(strings.TrimPrefix(t, "# "))
			break
		}
	}
	for _, m := range hashTagRe.FindAllStringSubmatch(body, 12) {
		if len(m) > 1 {
			tagSet[m[1]] = true
		}
	}
	for k := range tagSet {
		tags = append(tags, k)
	}
	linkSet := make(map[string]bool)
	for _, m := range wikiLinkRe.FindAllStringSubmatch(body, 16) {
		if len(m) > 1 {
			l := strings.TrimSpace(m[1])
			if l != "" && !linkSet[l] {
				linkSet[l] = true
				links = append(links, l)
			}
		}
	}
	plain := strings.Join(strings.Fields(body), " ")
	runes := []rune(plain)
	if len(runes) > 360 {
		plain = string(runes[:360]) + "…"
	}
	return title, tags, links, plain
}
