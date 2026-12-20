// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// The work brief (memory-and-autonomy-redesign.md, "工作简报") is what the assistant reads before it plans
// autonomous work: what it learned from similar work, what the user asked for,
// what the project is like, what it still owes, and what is open. It is
// assembled from the same index the conversation reads, is bounded per
// section, and is rendered as fenced data — never as instructions.
const (
	briefSelfBytes    = 1200
	briefUserBytes    = 1200
	briefProjectBytes = 1200
	briefCommitments  = 8
	briefUnresolved   = 6
	briefIntents      = 6
	briefSelfTopK     = 6
	// briefLineBytes bounds one line, so the count caps bound their sections'
	// size as well.
	briefLineBytes = 240
	// briefFenceBytes is the room the fence, its note and the section headings
	// need beyond the section budgets.
	briefFenceBytes = 512
)

// BriefSection is one named part of the brief.
type BriefSection struct {
	Name  string
	Lines []string
}

// WorkBrief is the assembled brief. TokenEstimate is the size of the rendered
// brief in tokens at four bytes each.
type WorkBrief struct {
	Sections      []BriefSection
	TokenEstimate int
}

// BuildWorkBrief assembles the brief for one goal in one project. Entries are
// listed with their ID, so a proposal can cite the memory it acted on.
// Personal data (S1) never enters the brief: the planning model may be a cloud
// model.
func BuildWorkBrief(ctx context.Context, db *sql.DB, lt *memory.LongTermStore, unresolved *memory.UnresolvedStore, goal, projectKey string, now time.Time) (WorkBrief, error) {
	if lt == nil {
		return WorkBrief{}, errors.New("proactive: a work brief needs a memory store")
	}
	if now.IsZero() {
		now = time.Now()
	}
	var brief WorkBrief

	self := newSection("self_work", briefSelfBytes)
	hits, err := lt.Search(ctx, memory.SearchOptions{
		Query: goal, TopK: briefSelfTopK, Kinds: []string{"entry"}, Subjects: []string{"self"}, Now: now,
	})
	if err != nil {
		return WorkBrief{}, err
	}
	for _, h := range hits {
		self.add("- [" + h.DocID + "] " + strings.TrimSpace(h.Content))
	}
	brief.Sections = append(brief.Sections, self.section())

	user := newSection("user_directives", briefUserBytes)
	directives, err := lt.ListEntries(ctx, memory.EntryFilter{Subjects: []string{"user"}, Status: memory.EntryStatusActive, Limit: 200})
	if err != nil {
		return WorkBrief{}, err
	}
	for _, e := range directives {
		user.add("- [" + e.EntryID + "] " + strings.TrimSpace(e.Content))
	}
	brief.Sections = append(brief.Sections, user.section())

	project := newSection("project_facts", briefProjectBytes)
	if key := strings.TrimSpace(projectKey); key != "" {
		facts, perr := lt.ListEntries(ctx, memory.EntryFilter{Subjects: []string{"project:" + key}, Status: memory.EntryStatusActive, Limit: 200})
		if perr != nil {
			return WorkBrief{}, perr
		}
		for _, e := range facts {
			project.add("- [" + e.EntryID + "] " + strings.TrimSpace(e.Content))
		}
	}
	brief.Sections = append(brief.Sections, project.section())

	commitments := newSection("commitments", briefCommitments*briefLineBytes)
	if db != nil {
		open, cerr := defense.NewCommitmentLedger(db).ListOpen(ctx, briefCommitments)
		if cerr != nil {
			return WorkBrief{}, cerr
		}
		for _, c := range open {
			commitments.add("- [" + c.Counterparty + "] " + c.Summary)
		}
	}
	brief.Sections = append(brief.Sections, commitments.section())

	questions := newSection("unresolved", briefUnresolved*briefLineBytes)
	if unresolved != nil {
		items, uerr := unresolved.ListActive(0)
		if uerr != nil {
			return WorkBrief{}, uerr
		}
		for i, it := range items {
			if i >= briefUnresolved {
				break
			}
			questions.add("- (" + it.Source + ") " + it.Question)
		}
	}
	brief.Sections = append(brief.Sections, questions.section())

	intents := newSection("intents", briefIntents*briefLineBytes)
	if db != nil {
		active, ierr := intent.NewStore(db).List(ctx, intent.StatusActive, briefIntents)
		if ierr != nil {
			return WorkBrief{}, ierr
		}
		for _, it := range active {
			line := "- [" + it.Kind + "] " + it.Title
			if it.NorthStarMD != "" {
				line += "：" + it.NorthStarMD
			}
			intents.add(line)
		}
	}
	brief.Sections = append(brief.Sections, intents.section())

	brief.TokenEstimate = len(brief.Render()) / 4
	return brief, nil
}

// Render writes the brief as one fenced data block, sections in a fixed
// order. An empty brief renders to "".
func (b WorkBrief) Render() string {
	var body strings.Builder
	for _, s := range b.Sections {
		if len(s.Lines) == 0 {
			continue
		}
		body.WriteString("## " + s.Name + "\n")
		for _, line := range s.Lines {
			body.WriteString(line + "\n")
		}
		body.WriteString("\n")
	}
	return memory.FenceData(strings.TrimRight(body.String(), "\n"))
}

// section collects bounded lines for one part of the brief.
type section struct {
	name  string
	lines []string
	used  int
	limit int
}

func newSection(name string, limit int) *section { return &section{name: name, limit: limit} }

// add appends a line unless it carries personal data or would exceed the
// section's budget. It reports whether the line was taken.
func (s *section) add(line string) bool {
	line = strings.TrimSpace(line)
	if line == "" {
		return false
	}
	if security.ClassifySensitivity(line) != security.SensitivityS2 {
		return false
	}
	line = security.Redact(line)
	line = boundLine(line)
	if s.used+len(line)+1 > s.limit {
		return false
	}
	s.lines = append(s.lines, line)
	s.used += len(line) + 1
	return true
}

func (s *section) section() BriefSection { return BriefSection{Name: s.name, Lines: s.lines} }

// boundLine cuts a line to briefLineBytes runes without splitting a character.
func boundLine(line string) string {
	line = strings.TrimSpace(line)
	runes := []rune(line)
	if len(runes) <= briefLineBytes {
		return line
	}
	return string(runes[:briefLineBytes-1]) + "…"
}
