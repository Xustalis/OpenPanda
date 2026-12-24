// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/util"
)

// The memory tools on the curated entry layer (memory-and-autonomy-redesign.md, "写入路径与来源"). The model may
// write a curated entry only through the explicit-request channel — a
// user_requested assertion in a clean turn — and everything else it asks to
// remember is an episodic event that waits for the consolidator.

// curatedCategories is the closed set of categories a curated entry may
// carry. The model supplies the category; nothing is inferred from the text.
var curatedCategories = map[string]bool{
	"identity": true, "preference": true, "personal": true,
	"environment": true, "convention": true, "project": true,
}

// curatedChannel reports whether one tool call may reach the curated tier.
// The explicit-request channel has two structural conditions
// (memory-and-autonomy-redesign.md, "写入路径与来源"): the model asserts the user asked
// for the change, and the turn is clean. A call that fails either is an
// episodic event, whichever tool the model reached for — a rewrite or a
// deletion changes the curated tier exactly as much as an addition does.
func curatedChannel(ctx context.Context, args map[string]any) (requested, tainted bool, err error) {
	if raw, ok := args["user_requested"]; ok {
		b, ok := raw.(bool)
		if !ok {
			return false, false, fmt.Errorf("memory: argument %q must be a boolean", "user_requested")
		}
		requested = b
	}
	return requested, TaintedTurn(ctx), nil
}

// recordEpisodicRequest queues a curated-tier request the channel refused as
// an episodic event with the origin the turn deserves. The kinds it writes are
// not the ones the consolidator reads: a request to rewrite or delete a
// curated line is a record of what was asked, never a candidate to replace it.
func (t *Tool) recordEpisodicRequest(ctx context.Context, subject, target, kind, text string, tainted bool) (string, error) {
	project := ""
	if target == targetProject {
		project = strings.TrimPrefix(subject, "project:")
	}
	origin := OriginAgent
	if tainted {
		origin = OriginUntrusted
	}
	if _, err := t.longTerm.AppendWorkObservation(ctx, WorkObservation{
		Project: project, Text: text, Kind: kind, Origin: origin, Session: SessionInteractive,
	}); err != nil {
		return "", err
	}
	if tainted {
		return fmt.Sprintf("已记入情节记忆（本轮来源不可信，不会进入长期记忆，%s）：%s", target, text), nil
	}
	return fmt.Sprintf("已记入情节记忆，未改写长期记忆（%s）：%s", target, text), nil
}

// requirePrimary refuses a curated write on a node that is not the primary
// brain. A replica's curated files are overwritten by the next Vault sync, so
// a local edit could never win and would only diverge until then.
func (t *Tool) requirePrimary() error {
	if t.longTerm == nil || t.longTerm.isPrimary() {
		return nil
	}
	return fmt.Errorf("%w: this node is not the primary brain, so it does not write curated memory", ErrNotPrimaryBrain)
}

// entrySubject resolves the curated subject one tool call acts on. The tool
// targets map onto subjects: user -> user, memory -> world, project ->
// project:<name>, pinned by the turn's scope like the legacy target.
func (t *Tool) entrySubject(ctx context.Context, args map[string]any) (subject, target string, err error) {
	target, err = argString(args, "target")
	if err != nil {
		return "", "", err
	}
	switch target {
	case targetUser:
		return "user", target, nil
	case targetMemory:
		return "world", target, nil
	case targetProject:
		project, perr := t.projectFor(ctx, args)
		if perr != nil {
			return "", "", perr
		}
		return "project:" + project, target, nil
	default:
		return "", "", fmt.Errorf("memory: unknown target %q", target)
	}
}

// readEntries lists the active curated entries of one subject, or of both
// personal subjects with no target.
func (t *Tool) readEntries(ctx context.Context, args map[string]any) (string, error) {
	target := ""
	if v, ok := args["target"]; ok {
		s, ok := v.(string)
		if !ok {
			return "", fmt.Errorf("memory: argument %q must be a string", "target")
		}
		target = s
	}
	list := func(label string, subject string) (string, error) {
		entries, err := t.longTerm.ListEntries(ctx, EntryFilter{Subjects: []string{subject}, Status: EntryStatusActive})
		if err != nil {
			return "", err
		}
		texts := make([]string, 0, len(entries))
		for _, e := range entries {
			texts = append(texts, e.Content)
		}
		return formatEntries(label, MemFile{Entries: texts}), nil
	}
	switch target {
	case "":
		user, err := list("user", "user")
		if err != nil {
			return "", err
		}
		world, err := list("memory", "world")
		if err != nil {
			return "", err
		}
		return user + "\n" + world, nil
	case targetUser:
		return list("user", "user")
	case targetMemory:
		return list("memory", "world")
	case targetProject:
		subject, _, err := t.entrySubject(ctx, args)
		if err != nil {
			return "", err
		}
		return list(subject, subject)
	default:
		return "", fmt.Errorf("memory: unknown target %q", target)
	}
}

// addEntry routes one memory_add. A user_requested assertion in a clean turn
// writes a curated entry marked asserted; anything else — no assertion, or a
// tainted turn — is an episodic event with the origin that turn deserves.
func (t *Tool) addEntry(ctx context.Context, args map[string]any) (string, error) {
	_, entry, err := targetEntry(args)
	if err != nil {
		return "", err
	}
	subject, target, err := t.entrySubject(ctx, args)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(entry) == "" {
		return "", errors.New("memory: entry must not be empty")
	}
	requested, tainted, err := curatedChannel(ctx, args)
	if err != nil {
		return "", err
	}
	if !requested || tainted {
		return t.recordEpisodicRequest(ctx, subject, target, "memory.add", entry, tainted)
	}

	category, key, err := curatedMeta(target, entry, args)
	if err != nil {
		return "", err
	}
	if err := validateCuratedLine(entry); err != nil {
		return "", err
	}
	prior := ""
	if existing, lerr := t.longTerm.ListEntries(ctx, EntryFilter{
		Subjects:   []string{subject},
		Status:     EntryStatusActive,
		Visibility: []Visibility{VisibilityPrivate, VisibilityPersonalCircle, VisibilityShared},
	}); lerr == nil {
		for _, e := range existing {
			if e.AttrKey == key {
				prior = e.Content
			}
		}
	}
	vis := VisibilityPersonalCircle
	if rawVis, ok := args["visibility"]; ok {
		s, ok := rawVis.(string)
		if !ok {
			return "", fmt.Errorf("memory: argument %q must be a string", "visibility")
		}
		v := Visibility(strings.ToLower(strings.TrimSpace(s)))
		if !ValidVisibility(v) {
			return "", fmt.Errorf("memory: invalid visibility %q", s)
		}
		vis = v
	}
	lifecycle := LifecycleDurable
	if rawLC, ok := args["lifecycle"]; ok {
		s, ok := rawLC.(string)
		if !ok {
			return "", fmt.Errorf("memory: argument %q must be a string", "lifecycle")
		}
		s = strings.ToLower(strings.TrimSpace(s))
		if s != LifecycleDurable && s != LifecycleEphemeral {
			return "", fmt.Errorf("memory: invalid lifecycle %q", s)
		}
		lifecycle = s
	}
	var recheckAt int64
	if rawRC, ok := args["recheck_at"]; ok {
		switch v := rawRC.(type) {
		case float64:
			recheckAt = int64(v)
		case int64:
			recheckAt = v
		case int:
			recheckAt = int64(v)
		}
	}
	bundleID := ""
	if rawB, ok := args["bundle_id"]; ok {
		if s, ok := rawB.(string); ok {
			bundleID = strings.TrimSpace(s)
		}
	}
	stored, err := t.longTerm.AppendEntryToVault(ctx, t.vault, Entry{
		Subject: subject, Category: category, AttrKey: key, Content: strings.TrimSpace(entry),
		Status: EntryStatusActive, ObservedAt: time.Now().Unix(),
		OriginClass: string(OriginOwner), SessionKind: string(SessionInteractive), Asserted: true,
		Visibility: vis, Lifecycle: lifecycle, RecheckAt: recheckAt, BundleID: bundleID,
	})
	if err != nil {
		return "", err
	}
	if prior != "" && prior != stored.Content {
		return fmt.Sprintf("已更新（%s，替换了「%s」）：%s", target, prior, stored.Content), nil
	}
	return fmt.Sprintf("已记住（%s）：%s", target, stored.Content), nil
}

// replaceEntry rewrites the one active curated line that `old` identifies.
// The Vault file is edited and re-indexed, so the old entry is superseded by
// key (or retired when it had none) and nothing is lost from the history.
func (t *Tool) replaceEntry(ctx context.Context, args map[string]any) (string, error) {
	subject, target, err := t.entrySubject(ctx, args)
	if err != nil {
		return "", err
	}
	old, err := argString(args, "old")
	if err != nil {
		return "", err
	}
	next, err := argString(args, "new")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(old) == "" {
		return "", fmt.Errorf("memory: old must not be empty")
	}
	requested, tainted, err := curatedChannel(ctx, args)
	if err != nil {
		return "", err
	}
	if !requested || tainted {
		return t.recordEpisodicRequest(ctx, subject, target, "memory.replace", old+" → "+next, tainted)
	}
	if err := t.requirePrimary(); err != nil {
		return "", err
	}
	if err := validateCuratedLine(next); err != nil {
		return "", err
	}
	path, err := t.vault.CuratedPath(subject, "")
	if err != nil {
		return "", err
	}
	lines, idx, parsed, err := locateEntryLine(path, subject, old)
	if err != nil {
		return "", err
	}
	updated := parsed
	updated.Content = strings.TrimSpace(next)
	updated.Status = EntryStatusActive
	updated.ObservedAt = time.Now().Unix()
	if category, cerr := optionalString(args, "category"); cerr != nil {
		return "", cerr
	} else if category != "" {
		if !curatedCategories[category] {
			return "", fmt.Errorf("memory: unknown category %q", category)
		}
		updated.Category = category
	}
	if key, kerr := optionalString(args, "key"); kerr != nil {
		return "", kerr
	} else if key != "" {
		if !factKey.MatchString(key) {
			return "", fmt.Errorf("%w: invalid stable key %q", ErrNotDurable, key)
		}
		updated.AttrKey = key
	}
	if updated.AttrKey == "" {
		updated.AttrKey = literalFactKey(updated.Content)
	}
	prior := t.activeEntry(ctx, subject, parsed)
	lines[idx] = FormatEntryLine(updated)
	if err := util.WriteFileAtomic(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return "", err
	}
	if _, err := t.longTerm.SyncEntriesFromVault(ctx, t.vault); err != nil {
		return "", err
	}
	// The assertion is a property of the request, not of the line: a curated
	// entry the user asked for stays asserted when its value is corrected.
	if prior != nil && prior.Asserted {
		if cur := t.activeEntry(ctx, subject, updated); cur != nil {
			_, _ = t.longTerm.db.ExecContext(ctx,
				`UPDATE memory_entries SET asserted = 1, origin_class = ? WHERE entry_id = ?`,
				string(OriginOwner), cur.EntryID)
		}
	}
	return fmt.Sprintf("已更新（%s）：%s", target, updated.Content), nil
}

// removeEntry takes the one active curated line that `old` identifies out of
// its Vault file and out of the index.
func (t *Tool) removeEntry(ctx context.Context, args map[string]any) (string, error) {
	subject, target, err := t.entrySubject(ctx, args)
	if err != nil {
		return "", err
	}
	old, err := argString(args, "old")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(old) == "" {
		return "", fmt.Errorf("memory: old must not be empty")
	}
	requested, tainted, err := curatedChannel(ctx, args)
	if err != nil {
		return "", err
	}
	if !requested || tainted {
		return t.recordEpisodicRequest(ctx, subject, target, "memory.remove", old, tainted)
	}
	if err := t.requirePrimary(); err != nil {
		return "", err
	}
	path, err := t.vault.CuratedPath(subject, "")
	if err != nil {
		return "", err
	}
	lines, idx, parsed, err := locateEntryLine(path, subject, old)
	if err != nil {
		return "", err
	}
	if e := t.activeEntry(ctx, subject, parsed); e != nil {
		if err := t.longTerm.DeleteEntry(ctx, e.EntryID); err != nil {
			return "", err
		}
	}
	kept := append(lines[:idx:idx], lines[idx+1:]...)
	body := ""
	if len(kept) > 0 {
		body = strings.Join(kept, "\n") + "\n"
	}
	if err := util.WriteFileAtomic(path, []byte(body), 0o600); err != nil {
		return "", err
	}
	return fmt.Sprintf("已删除（%s）：%s", target, old), nil
}

// activeEntry returns the indexed active entry that holds this line's key and
// content, or nil when the file line is not indexed.
func (t *Tool) activeEntry(ctx context.Context, subject string, line Entry) *Entry {
	entries, err := t.longTerm.ListEntries(ctx, EntryFilter{
		Subjects:   []string{subject},
		Status:     EntryStatusActive,
		Visibility: []Visibility{VisibilityPrivate, VisibilityPersonalCircle, VisibilityShared},
	})
	if err != nil {
		return nil
	}
	for i := range entries {
		if entries[i].AttrKey == line.AttrKey && entries[i].Content == line.Content {
			return &entries[i]
		}
	}
	return nil
}

// locateEntryLine finds the one active curated line of a subject whose
// content contains sub. An absent file, no match and an ambiguous match are
// the same refusal: the model must name the entry uniquely.
func locateEntryLine(path, subject, sub string) ([]string, int, Entry, error) {
	refusal := fmt.Errorf("memory: %q matches no unique entry", sub)
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, Entry{}, refusal
		}
		return nil, 0, Entry{}, err
	}
	var lines []string
	if body := strings.TrimRight(string(raw), "\n"); body != "" {
		lines = strings.Split(body, "\n")
	}
	found := -1
	var parsed Entry
	for i, line := range lines {
		e, ok := ParseEntryLine(line)
		if !ok || e.Status != EntryStatusActive || e.Subject != subject || !strings.Contains(e.Content, sub) {
			continue
		}
		if found >= 0 {
			return nil, 0, Entry{}, refusal
		}
		found, parsed = i, e
	}
	if found < 0 {
		return nil, 0, Entry{}, refusal
	}
	return lines, found, parsed, nil
}

// curatedMeta resolves the category and stable key of a curated write. The
// category is the model's, or the subject's default; the key is the model's,
// or a hash of the line so a keyless entry still has a stable identity.
func curatedMeta(target, text string, args map[string]any) (category, key string, err error) {
	if category, err = optionalString(args, "category"); err != nil {
		return "", "", err
	}
	if key, err = optionalString(args, "key"); err != nil {
		return "", "", err
	}
	if category == "" {
		switch target {
		case targetUser:
			category = "preference"
		case targetMemory:
			category = "environment"
		default:
			category = "project"
		}
	} else if !curatedCategories[category] {
		return "", "", fmt.Errorf("memory: unknown category %q", category)
	}
	if key == "" {
		key = literalFactKey(text)
	}
	if !factKey.MatchString(key) {
		return "", "", fmt.Errorf("%w: invalid stable key %q", ErrNotDurable, key)
	}
	return category, key, nil
}

// validateCuratedLine is the write-side gate for the curated tier: one plain
// line, bounded, not transient, not a secret. It checks; it never classifies.
func validateCuratedLine(text string) error {
	text = strings.TrimSpace(text)
	if text == "" || strings.ContainsAny(text, "\r\n") || strings.Contains(text, "<!--") ||
		strings.HasPrefix(text, ExternalMarker) || strings.HasPrefix(text, "[fact:") {
		return fmt.Errorf("%w: a curated entry is one plain line", ErrNotDurable)
	}
	if utf8.RuneCountInString(text) > MemoryCharLimit {
		return ErrOverLimit
	}
	if transientFact.MatchString(text) || security.Redact(text) != text || security.ClassifySensitivity(text) == security.SensitivityS0 {
		return ErrNotDurable
	}
	return nil
}

func optionalString(args map[string]any, name string) (string, error) {
	v, ok := args[name]
	if !ok {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("memory: argument %q must be a string", name)
	}
	return s, nil
}
