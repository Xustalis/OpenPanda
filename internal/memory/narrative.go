// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// narrativeFileName is the living portrait's path inside the Vault. The root
// MEMORY.md belongs to the curated world tier since V92.
const narrativeFileName = narrativeFile

// NarrativeDoc represents the human-readable, paragraph-based living memory
// portrait stored at <vault>/profile/NARRATIVE.md (directly readable in Obsidian
// and the console, protected by SHA-256 CAS optimistic locking).
type NarrativeDoc struct {
	Path        string `json:"path"`
	Content     string `json:"content"`
	SHA256      string `json:"sha256"`
	SourceHash  string `json:"source_hash"`
	UserEdited  bool   `json:"user_edited"`
	GeneratedBy string `json:"generated_by"` // "llm" | "auto" | "user" | ""
	UpdatedAt   int64  `json:"updated_at"`
	Stale       bool   `json:"stale"`
}

// NarrativeInputs gathers the clean, classified fragments used to synthesize
// or refresh the user's living prose memory.
type NarrativeInputs struct {
	About       []string
	Preferences []string
	Projects    []string
	Recent      []string
	Campaigns   []string
}

var (
	narrativeFactRe = regexp.MustCompile(`^\[fact:[a-z]+:[a-z0-9][a-z0-9_.-]{0,95}\]\s*`)
	narrativeFromRe = regexp.MustCompile(`\s*\[from:[^\]]+\]\s*$`)
)

// CleanFragment strips internal metadata markers from a stored memory string.
func CleanFragment(raw string) string {
	s := strings.TrimSpace(raw)
	s = narrativeFromRe.ReplaceAllString(s, "")
	s = narrativeFactRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// IsTrivialFragment filters out meaningless test fragments (bare punctuation
// like "?", short bare numbers like "123", or single-symbol noise) so they
// never pollute the narrative portrait.
func IsTrivialFragment(s string) bool {
	s = CleanFragment(s)
	if s == "" {
		return true
	}
	runes := []rune(s)
	var letters, han, digits int
	for _, r := range runes {
		switch {
		case unicode.Is(unicode.Han, r):
			han++
		case unicode.IsLetter(r):
			letters++
		case unicode.IsDigit(r):
			digits++
		}
	}
	// Pure punctuation/symbols (e.g. "?", "...") or pure numbers (e.g. "123").
	if han == 0 && letters == 0 {
		return true
	}
	// Single Latin letter without Han context (e.g. "a", "x").
	if han == 0 && letters <= 1 && digits == 0 && len(runes) <= 2 {
		return true
	}
	return false
}

func cleanUniqueFragments(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	var out []string
	for _, raw := range items {
		c := CleanFragment(raw)
		if IsTrivialFragment(c) {
			continue
		}
		key := strings.ToLower(strings.Join(strings.Fields(c), " "))
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, c)
	}
	return out
}

// HasMeaningfulContent reports whether there is at least one non-trivial item
// worth turning into prose.
func (in NarrativeInputs) HasMeaningfulContent() bool {
	return len(cleanUniqueFragments(in.About)) > 0 ||
		len(cleanUniqueFragments(in.Preferences)) > 0 ||
		len(cleanUniqueFragments(in.Projects)) > 0 ||
		len(cleanUniqueFragments(in.Campaigns)) > 0 ||
		len(cleanUniqueFragments(in.Recent)) > 0
}

// ComputeSourceHash returns a deterministic digest over all normalized,
// non-trivial memory inputs so callers know when the narrative is stale.
func (in NarrativeInputs) ComputeSourceHash() string {
	var b strings.Builder
	writeBucket := func(name string, items []string) {
		b.WriteString(name)
		b.WriteByte('\n')
		for _, item := range cleanUniqueFragments(items) {
			b.WriteString(item)
			b.WriteByte('\n')
		}
	}
	writeBucket("about", in.About)
	writeBucket("preferences", in.Preferences)
	writeBucket("projects", in.Projects)
	writeBucket("campaigns", in.Campaigns)
	writeBucket("recent", in.Recent)
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:12])
}

func prefersChinese(in NarrativeInputs, locale string) bool {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "zh") {
		return true
	}
	var hanCount, latinCount int
	for _, bucket := range [][]string{in.About, in.Preferences, in.Projects, in.Campaigns, in.Recent} {
		for _, s := range bucket {
			for _, r := range s {
				if unicode.Is(unicode.Han, r) {
					hanCount++
				} else if unicode.IsLetter(r) {
					latinCount++
				}
			}
		}
	}
	if hanCount > 0 {
		return hanCount*2 >= latinCount
	}
	return false
}

func ensureSentenceEnd(s string, zh bool) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	last := []rune(s)[len([]rune(s))-1]
	switch last {
	case '。', '！', '？', '.', '!', '?', '；', ';':
		return s
	}
	if zh {
		return s + "。"
	}
	return s + "."
}

func joinProseParagraph(items []string, zh bool) string {
	if len(items) == 0 {
		return ""
	}
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, ensureSentenceEnd(it, zh))
	}
	if zh {
		return strings.Join(parts, "")
	}
	return strings.Join(parts, " ")
}

// ComposeFallbackNarrative weaves classified memory fragments into 1–4 smooth,
// natural paragraphs without requiring an LLM call.
func ComposeFallbackNarrative(in NarrativeInputs, locale string) string {
	about := cleanUniqueFragments(in.About)
	prefs := cleanUniqueFragments(in.Preferences)
	projects := cleanUniqueFragments(append(append([]string(nil), in.Projects...), in.Campaigns...))
	recent := cleanUniqueFragments(in.Recent)
	if len(recent) > 6 {
		recent = recent[:6]
	}

	zh := prefersChinese(in, locale)
	var paragraphs []string
	if p := joinProseParagraph(about, zh); p != "" {
		paragraphs = append(paragraphs, p)
	}
	if p := joinProseParagraph(prefs, zh); p != "" {
		paragraphs = append(paragraphs, p)
	}
	if p := joinProseParagraph(projects, zh); p != "" {
		paragraphs = append(paragraphs, p)
	}
	if p := joinProseParagraph(recent, zh); p != "" {
		paragraphs = append(paragraphs, p)
	}
	return strings.Join(paragraphs, "\n\n")
}

// SynthesizeNarrative weaves all collected memory inputs (plus any existing
// user-authored prose) into a cohesive, fluent multi-paragraph portrait using
// completer when available, falling back cleanly to ComposeFallbackNarrative.
func SynthesizeNarrative(
	ctx context.Context,
	completer PromptCompleter,
	in NarrativeInputs,
	existingProse string,
	locale string,
) (content string, generatedBy string, err error) {
	existingProse = strings.TrimSpace(existingProse)
	if !in.HasMeaningfulContent() {
		if existingProse != "" {
			return existingProse, "user", nil
		}
		return "", "auto", nil
	}

	fallback := ComposeFallbackNarrative(in, locale)
	if completer == nil {
		if existingProse != "" {
			return existingProse, "user", nil
		}
		return fallback, "auto", nil
	}

	zh := prefersChinese(in, locale)
	langHint := "Write in fluent, natural English."
	if zh {
		langHint = "请使用自然、温暖、流畅的简体中文写作。"
	}

	sys := `You are organizing a personal assistant's long-term memory about its user into a living narrative portrait.
Rules:
1. Write 1 to 4 concise, natural, well-flowing paragraphs (continuous prose). NEVER output bullet lists, numbered lists, Markdown tables, JSON, dates-as-tags, or raw keys.
2. Group related ideas naturally across paragraphs (who the user is, their preferences/communication style, ongoing projects/goals, and meaningful recent context). Skip any aspect with no real evidence.
3. Ignore trivial noise or test fragments (such as bare numbers or single punctuation).
4. Never invent facts beyond the provided material. Never output secrets, tokens, or passwords.
5. If existing user-edited text is provided, keep its accurate details and tone while smoothly integrating any new facts and resolving contradictions in favor of the latest information.
` + langHint

	var msg strings.Builder
	if existingProse != "" {
		msg.WriteString("Existing memory text (preserve accurate details and tone):\n")
		msg.WriteString(existingProse)
		msg.WriteString("\n\n")
	}
	writeSection := func(label string, items []string) {
		cleaned := cleanUniqueFragments(items)
		if len(cleaned) == 0 {
			return
		}
		msg.WriteString(label)
		msg.WriteString(":\n")
		for _, it := range cleaned {
			msg.WriteString("- ")
			msg.WriteString(it)
			msg.WriteByte('\n')
		}
		msg.WriteByte('\n')
	}
	writeSection("About the user", in.About)
	writeSection("Preferences and collaboration rules", in.Preferences)
	writeSection("Projects and technical context", in.Projects)
	writeSection("Long-term goals", in.Campaigns)
	writeSection("Recent notable context", in.Recent)

	raw, cerr := completer.Complete(ctx, sys, msg.String())
	if cerr != nil {
		if existingProse != "" {
			return existingProse, "user", nil
		}
		return fallback, "auto", nil
	}
	out := strings.TrimSpace(raw)
	// Strip accidental code fences if a model wraps prose in ```markdown ... ```.
	if strings.HasPrefix(out, "```") {
		lines := strings.Split(out, "\n")
		if len(lines) >= 2 {
			lines = lines[1:]
			if strings.TrimSpace(lines[len(lines)-1]) == "```" {
				lines = lines[:len(lines)-1]
			}
			out = strings.TrimSpace(strings.Join(lines, "\n"))
		}
	}
	if out == "" || security.ClassifySensitivity(out) == security.SensitivityS0 {
		if existingProse != "" {
			return existingProse, "user", nil
		}
		return fallback, "auto", nil
	}
	return out, "llm", nil
}

func (v *Vault) narrativePath() string {
	return filepath.Join(v.root, narrativeFileName)
}

func stripNarrativeScaffold(body string) string {
	s := strings.TrimSpace(body)
	if s == "" {
		return ""
	}
	// Strip scaffold HTML comments and bare "# NARRATIVE" heading so a freshly
	// seeded profile/NARRATIVE.md reads as empty (allowing fallback synthesis
	// and keeping the user editor free of boilerplate).
	for {
		start := strings.Index(s, "<!--")
		if start < 0 {
			break
		}
		end := strings.Index(s[start:], "-->")
		if end < 0 {
			break
		}
		s = strings.TrimSpace(s[:start] + s[start+end+3:])
	}
	lines := strings.Split(s, "\n")
	var kept []string
	for _, line := range lines {
		if strings.EqualFold(strings.TrimSpace(line), "# NARRATIVE") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func parseNarrativeFile(raw string) (meta struct {
	sourceHash  string
	userEdited  bool
	generatedBy string
	updatedAt   int64
}, body string) {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return meta, stripNarrativeScaffold(norm)
	}
	rest := norm[4:]
	end := strings.Index(rest, "\n---\n")
	if end < 0 {
		if strings.HasSuffix(rest, "\n---") {
			end = len(rest) - 4
			body = ""
		} else {
			return meta, stripNarrativeScaffold(norm)
		}
	} else {
		body = stripNarrativeScaffold(rest[end+5:])
	}
	header := rest[:end]
	for _, line := range strings.Split(header, "\n") {
		k, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		val = strings.TrimSpace(val)
		switch k {
		case "source_hash":
			meta.sourceHash = val
		case "user_edited":
			meta.userEdited = val == "true"
		case "generated_by":
			meta.generatedBy = val
		case "updated_at":
			if ts, err := strconv.ParseInt(val, 10, 64); err == nil {
				meta.updatedAt = ts
			}
		}
	}
	return meta, body
}

func renderNarrativeFile(body, sourceHash, generatedBy string, userEdited bool, updatedAt int64) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("kind: memory/narrative\n")
	if sourceHash != "" {
		fmt.Fprintf(&b, "source_hash: %s\n", sourceHash)
	}
	if generatedBy != "" {
		fmt.Fprintf(&b, "generated_by: %s\n", generatedBy)
	}
	fmt.Fprintf(&b, "user_edited: %t\n", userEdited)
	fmt.Fprintf(&b, "updated_at: %d\n", updatedAt)
	b.WriteString("---\n\n")
	b.WriteString(strings.TrimSpace(body))
	b.WriteByte('\n')
	return b.String()
}

// ReadNarrative reads the living prose memory from <vault>/profile/NARRATIVE.md,
// falling back to a pre-V92 narrative still at <vault>/MEMORY.md.
// Missing files return an empty NarrativeDoc without error.
func (v *Vault) ReadNarrative() (NarrativeDoc, error) {
	if err := v.EnsureScaffold(); err != nil {
		return NarrativeDoc{}, err
	}
	p := v.narrativePath()
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		legacy := filepath.Join(v.root, legacyNarrative)
		if lr, lerr := os.ReadFile(legacy); lerr == nil && looksLikeNarrative(lr) {
			p, raw, err = legacy, lr, nil
		} else {
			return NarrativeDoc{Path: p}, nil
		}
	}
	if err != nil {
		return NarrativeDoc{}, err
	}
	meta, body := parseNarrativeFile(string(raw))
	// External human edit in Obsidian without our frontmatter counts as user-edited.
	if !strings.HasPrefix(strings.ReplaceAll(string(raw), "\r\n", "\n"), "---\n") && body != "" {
		meta.userEdited = true
		meta.generatedBy = "user"
	}
	return NarrativeDoc{
		Path:        p,
		Content:     body,
		SHA256:      sha256Hex(raw),
		SourceHash:  meta.sourceHash,
		UserEdited:  meta.userEdited,
		GeneratedBy: meta.generatedBy,
		UpdatedAt:   meta.updatedAt,
	}, nil
}

// WriteNarrativeCAS atomically updates <vault>/profile/NARRATIVE.md with
// SHA-256 optimistic locking (preserving concurrent external edits as a
// NARRATIVE.conflict-<ts>.md sibling) and hard S0 secret blocking.
func (v *Vault) WriteNarrativeCAS(expectedSHA256, content, sourceHash, generatedBy string, userEdited bool) (NarrativeDoc, error) {
	if security.ClassifySensitivity(content) == security.SensitivityS0 {
		return NarrativeDoc{}, security.ErrS0Blocked
	}
	release, err := lockRoot(v.root)
	if err != nil {
		return NarrativeDoc{}, err
	}
	defer release()
	if sym, serr := hasVaultSymlinkSegment(v.root, narrativeFileName); serr != nil {
		return NarrativeDoc{}, serr
	} else if sym {
		return NarrativeDoc{}, ErrVaultSymlink
	}
	p := v.narrativePath()
	existing, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return NarrativeDoc{}, err
	}
	curHash := ""
	if err == nil {
		curHash = sha256Hex(existing)
	}
	now := v.now().Unix()
	rendered := renderNarrativeFile(content, sourceHash, generatedBy, userEdited, now)
	if expectedSHA256 != "" && expectedSHA256 != curHash {
		ts := v.now().UTC().Format("20060102T150405Z")
		conflictPath := strings.TrimSuffix(p, ".md") + ".conflict-" + ts + ".md"
		doc := NarrativeDoc{
			Content:     strings.TrimSpace(content),
			SHA256:      sha256Hex([]byte(rendered)),
			SourceHash:  sourceHash,
			UserEdited:  userEdited,
			GeneratedBy: generatedBy,
			UpdatedAt:   now,
		}
		if werr := os.WriteFile(conflictPath, []byte(rendered), 0o600); werr == nil {
			doc.Path = conflictPath
		}
		return doc, ErrVaultConflict
	}
	if err := v.EnsureScaffold(); err != nil {
		return NarrativeDoc{}, err
	}
	if err := writeFileUniqueTemp(p, []byte(rendered), 0o600); err != nil {
		return NarrativeDoc{}, err
	}
	return NarrativeDoc{
		Path:        p,
		Content:     strings.TrimSpace(content),
		SHA256:      sha256Hex([]byte(rendered)),
		SourceHash:  sourceHash,
		UserEdited:  userEdited,
		GeneratedBy: generatedBy,
		UpdatedAt:   now,
	}, nil
}
