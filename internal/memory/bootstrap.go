// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"strings"
	"time"
)

// Bootstrap budgets per subject. User directives are small and always fit;
// the rest are capped so a long-lived memory never crowds out the prompt.
const (
	bootstrapUserBytes    = 2400
	bootstrapSelfBytes    = 1800
	bootstrapWorldBytes   = 1800
	bootstrapProjectBytes = 1200
)

// BuildBootstrap renders the curated tier that is injected at the start of a
// conversation. User directives are instructions and stay outside the data
// fence; everything the assistant knows about itself, the world and the active
// project is fenced as data. The episodic tier is never injected here.
func BuildBootstrap(ctx context.Context, s *LongTermStore, projectKey string, now time.Time) (string, error) {
	return buildBootstrap(ctx, s, projectKey, now, nil)
}

// BuildBootstrapForOwner renders the curated tier for a local owner turn,
// including local private entries while preserving the exact same budgets.
// Must never be used for outbound, shared, or delegated agent prompts.
func BuildBootstrapForOwner(ctx context.Context, s *LongTermStore, projectKey string, now time.Time) (string, error) {
	return buildBootstrap(ctx, s, projectKey, now, []Visibility{VisibilityPrivate, VisibilityPersonalCircle, VisibilityShared})
}

func buildBootstrap(ctx context.Context, s *LongTermStore, projectKey string, now time.Time, vis []Visibility) (string, error) {
	if s == nil {
		return "", nil
	}
	user, err := s.ListEntries(ctx, EntryFilter{Subjects: []string{"user"}, Status: EntryStatusActive, Visibility: vis, Limit: 200})
	if err != nil {
		return "", err
	}
	self, err := s.ListEntries(ctx, EntryFilter{Subjects: []string{"self"}, Status: EntryStatusActive, Visibility: vis, Limit: 200})
	if err != nil {
		return "", err
	}
	world, err := s.ListEntries(ctx, EntryFilter{Subjects: []string{"world"}, Status: EntryStatusActive, Visibility: vis, Limit: 200})
	if err != nil {
		return "", err
	}
	var project []Entry
	if pk := strings.TrimSpace(projectKey); pk != "" {
		project, err = s.ListEntries(ctx, EntryFilter{Subjects: []string{"project:" + pk}, Status: EntryStatusActive, Visibility: vis, Limit: 200})
		if err != nil {
			return "", err
		}
	}

	var b strings.Builder
	if lines := renderEntryLines(user, bootstrapUserBytes); len(lines) > 0 {
		b.WriteString("<user_directives note=\"the user's standing preferences; follow them unless this turn overrides them\">\n")
		b.WriteString(strings.Join(lines, "\n"))
		b.WriteString("\n</user_directives>\n\n")
	}

	var data strings.Builder
	writeBootstrapSection(&data, "self_memory", self, bootstrapSelfBytes)
	writeBootstrapSection(&data, "world_memory", world, bootstrapWorldBytes)
	writeBootstrapSection(&data, "project_memory", project, bootstrapProjectBytes)
	if data.Len() > 0 {
		b.WriteString(fenceMemoryData(data.String()))
	}
	return strings.TrimSpace(b.String()), nil
}

func renderEntryLines(entries []Entry, budget int) []string {
	var out []string
	used := 0
	for _, e := range entries {
		line := "- [" + e.AttrKey + "] " + strings.TrimSpace(e.Content)
		if used+len(line)+1 > budget {
			break
		}
		out = append(out, line)
		used += len(line) + 1
	}
	return out
}

func writeBootstrapSection(b *strings.Builder, name string, entries []Entry, budget int) {
	lines := renderEntryLines(entries, budget)
	if len(lines) == 0 {
		return
	}
	b.WriteString("### " + name + "\n")
	b.WriteString(strings.Join(lines, "\n"))
	b.WriteString("\n\n")
}
