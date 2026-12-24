// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Curated file names inside the Vault. The curated tier is the authority for
// long-term memory; the SQLite index is derived from these files.
const (
	worldCuratedFile = "MEMORY.md"
	narrativeFile    = "profile/NARRATIVE.md"
	legacyNarrative  = "MEMORY.md"
)

// SelfFileForCategory maps a self-subject category to the profile file that
// holds it. Everything about the assistant's own work, mistakes and voice
// lives in SOUL.md; beliefs, taste standards and the relationship have their
// own files.
func SelfFileForCategory(category string) string {
	switch strings.ToLower(strings.TrimSpace(category)) {
	case "belief", "worldview":
		return "WORLDVIEW.md"
	case "taste":
		return "TASTE.md"
	case "relationship", "milestone":
		return "RELATIONSHIP.md"
	default:
		return "SOUL.md"
	}
}

// CuratedPath returns the absolute path of the curated file that owns one
// (subject, category) pair.
func (v *Vault) CuratedPath(subject, category string) (string, error) {
	subject = strings.TrimSpace(subject)
	switch {
	case subject == "user":
		return filepath.Join(v.root, "profile", "USER.md"), nil
	case subject == "self":
		return filepath.Join(v.root, "profile", SelfFileForCategory(category)), nil
	case subject == "world":
		return filepath.Join(v.root, worldCuratedFile), nil
	case strings.HasPrefix(subject, "project:") && len(subject) > len("project:"):
		id := strings.TrimPrefix(subject, "project:")
		if strings.ContainsAny(id, `/\`) || id == "." || id == ".." {
			return "", fmt.Errorf("memory/vault: invalid project id %q", id)
		}
		return filepath.Join(v.root, "projects", id, "MEMORY.md"), nil
	default:
		return "", fmt.Errorf("memory/vault: unknown subject %q", subject)
	}
}

// CuratedFiles lists every curated file in the Vault, relative to its root.
// Missing files are skipped; projects come from the directory listing.
func (v *Vault) CuratedFiles() ([]string, error) {
	rels := []string{
		"profile/USER.md", "profile/SOUL.md", "profile/WORLDVIEW.md",
		"profile/TASTE.md", "profile/RELATIONSHIP.md", worldCuratedFile,
	}
	out := make([]string, 0, len(rels))
	for _, rel := range rels {
		if _, err := os.Stat(filepath.Join(v.root, filepath.FromSlash(rel))); err == nil {
			out = append(out, rel)
		}
	}
	entries, err := os.ReadDir(filepath.Join(v.root, "projects"))
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		rel := "projects/" + e.Name() + "/MEMORY.md"
		if _, err := os.Stat(filepath.Join(v.root, filepath.FromSlash(rel))); err == nil {
			out = append(out, rel)
		}
	}
	return out, nil
}

// MigrateVaultLayout moves a pre-V92 narrative from <vault>/MEMORY.md to
// <vault>/profile/NARRATIVE.md, freeing the root MEMORY.md for the curated
// world tier. A root MEMORY.md that is not a narrative (the user wrote it, or
// it already is the world file) is left untouched. Idempotent.
func MigrateVaultLayout(root string) error {
	legacyPath := filepath.Join(root, legacyNarrative)
	raw, err := os.ReadFile(legacyPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !looksLikeNarrative(raw) {
		return nil
	}
	target := filepath.Join(root, filepath.FromSlash(narrativeFile))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	if _, err := os.Stat(target); err == nil {
		// Both exist: keep the migrated one, park the legacy copy beside it.
		parked := strings.TrimSuffix(target, ".md") + ".legacy-" + time.Now().UTC().Format("20060102T150405Z") + ".md"
		return os.Rename(legacyPath, parked)
	}
	return os.Rename(legacyPath, target)
}

func looksLikeNarrative(raw []byte) bool {
	head := string(raw)
	if len(head) > 256 {
		head = head[:256]
	}
	return strings.Contains(strings.ReplaceAll(head, "\r\n", "\n"), "kind: memory/narrative")
}
