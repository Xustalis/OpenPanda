// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !lite

package main

// The delegated-task card. A task classified out of a prompt runs on an agent
// (Claude Code, Codex, a peer node) rather than in the model's own reply, so it
// gets its own block instead of collapsing into the answer's status line: a
// header naming the task, a live trail of lifecycle stages (routed → running →
// reviewing) with the current one spinning, and its own clock. The engine
// reports each stage as an askengine.Progress; this file is only the shape those
// events take on screen.

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/cliui"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/i18n"
)

// taskStage is one lifecycle milestone. kind is the engine's stable milestone
// id, used by the pipeline visualizer; label is already localised (progressNote
// phrases it); at is the offset from the task's start, so the trail can show how
// long each stage took without storing wall-clock times.
type taskStage struct {
	kind      askengine.ProgressKind
	label     string
	at        time.Duration
	toolCount int
}

// taskProgress is the in-flight delegated task. It is created when the engine
// reports it submitting a task and closed when the turn commits; the committed
// block keeps the finished trail so the transcript records what actually happened.
type taskProgress struct {
	title      string
	started    time.Time
	loc        i18n.Locale
	stages     []taskStage
	activeTool string
	activeAt   time.Duration
	curTools   int
	// activity is the rolling tail of what the delegated agent is saying right
	// now. A task can run for twenty minutes; without this the card shows the
	// same "running" stage and a spinner while the agent reads files, runs
	// tests and reasons, which reads as a hang.
	activity []string
	// tokens is the turn's cumulative entry-model consumption. The card stands
	// in for the status line while a task runs, so it carries the counter that
	// line would otherwise show. tokensEstimated marks a live guess.
	tokens          int64
	tokensEstimated bool
}

// newTaskProgress opens a card for a task the engine just submitted.
func newTaskProgress(title string, now time.Time, loc i18n.Locale) *taskProgress {
	return &taskProgress{title: strings.TrimSpace(title), started: now, loc: loc}
}

// advance records a new stage. A repeat of the current stage's label is dropped
// so a chatty executor (several exec events for one run) does not pad the trail
// with duplicates.
func (tp *taskProgress) advance(kind askengine.ProgressKind, label string, now time.Time) {
	label = strings.TrimSpace(label)
	if label == "" {
		return
	}
	if n := len(tp.stages); n > 0 && tp.stages[n-1].label == label {
		return
	}
	if n := len(tp.stages); n > 0 && tp.curTools > 0 {
		tp.stages[n-1].toolCount = tp.curTools
	}
	tp.curTools = 0
	tp.activeTool = ""
	tp.stages = append(tp.stages, taskStage{kind: kind, label: label, at: now.Sub(tp.started)})
}

// recordTool records a micro-tool execution under the current stage, updating the
// active tool and operation count without appending an overwhelming series of stage lines.
func (tp *taskProgress) recordTool(label string, now time.Time) {
	label = strings.TrimSpace(label)
	if label == "" {
		return
	}
	tp.curTools++
	tp.activeTool = label
	tp.activeAt = now.Sub(tp.started)
}

// say records one line of the delegated agent's own output. Only the last few
// lines stay on screen: the card is a live status, not a transcript, and the
// full stream is persisted as the task's events for `panda task <id>`.
func (tp *taskProgress) say(text string) {
	line := truncate(oneLine(strings.TrimSpace(text)), 160)
	if line == "" {
		return
	}
	if n := len(tp.activity); n > 0 && tp.activity[n-1] == line {
		return
	}
	const keep = 3
	tp.activity = append(tp.activity, line)
	if len(tp.activity) > keep {
		tp.activity = tp.activity[len(tp.activity)-keep:]
	}
}

// trail renders the finished stages as transcript lines, each with the time it
// took (the next stage's offset, or the total for the last one). These go into
// the committed block, so the transcript keeps the timing evidence.
func (tp *taskProgress) trail(total time.Duration) []string {
	if tp == nil || len(tp.stages) == 0 {
		return nil
	}
	out := make([]string, 0, len(tp.stages))
	for i, st := range tp.stages {
		end := total
		if i+1 < len(tp.stages) {
			end = tp.stages[i+1].at
		}
		lbl := st.label
		tc := st.toolCount
		if i == len(tp.stages)-1 && tp.curTools > 0 {
			tc = tp.curTools
		}
		if tc > 0 {
			lbl += i18n.Tf(tp.loc, "tui.task.ops", "n", strconv.Itoa(tc))
		}
		if d := end - st.at; d > 0 {
			out = append(out, fmt.Sprintf("%s · %s", lbl, elapsed(d)))
			continue
		}
		out = append(out, lbl)
	}
	return out
}

// taskPipeline is which of the coarse pipeline steps the run has reached. It is
// derived from the engine's stable ProgressKind, never from the localised stage
// label: labels differ per locale, and matching on them left the visualizer
// stuck on triage everywhere outside English and Chinese.
type taskPipeline struct {
	route bool
	exec  bool
	judge bool
}

func (tp *taskProgress) pipeline() taskPipeline {
	var p taskPipeline
	for _, st := range tp.stages {
		switch st.kind {
		case askengine.ProgressRoute:
			p.route = true
		case askengine.ProgressExec:
			p.exec = true
		case askengine.ProgressJudge:
			p.judge = true
		}
	}
	return p
}

// renderLive preserves the default signature used by unit tests and delegates
// to renderLiveWithContext with static defaults.
func (tp *taskProgress) renderLive(t theme, loc i18n.Locale, spin string, now time.Time) string {
	return tp.renderLiveWithContext(t, loc, spin, now, 0, nil, 0)
}

func (tp *taskProgress) progressPct() int {
	pipe := tp.pipeline()
	switch {
	case pipe.judge:
		return 85
	case pipe.exec:
		// Advance smoothly inside execution as tool operations accumulate.
		bonus := tp.curTools * 4
		if bonus > 25 {
			bonus = 25
		}
		return 50 + bonus
	case pipe.route:
		return 30
	default:
		return 12
	}
}

func renderBlockBar(t theme, pct, cells int, color lipgloss.TerminalColor) string {
	if cells < 4 {
		cells = 4
	}
	filled := (pct * cells) / 100
	if filled > cells {
		filled = cells
	}
	if filled < 0 {
		filled = 0
	}
	onGlyph := t.glyph("▓", "#")
	offGlyph := t.glyph("░", "-")
	on := strings.Repeat(onGlyph, filled)
	off := strings.Repeat(offGlyph, cells-filled)
	if t.color && on != "" {
		on = lipgloss.NewStyle().Foreground(color).Render(on)
	}
	return on + t.muted.Render(off)
}

func formatPeerSummary(t theme, loc i18n.Locale, peers []core.Task) string {
	if len(peers) < 2 {
		return ""
	}
	running, review := 0, 0
	for _, p := range peers {
		switch p.State {
		case core.StateRunning, core.StateDispatched:
			running++
		case core.StateReview, core.StateWaitingCtx:
			review++
		}
	}
	if running < 2 && review == 0 {
		return ""
	}
	var parts []string
	if running > 0 {
		parts = append(parts, t.accent.Render(i18n.Tf(loc, "tui.viz.peersRunning", "n", strconv.Itoa(running))))
	}
	if review > 0 {
		parts = append(parts, t.warn.Render(i18n.Tf(loc, "tui.viz.peersReview", "n", strconv.Itoa(review))))
	}
	if len(parts) == 0 {
		return ""
	}
	return i18n.T(loc, "tui.viz.peersPrefix") + ": " + strings.Join(parts, " · ")
}

// renderLiveWithContext draws the card while the task runs: a breathing
// pipeline, compact block progress bar, optional swarm-style peer summary,
// current stage carrying the spinner, and a rounded breathing border frame on
// terminals wide enough to hold it cleanly.
func (tp *taskProgress) renderLiveWithContext(t theme, loc i18n.Locale, spin string, now time.Time, animTick int, peers []core.Task, width int) string {
	if tp == nil {
		return ""
	}
	arm := t.glyph("⎿", "\\_")
	tick := t.glyph("✓", "v")
	pipe := tp.pipeline()

	activeStyle := t.accent
	activeColor := t.breathingColor(animTick)
	if t.color {
		if pipe.judge {
			activeColor = lipgloss.Color("#38BDF8")
		}
		activeStyle = lipgloss.NewStyle().Foreground(activeColor).Bold(true)
	}

	var s1, s2, s3, s4 string
	circle := t.glyph("○", "-")
	dot := t.glyph("●", "*")
	arrowPlain := t.glyph(" ══▶ ", " ==> ")
	arrowLive := arrowPlain
	if t.color {
		arrowLive = lipgloss.NewStyle().Foreground(activeColor).Render(arrowPlain)
	}

	l1 := " " + i18n.T(loc, "tui.pipeline.triage")
	l2 := " " + i18n.T(loc, "tui.pipeline.route")
	l3 := " " + i18n.T(loc, "tui.pipeline.exec")
	l4 := " " + i18n.T(loc, "tui.pipeline.judge")

	var flow string
	if pipe.judge {
		s1 = t.success.Render(tick + l1)
		s2 = t.success.Render(tick + l2)
		s3 = t.success.Render(tick + l3)
		s4 = activeStyle.Render(dot + l4)
		flow = s1 + arrowPlain + s2 + arrowPlain + s3 + arrowLive + s4
	} else if pipe.exec {
		s1 = t.success.Render(tick + l1)
		s2 = t.success.Render(tick + l2)
		s3 = activeStyle.Render(dot + l3)
		s4 = t.muted.Render(circle + l4)
		flow = s1 + arrowPlain + s2 + arrowLive + s3 + arrowPlain + s4
	} else if pipe.route {
		s1 = t.success.Render(tick + l1)
		s2 = activeStyle.Render(dot + l2)
		s3 = t.muted.Render(circle + l3)
		s4 = t.muted.Render(circle + l4)
		flow = s1 + arrowLive + s2 + arrowPlain + s3 + arrowPlain + s4
	} else {
		s1 = activeStyle.Render(dot + l1)
		s2 = t.muted.Render(circle + l2)
		s3 = t.muted.Render(circle + l3)
		s4 = t.muted.Render(circle + l4)
		flow = s1 + arrowPlain + s2 + arrowPlain + s3 + arrowPlain + s4
	}

	total := now.Sub(tp.started)
	var sb strings.Builder

	head := t.glyph("⚡", "*") + " " + i18n.T(loc, "tui.task.head")
	sb.WriteString(t.heading.Render(head))
	if tp.title != "" {
		sb.WriteString(" " + t.glyph("·", "-") + " " + tp.title)
	}
	sb.WriteString("\n  " + flow)

	pct := tp.progressPct()
	barCells := 14
	if width > 0 && width < 64 {
		barCells = 8
	}
	progLine := fmt.Sprintf("  %s %s", renderBlockBar(t, pct, barCells, activeColor), t.muted.Render(fmt.Sprintf("%d%%", pct)))
	if peerLine := formatPeerSummary(t, loc, peers); peerLine != "" {
		progLine += "  " + t.muted.Render("·") + "  " + peerLine
	}
	sb.WriteString("\n" + progLine)

	for i, st := range tp.stages {
		last := i == len(tp.stages)-1
		end := total
		if !last {
			end = tp.stages[i+1].at
		}
		mark := t.success.Render(tick)
		if last {
			mark = spin // the stage still running owns the spinner
		}
		lbl := st.label
		tc := st.toolCount
		if last && tp.curTools > 0 {
			tc = tp.curTools
		}
		if tc > 0 {
			lbl += t.muted.Render(i18n.Tf(loc, "tui.task.ops", "n", strconv.Itoa(tc)))
		}
		line := fmt.Sprintf("  %s  %s %s", arm, mark, lbl)
		if d := end - st.at; d > 0 {
			line += t.muted.Render(" · " + elapsed(d))
		}
		sb.WriteString("\n" + line)

		if last && tp.activeTool != "" {
			toolElapsed := total - tp.activeAt
			toolLine := fmt.Sprintf("     %s  %s %s%s", arm, spin, i18n.T(loc, "tui.task.activeOp"), truncate(tp.activeTool, 60))
			if toolElapsed > 0 {
				toolLine += t.muted.Render(" · " + elapsed(toolElapsed))
			}
			sb.WriteString("\n" + toolLine)
		}
	}
	if len(tp.stages) == 0 {
		// Submitted but not yet routed: show the spinner on the header's arm so
		// the card never sits inert waiting for the first milestone.
		label := i18n.T(loc, "tui.task.starting")
		if tp.activeTool != "" {
			label = tp.activeTool
		}
		sb.WriteString(fmt.Sprintf("\n  %s  %s %s", arm, spin, label))
	}
	// The agent's own last words: the difference between "still running" and
	// "hung" during a long task.
	for _, line := range tp.activity {
		sb.WriteString("\n     " + t.muted.Render("· "+line))
	}
	footer := elapsed(total)
	if tp.tokens > 0 {
		label := cliui.HumanCount(tp.tokens)
		if tp.tokensEstimated {
			label = "~" + label
		}
		footer += " · " + label + " tokens"
	}
	footer += " · " + i18n.T(loc, "cli.status.interrupt")
	sb.WriteString("\n" + t.muted.Render(fmt.Sprintf("  (%s)", footer)))

	out := sb.String()
	// Wrap in a compact rounded breathing border only on terminals wide enough
	// to preserve clean alignment without unexpected wrapping.
	if width >= 56 {
		border := lipgloss.RoundedBorder()
		if !t.unicode {
			border = asciiBorder()
		}
		box := lipgloss.NewStyle().Border(border).Padding(0, 1).MaxWidth(width)
		if t.color {
			box = box.BorderForeground(activeColor)
		}
		return box.Render(out)
	}
	return out
}
