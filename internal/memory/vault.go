// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// ErrVaultConflict is returned when a CAS write detects concurrent human edits
// (e.g. via Obsidian) and preserves the incoming draft in a *.conflict-<ts>.md sibling.
var ErrVaultConflict = errors.New("memory/vault: concurrent edit detected; preserved conflict copy")

// ErrVaultSymlink is returned when a Vault write encounters a symlink along
// the target path.
var ErrVaultSymlink = errors.New("memory/vault: refusing symlink vault path")

// scaffoldDefaults returns the stock starter bodies keyed by their path
// relative to the Vault root. EnsureScaffold writes them, and Vault
// replication reads the same map to tell an untouched starter file from a
// human edit, so the two can never drift apart.
func scaffoldDefaults() map[string]string {
	return map[string]string{
		"profile/USER.md":         "---\nkind: profile/user\n---\n# USER\n\n<!-- Habits, rhythm, preferences, and long-term goals -->\n",
		"profile/SOUL.md":         "---\nkind: profile/soul\n---\n# SOUL\n\n<!-- Voice, thinking style, humor, and independent perspective -->\n",
		"profile/WORLDVIEW.md":    "---\nkind: profile/worldview\n---\n# WORLDVIEW\n\n<!-- Evidence-backed perspectives on technology, product, and macro trends -->\n",
		"profile/TASTE.md":        "---\nkind: profile/taste\n---\n# TASTE\n\n<!-- Shared standards for code, design, writing, and execution -->\n",
		"profile/RELATIONSHIP.md": "---\nkind: profile/relationship\n---\n# RELATIONSHIP\n\n<!-- Shared milestones, shorthand, and interaction boundaries -->\n",
		"profile/NARRATIVE.md":    "---\nkind: memory/narrative\n---\n# NARRATIVE\n\n<!-- Living prose portrait; the engine refreshes it unless you edit it -->\n",
		"MEMORY.md":               "---\nkind: curated/world\n---\n# MEMORY\n\n<!-- Environment facts, conventions, and reusable world knowledge -->\n",
	}
}

// ProfileFiles lists the five canonical open Vault identity/relationship documents.
var ProfileFiles = []string{
	"USER.md",
	"SOUL.md",
	"WORLDVIEW.md",
	"TASTE.md",
	"RELATIONSHIP.md",
}

// VaultDoc represents one readable Vault document with its current content hash.
type VaultDoc struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Content string `json:"content"`
}

// Vault manages the open local Markdown vault (~/.openpanda/vault/) with zero
// dependency on Obsidian while supporting conflict-safe CAS co-editing when mounted.
type Vault struct {
	root string
	now  func() time.Time
}

func NewVault(root string) *Vault {
	return &Vault{root: root, now: time.Now}
}

func (v *Vault) Root() string { return v.root }

// EnsureScaffold creates the standard v0.2.0 open Vault directory layout and
// starter profile files if they do not already exist. A pre-V92 narrative at
// <vault>/MEMORY.md is moved to profile/NARRATIVE.md first so the root
// MEMORY.md can become the curated world tier.
func (v *Vault) EnsureScaffold() error {
	if err := MigrateVaultLayout(v.root); err != nil {
		return err
	}
	dirs := []string{
		filepath.Join(v.root, "profile"),
		filepath.Join(v.root, "episodes", "daily"),
		filepath.Join(v.root, "episodes", "weekly"),
		filepath.Join(v.root, "episodes", "monthly"),
		filepath.Join(v.root, "episodes", "yearly"),
		filepath.Join(v.root, "unresolved"),
		filepath.Join(v.root, "projects"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	defaults := scaffoldDefaults()
	for rel, body := range defaults {
		p := filepath.Join(v.root, filepath.FromSlash(rel))
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

func (v *Vault) profilePath(name string) (string, error) {
	clean := filepath.Base(strings.TrimSpace(name))
	for _, allowed := range ProfileFiles {
		if clean == allowed {
			return filepath.Join(v.root, "profile", clean), nil
		}
	}
	return "", fmt.Errorf("memory/vault: unknown profile %q", name)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ReadProfile reads one of the five profile files along with its SHA-256 hash.
func (v *Vault) ReadProfile(name string) (VaultDoc, error) {
	if err := v.EnsureScaffold(); err != nil {
		return VaultDoc{}, err
	}
	p, err := v.profilePath(name)
	if err != nil {
		return VaultDoc{}, err
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return VaultDoc{}, err
	}
	return VaultDoc{
		Name:    filepath.Base(p),
		Path:    p,
		SHA256:  sha256Hex(raw),
		Content: string(raw),
	}, nil
}

// ListProfiles returns all five profile documents.
func (v *Vault) ListProfiles() ([]VaultDoc, error) {
	if err := v.EnsureScaffold(); err != nil {
		return nil, err
	}
	out := make([]VaultDoc, 0, len(ProfileFiles))
	for _, name := range ProfileFiles {
		doc, err := v.ReadProfile(name)
		if err != nil {
			return nil, err
		}
		out = append(out, doc)
	}
	return out, nil
}

// hasVaultSymlinkSegment reports whether any existing segment of rel under root
// is a symbolic link.
func hasVaultSymlinkSegment(root, rel string) (bool, error) {
	cur := root
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return true, nil
		}
	}
	return false, nil
}

// WriteProfileCAS updates a profile document using content-hash optimistic locking.
// If expectedSHA256 is non-empty and differs from the on-disk file (including an
// externally deleted file), the vault is left untouched (no scaffold recreation)
// and the new content is saved as *.conflict-<ts>.md when the parent exists.
func (v *Vault) WriteProfileCAS(name, expectedSHA256, content string) (VaultDoc, error) {
	p, err := v.profilePath(name)
	if err != nil {
		return VaultDoc{}, err
	}
	release, err := lockRoot(v.root)
	if err != nil {
		return VaultDoc{}, err
	}
	defer release()
	if rel, rerr := filepath.Rel(v.root, p); rerr == nil {
		if sym, serr := hasVaultSymlinkSegment(v.root, rel); serr != nil {
			return VaultDoc{}, serr
		} else if sym {
			return VaultDoc{}, ErrVaultSymlink
		}
	}
	existing, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return VaultDoc{}, err
	}
	curHash := ""
	if err == nil {
		curHash = sha256Hex(existing)
	}
	if expectedSHA256 != "" && expectedSHA256 != curHash {
		ts := v.now().UTC().Format("20060102T150405Z")
		base := strings.TrimSuffix(p, ".md")
		conflictPath := fmt.Sprintf("%s.conflict-%s.md", base, ts)
		doc := VaultDoc{SHA256: sha256Hex([]byte(content)), Content: content}
		if werr := os.WriteFile(conflictPath, []byte(content), 0o600); werr == nil {
			doc.Name = filepath.Base(conflictPath)
			doc.Path = conflictPath
		}
		return doc, ErrVaultConflict
	}
	if err := v.EnsureScaffold(); err != nil {
		return VaultDoc{}, err
	}
	if err := writeFileUniqueTemp(p, []byte(content), 0o600); err != nil {
		return VaultDoc{}, err
	}
	return VaultDoc{
		Name:    filepath.Base(p),
		Path:    p,
		SHA256:  sha256Hex([]byte(content)),
		Content: content,
	}, nil
}

// WriteDocCAS updates a Vault-relative document using content-hash optimistic
// locking under lockRoot, refusing symlink segments and path traversal. On a
// CAS mismatch (including externally deleted files), no scaffold files are
// recreated and the incoming content is preserved as *.conflict-<ts>.md when
// the parent directory exists.
func (v *Vault) WriteDocCAS(rel, content, expectedSHA256 string) (VaultDoc, error) {
	if security.ClassifySensitivity(content) == security.SensitivityS0 {
		return VaultDoc{}, security.ErrS0Blocked
	}
	clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(rel)))
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || filepath.IsAbs(filepath.FromSlash(clean)) {
		return VaultDoc{}, fmt.Errorf("memory/vault: invalid document path %q", rel)
	}
	release, err := lockRoot(v.root)
	if err != nil {
		return VaultDoc{}, err
	}
	defer release()
	if sym, serr := hasVaultSymlinkSegment(v.root, clean); serr != nil {
		return VaultDoc{}, serr
	} else if sym {
		return VaultDoc{}, ErrVaultSymlink
	}
	full := filepath.Join(v.root, filepath.FromSlash(clean))
	if !isRealPathConfined(full, v.root) {
		return VaultDoc{}, fmt.Errorf("memory/vault: document path escapes vault root: %q", rel)
	}
	existing, err := os.ReadFile(full)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return VaultDoc{}, err
	}
	curHash := ""
	if err == nil {
		curHash = sha256Hex(existing)
	}
	if expectedSHA256 != "" && expectedSHA256 != curHash {
		ts := v.now().UTC().Format("20060102T150405Z")
		base := strings.TrimSuffix(full, ".md")
		conflictPath := fmt.Sprintf("%s.conflict-%s.md", base, ts)
		doc := VaultDoc{SHA256: sha256Hex([]byte(content)), Content: content}
		if werr := os.WriteFile(conflictPath, []byte(content), 0o600); werr == nil {
			doc.Name = filepath.Base(conflictPath)
			doc.Path = conflictPath
		}
		return doc, ErrVaultConflict
	}
	if err := v.EnsureScaffold(); err != nil {
		return VaultDoc{}, err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return VaultDoc{}, err
	}
	if sym, serr := hasVaultSymlinkSegment(v.root, clean); serr != nil {
		return VaultDoc{}, serr
	} else if sym {
		return VaultDoc{}, ErrVaultSymlink
	}
	if err := writeFileUniqueTemp(full, []byte(content), 0o600); err != nil {
		return VaultDoc{}, err
	}
	return VaultDoc{
		Name:    filepath.Base(full),
		Path:    full,
		SHA256:  sha256Hex([]byte(content)),
		Content: content,
	}, nil
}

// writeFileUniqueTemp writes data atomically using a unique sibling temp file
// so concurrent saves never clobber the same ".tmp" path.
func writeFileUniqueTemp(dst string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() { _ = os.Remove(tmp) }
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		cleanup()
		return err
	}
	return nil
}
