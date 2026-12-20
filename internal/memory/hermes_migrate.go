// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/util"
)

// unclassifiedHeading names the section of the curated world file that keeps
// the Hermes lines no classifier accepted. They stay readable and editable;
// the consolidator can still pick them up from the file.
const unclassifiedHeading = "## 未分类"

// MigrateHermesToVault moves the v0.1.x Hermes personal memory (USER.md,
// MEMORY.md and topics/*.md) into the curated Vault tier. A line the legacy
// classifier accepts becomes an owner-origin entry under its subject; any
// other line is appended verbatim to the unclassified section of the world
// file. The Hermes files are left in place: the importer that reads them
// stays for one release cycle.
//
// The migration is idempotent and never overwrites: a line that was indexed
// before is skipped, and so is a line whose key already carries a different
// active value in the Vault. The return value is the number of entries written.
func MigrateHermesToVault(ctx context.Context, s *LongTermStore, v *Vault, hermesDir string) (int, error) {
	if s == nil || v == nil {
		return 0, errors.New("memory: hermes migration needs a store and a vault")
	}
	// A replica's curated files come from the primary; migrating here would
	// write what the next sync overwrites.
	if !s.isPrimary() {
		return 0, nil
	}
	if err := v.EnsureScaffold(); err != nil {
		return 0, err
	}
	h := NewHermes(hermesDir)
	user, err := h.LoadUser()
	if err != nil {
		return 0, fmt.Errorf("memory: load hermes USER.md: %w", err)
	}
	world, err := h.LoadMemory()
	if err != nil {
		return 0, fmt.Errorf("memory: load hermes MEMORY.md: %w", err)
	}
	files := []MemFile{user, world}
	topics, err := h.ListTopics()
	if err != nil {
		return 0, fmt.Errorf("memory: list hermes topics: %w", err)
	}
	for _, name := range topics {
		topic, terr := h.LoadTopic(name)
		if terr != nil {
			return 0, fmt.Errorf("memory: load hermes topic %q: %w", name, terr)
		}
		files = append(files, topic)
	}

	migrated := 0
	var unclassified []string
	for _, file := range files {
		for _, raw := range file.Entries {
			text := strings.TrimSpace(raw)
			if text == "" {
				continue
			}
			fact, cerr := ClassifyFact(text, "", "")
			if cerr != nil {
				if security.ClassifySensitivity(text) != security.SensitivityS0 {
					unclassified = append(unclassified, text)
				}
				continue
			}
			subject := "world"
			if fact.Target() == targetUser {
				subject = "user"
			}
			entry := Entry{
				Subject: subject, Category: fact.Category, AttrKey: fact.Key, Content: fact.Text,
				Status: EntryStatusActive, OriginClass: string(OriginOwner),
			}
			known, kerr := s.entryLineKnown(ctx, entry)
			if kerr != nil {
				return migrated, kerr
			}
			if known {
				continue
			}
			if _, aerr := s.AppendEntryToVault(ctx, v, entry); aerr != nil {
				return migrated, aerr
			}
			migrated++
		}
	}
	if err := appendUnclassified(v, unclassified); err != nil {
		return migrated, err
	}
	return migrated, nil
}

// appendUnclassified adds lines to the unclassified section of the world
// file, creating the section on first use. A line already present anywhere in
// the file is left alone, so re-running the migration adds nothing.
func appendUnclassified(v *Vault, lines []string) error {
	if len(lines) == 0 {
		return nil
	}
	path, err := v.CuratedPath("world", "")
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	body := string(raw)
	var add []string
	for _, line := range lines {
		if !strings.Contains(body, line) {
			add = append(add, line)
		}
	}
	if len(add) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString(body)
	if body != "" && !strings.HasSuffix(body, "\n") {
		b.WriteString("\n")
	}
	if !strings.Contains(body, unclassifiedHeading) {
		b.WriteString("\n" + unclassifiedHeading + "\n\n")
	}
	for _, line := range add {
		b.WriteString(line + "\n")
	}
	return util.WriteFileAtomic(path, []byte(b.String()), 0o600)
}
