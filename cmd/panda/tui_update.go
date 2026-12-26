// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !lite

package main

// Update: the model's event loop. It routes keystrokes by mode and folds engine
// events (delta/reasoning/progress/done) into the in-flight turn. Committed
// output lands in chatHistory; View repaints the whole frame in the alternate
// screen.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/memory"
	projectstore "github.com/Xustalis/OpenPanda/internal/projects"
	"github.com/Xustalis/OpenPanda/internal/sessions"
)

var (
	// SGR mouse full or partial sequence: "<35;20;10M", "[<35;20;10M", "35;20;10M", "20;10M"
	sgrMouseRe = regexp.MustCompile(`^(?:\[?<)?\d+;\d+(?:;\d+)?[Mm]$`)
	// Severed SGR tail starting with semicolon: ";20M", ";123;20M", ";20", ";123;20;"
	sgrMouseTailRe = regexp.MustCompile(`^;\d+(?:;\d+)*(?:[Mm]|;)?$`)
	// Severed SGR head starting with `<` or `[<`: "<35;10", "<35;", "[<35;10", "[<35;", "[<"
	sgrMouseHeadRe = regexp.MustCompile(`^(?:\[?<|<)\d*(?:;\d*)*[Mm]?$`)
	// Concatenated SGR mouse stream: e.g. "<35;1;2M<35;1;3M" or "[<35;1;2M[<35;1;3M"
	sgrMouseStreamRe = regexp.MustCompile(`^(?:\[?<\d+;\d+;\d+[Mm])+$`)

	// Cursor Position Report (CPR): "24;80R", "[24;80R", ";80R"
	cprReportRe = regexp.MustCompile(`^(?:\[\d+|\d+|);\d+R$`)

	// Private mode reports (DECSET/DECRST/DA): "[?1002h", "?1002h", "[?1;2c", "?1;2c", "?1007h"
	privateModeRe = regexp.MustCompile(`^\[?\?\d+(?:;\d+)*[a-zA-Z]$`)

	// Function key / keypad / bracketed paste / tilde residues:
	// "[1~", "1~", "[3~", "3~", "[200~", "200~", "[201~", "201~"
	tildeKeyRe = regexp.MustCompile(`^\[?\d+(?:;\d+)*~$`)
	// Modifier cursor keys: "[1;2A", "1;2A", "[1;5C", "1;5D"
	csiModifierRe = regexp.MustCompile(`^\[?1;\d+[A-Za-z]$`)
	// Window size report: "[8;24;80t", "8;24;80t"
	winSizeReportRe = regexp.MustCompile(`^\[?8;\d+;\d+t$`)
	// Kitty keyboard protocol: "[97u", "97;1u"
	kittyKeyRe = regexp.MustCompile(`^\[?\d+(?:;\d+)*u$`)
	// A modified Enter under the kitty keyboard protocol: CSI 13;mod u, where
	// mod > 1 carries shift(1)/alt(2)/ctrl(4) — "[13;2u" is Shift+Enter. We
	// push the disambiguate flag at startup (see runTUI); terminals that
	// answer send these instead of a bare CR, and any modifier on Enter means
	// "newline, not submit" by the same convention editors use.
	kittyEnterRe = regexp.MustCompile(`^\[?13;\d+u$`)
	// SS3 function keys: "[OP]", "OP", "OQ", "OR", "OS"
	ss3KeyRe = regexp.MustCompile(`^(?:\[O|O)[P-S]$`)
	// OSC responses: "]11;rgb:...", "]10;..."
	oscResponseRe = regexp.MustCompile(`^\]?\d+;.*$`)
)

// isLeakedEscapeFragment reports whether a KeyMsg is an unparsed or split terminal escape
// sequence (e.g. SGR mouse tracking events like "[<65;123;20M" or residues like ";20M",
// cursor position reports like "24;80R", focus reports like "[I", or mode control markers)
// that should be dropped rather than appended into the user input prompt.
func isLeakedEscapeFragment(msg tea.KeyMsg) bool {
	// 1. Check for Alt-prefixed escape starters.
	// When Bubble Tea encounters an unparsed ESC sequence starting with \x1b[, \x1bO, \x1b],
	// it parses \x1b as Alt: true and emits the next byte as a single rune with Alt: true.
	if msg.Alt && len(msg.Runes) == 1 {
		switch msg.Runes[0] {
		case '[', 'O', ']', '?', '<', ';', '~', '\x1b':
			return true
		}
	}

	if msg.Type != tea.KeyRunes {
		return false
	}
	s := string(msg.Runes)
	if len(s) == 0 {
		return false
	}

	// Raw escape character embedded
	if strings.ContainsRune(s, '\x1b') {
		return true
	}

	// Focus reports: "[I", "[O"
	if s == "[I" || s == "[O" {
		return true
	}

	// Any fragment containing "[<" (SGR mouse prefix)
	if strings.Contains(s, "[<") {
		return true
	}

	// SGR mouse full, severed, or stream sequences
	if sgrMouseRe.MatchString(s) || sgrMouseTailRe.MatchString(s) || sgrMouseHeadRe.MatchString(s) || sgrMouseStreamRe.MatchString(s) {
		return true
	}

	// Cursor Position Reports
	if cprReportRe.MatchString(s) {
		return true
	}

	// Private mode reports (e.g. "[?1002h", "?1007h", "?1;2c")
	if strings.HasPrefix(s, "[?") || privateModeRe.MatchString(s) {
		return true
	}

	// Bracketed paste & tilde function keys
	if tildeKeyRe.MatchString(s) {
		return true
	}

	// CSI modifier keys
	if csiModifierRe.MatchString(s) {
		return true
	}

	// Window reports, Kitty keys, SS3 keys, OSC responses
	if winSizeReportRe.MatchString(s) || kittyKeyRe.MatchString(s) || ss3KeyRe.MatchString(s) || oscResponseRe.MatchString(s) {
		return true
	}

	return false
}

// isModifiedEnter reports whether the keystroke is an Enter carrying a
// modifier — the universal "newline, not submit" gesture:
//   - kitty CSI-u: "[13;2u" (shift), "[13;4u" (ctrl), "[13;6u" (shift+ctrl)…
//     — delivered as KeyRunes because bubbletea v1 does not parse CSI-u keys
//   - ESC CR: Alt+Enter, parsed as KeyEnter{Alt:true}
//   - Ctrl+J (LF): the classic fallback, works on every terminal
//
// Plain Enter keeps its "submit" meaning everywhere.
func isModifiedEnter(msg tea.KeyMsg) bool {
	if msg.Type == tea.KeyEnter && msg.Alt {
		return true
	}
	if msg.Type == tea.KeyCtrlJ {
		return true
	}
	return msg.Type == tea.KeyRunes && kittyEnterRe.MatchString(string(msg.Runes))
}

// insertNewline feeds a line break into the prompt textarea and grows the box
// to fit, honouring the 8-row cap used everywhere else the height is set.
func (m *tuiModel) insertNewline() {
	m.ta.InsertString("\n")
	m.ta.SetHeight(min(8, max(1, m.ta.LineCount())))
	m.menu.sync(m.ta.Value(), m.argResolve())
}

func (m tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// A terminal without SGR mouse support answers in X10, whose coordinates
	// travel as bare bytes rather than decimal text. Bubble Tea reads into a
	// fixed 256-byte buffer and treats a short read as an event boundary, so a
	// burst of wheel notches — a trackpad flick is dozens — can end mid-event
	// and strand those bytes in the prompt as literal text. One position comes
	// out as `[- and another as 13M; by shape they are indistinguishable from
	// typing, which is why isLeakedEscapeFragment cannot catch them.
	//
	// The prefix does surface, as an unrecognised CSI, and it is the only handle
	// we get on the event. It says how many bytes the event still owes; swallow
	// exactly those and the coordinates never reach the prompt.
	if m.x10Payload > 0 {
		n, ok := x10PayloadBytes(msg)
		switch {
		case !ok:
			// The event was not split after all, or the stream has moved on.
			// Drop the expectation rather than eat a later keystroke.
			m.x10Payload = 0
		case n <= m.x10Payload:
			m.x10Payload -= n
			return m, nil
		default:
			// More bytes than the event owed: the rest is real typing. Only a
			// KeyRunes message can carry more than one byte, so this is the
			// only shape that gets here.
			k := msg.(tea.KeyMsg)
			k.Runes = k.Runes[m.x10Payload:]
			m.x10Payload = 0
			msg = k
		}
	}
	if m.mouse.captured() && isX10MousePrelude(msg) {
		m.x10Payload = x10PayloadLen
		return m, nil
	}

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		first := !m.ready
		m.width, m.height = msg.Width, msg.Height
		m.ready = true
		// Clamp to the actual available width; a tiny terminal must shed
		// decoration rather than creating a component wider than the screen.
		m.ta.SetWidth(max(1, m.textWidth()-4))
		m.sizeSideInput()
		if first {
			m.refreshProject()
		}
		return m, nil

	case tea.KeyMsg:
		if isModifiedEnter(msg) {
			if m.sideShowing() {
				m.side.ta.InsertString("\n")
				m.side.ta.SetHeight(min(6, max(1, m.side.ta.LineCount())))
				return m, nil
			}
			switch m.mode {
			case modeIdle, modeAsking:
				m.insertNewline()
				return m, nil
			}
			// Everywhere else — pickers, wizard fields, confirmations — a
			// newline is meaningless. A modifier on the Enter key itself
			// (Alt+Enter, kitty CSI-u) degrades to plain Enter; Ctrl+J is not
			// an Enter at all and stays inert outside the text modes (vim
			// muscle memory expects it to move the cursor, not to confirm).
			if msg.Type == tea.KeyCtrlJ {
				return m, nil
			}
			return m.drainAfter(m.onKey(tea.KeyMsg{Type: tea.KeyEnter}))
		}
		if isLeakedEscapeFragment(msg) {
			return m, nil
		}
		return m.drainAfter(m.onKey(msg))

	case tea.MouseMsg:
		return m.drainAfter(m.onMouse(msg))

	case spinner.TickMsg:
		m.animTick++
		// Outside a turn the spinner still has work to do while a model
		// probe or catalogue fetch is in flight in the config surfaces.
		if m.mode != modeAsking && !m.formTesting && !m.formFetching && !m.panelTesting &&
			(m.side == nil || m.side.stream == nil) {
			return m, nil
		}
		var cmd tea.Cmd
		m.sp, cmd = m.sp.Update(msg)
		return m, cmd

	case deltaMsg:
		if m.side != nil && m.side.stream != nil && msg.stream == m.side.stream {
			return m, m.onSideDelta(msg.text)
		}
		if msg.stream == nil || msg.stream != m.stream || msg.stream.detached {
			return m, nil
		}
		return m.onDelta(msg)
	case reasoningMsg:
		if m.side != nil && m.side.stream != nil && msg.stream == m.side.stream {
			m.side.thought = appendReasoning(m.side.thought, msg.text)
			return m, waitForActivity(msg.stream)
		}
		if msg.stream == nil || msg.stream != m.stream || msg.stream.detached {
			return m, nil
		}
		m.thought = appendReasoning(m.thought, msg.text)
		if m.thoughtStarted.IsZero() {
			m.thoughtStarted = time.Now()
		}
		m.lastActivity = time.Now()
		return m, waitForActivity(msg.stream)
	case progressMsg:
		// The side channel has no task of its own, but routing and retry notes
		// still arrive; they belong on its status line, not on the main
		// turn's — the two streams run at once when a turn is in flight.
		if m.side != nil && m.side.stream != nil && msg.stream == m.side.stream {
			if msg.progress.Kind == askengine.ProgressUsage {
				return m, waitForActivity(msg.stream)
			}
			// A tool call is the channel working, not a routing note: name the
			// tool and its subject so the status line says what is being
			// checked instead of only that something is.
			if msg.progress.Kind == askengine.ProgressTool {
				label := msg.progress.Name
				if msg.progress.Detail != "" {
					label += " " + msg.progress.Detail
				}
				m.side.status = i18n.Tf(m.loc, "tui.side.tool", "tool", label)
				// Keep the trace for the note under the answer; dedupe only
				// against the immediately previous call so two reads of the
				// same file in one round still show once.
				if len(m.side.tools) < 24 && (len(m.side.tools) == 0 || m.side.tools[len(m.side.tools)-1] != label) {
					m.side.tools = append(m.side.tools, label)
				}
			} else {
				m.side.status = progressNote(m.loc, msg.progress)
			}
			return m, waitForActivity(msg.stream)
		}
		if msg.stream == nil || msg.stream != m.stream || msg.stream.detached {
			return m, nil
		}
		return m.onProgress(msg)
	case taskRowMsg:
		if msg.stream == nil || msg.stream != m.stream || msg.stream.detached {
			return m, nil
		}
		// Remember which row this turn is running: it stays the default target
		// for an explicit /queue or /inject that names no id. Silence here
		// would leave those commands targeting whatever the picker last opened.
		m.streamTask = msg.taskID
		return m, waitForActivity(msg.stream)
	case questionMsg:
		if msg.stream == nil || msg.stream != m.stream || msg.stream.detached {
			return m, nil
		}
		// The ask goroutine is parked on msg.reply; the card owns the keyboard
		// until the last question is answered or the round is cancelled.
		m.pendingQuestion = newClarifyPrompt(msg.spec, msg.reply)
		m.mode = modeClarifying
		m.ta.Reset()
		m.ta.SetHeight(1)
		return m, waitForActivity(msg.stream)
	case doneMsg:
		if m.side != nil && msg.stream == m.side.stream {
			return m, m.onSideDone(msg)
		}
		return m.onDone(msg)
	case resumedMsg:
		return m.onResumed(msg)
	case watchMsg:
		return m.onWatch(msg)
	case execOutputMsg:
		if msg.exec == nil {
			return m, nil
		}
		// A background exec never owns the screen: its chunks pump the event
		// channel dry (Write blocks on a full buffer) and stay invisible until
		// the done commit folds them into one transcript block.
		if msg.exec.background {
			return m, waitForExec(msg.exec)
		}
		if msg.exec != m.exec || msg.generation != m.execGen {
			return m, nil
		}
		// No accumulation here: commandExec.Write already appended the chunk
		// to the exec's own buffer before emitting this message, and View
		// renders that buffer. A strings.Builder field on the model would be
		// a value copy per Update — writing it twice panics ("illegal use of
		// non-zero Builder copied by value").
		return m, waitForExec(msg.exec)
	case execDoneMsg:
		if msg.exec != nil && msg.exec.background {
			// A mid-turn command finished: fold its echo and output into the
			// transcript without touching the mode — the turn still owns the
			// live region, the exec slot was never taken.
			if m.chatHistory != nil {
				if msg.text != "" {
					m.chatHistory.blocks = append(m.chatHistory.blocks, block{kind: blockUser, body: msg.text})
				}
				if out := strings.TrimSpace(ansi.Strip(commitFrame(msg.output))); out != "" {
					m.chatHistory.blocks = append(m.chatHistory.blocks, block{kind: blockInfo, body: out})
				}
				if msg.err != nil && !errors.Is(msg.err, context.Canceled) {
					m.chatHistory.blocks = append(m.chatHistory.blocks, block{kind: blockError, body: msg.err.Error()})
				}
			}
			m.applyLocale()
			m.refreshProject()
			return m, nil
		}
		if msg.exec == nil || msg.exec != m.exec || msg.generation != m.execGen {
			return m, nil
		}
		// A slash/shell command finished; commit its user echo and captured output
		// to chatHistory and return to modeIdle.
		m.mode = modeIdle
		m.exec = nil
		m.applyLocale()
		m.refreshProject()
		if m.chatHistory != nil {
			if msg.text != "" {
				m.chatHistory.blocks = append(m.chatHistory.blocks, block{kind: blockUser, body: msg.text})
			}
			// The captured stream can carry terminal control sequences (a
			// handler's clear-screen, banner colors): strip them so the frame
			// Bubble Tea repaints is never driven by stray bytes.
			if out := strings.TrimSpace(ansi.Strip(commitFrame(msg.output))); out != "" {
				m.chatHistory.blocks = append(m.chatHistory.blocks, block{kind: blockInfo, body: out})
			}
			if msg.err != nil && !errors.Is(msg.err, context.Canceled) {
				m.chatHistory.blocks = append(m.chatHistory.blocks, block{kind: blockError, body: msg.err.Error()})
			}
		}
		m.scrollOffset = 0
		// Free foreground drains the busy-mode queue: the next queued line
		// submits exactly as if the user had waited for the prompt.
		next, drain := m.drainPending()
		return next, drain
	case editDoneMsg:
		// The editor came back. Its failure is worth a line in the transcript
		// (a mistyped $EDITOR is otherwise silent); a clean exit needs nothing.
		if msg.err != nil {
			return m, m.printBlock(block{kind: blockError, body: msg.err.Error()})
		}
		return m, nil
	case blockCommitMsg:
		return m, nil
	case droppedMsg:
		return m, nil
	case wizardTestMsg:
		if m.mode != modeModelWizard && !(m.mode == modeOnboarding && m.onboardingStep == onboardingStepModelWizard) {
			return m, nil // the user navigated away mid-probe
		}
		m.formTesting = false
		if msg.err == nil {
			// Connectivity proven — persist and activate immediately. The
			// wizard lands back in modeIdle without touching a key, so the
			// busy queue drains through the same dispatch hook.
			return m.drainAfter(m.finalizeWizard())
		}
		m.formTestErr = msg.err.Error()
		return m, nil
	case modelListMsg:
		if m.mode != modeModelWizard && !(m.mode == modeOnboarding && m.onboardingStep == onboardingStepModelWizard) {
			return m, nil // stale fetch — the user moved on
		}
		m.formFetching = false
		if msg.err != nil {
			m.formFetchErr = msg.err.Error()
			return m, nil
		}
		if len(msg.models) == 0 {
			m.formFetchErr = i18n.T(m.loc, "tui.mform.fetchEmpty")
			return m, nil
		}
		items := make([]SelectionItem, len(msg.models))
		for i, id := range msg.models {
			items[i] = SelectionItem{Index: i + 1, ID: id, Title: id}
		}
		sl := NewSelectionList(i18n.T(m.loc, "tui.mform.pickTitle"), items)
		sl.Boxed = true
		sl.FooterHints = i18n.T(m.loc, "tui.wizard.confirmBack")
		// Pre-highlight the current model value when it appears in the list.
		for i, it := range items {
			if it.ID == m.wizardModel {
				sl.Cursor = i
				break
			}
		}
		m.selectionList = sl
		m.formPicking = true
		return m, nil
	case panelTestMsg:
		m.panelTesting = false
		m.panelTestName = msg.alias
		m.panelTestDur = msg.dur
		m.panelTestOK = msg.err == nil
		if msg.err != nil {
			m.panelTestErr = msg.err.Error()
		} else {
			m.panelTestErr = ""
		}
		return m, nil
	case skillsHubIndexMsg:
		if m.mode != modeSkillsHub {
			return m, nil // stale fetch — user left the panel
		}
		return m.onSkillsHubIndex(msg)
	case skillsHubInstallMsg:
		// The install toast commits even if the user navigated away — the
		// skill landed (or failed) either way.
		return m.onSkillsHubInstall(msg)
	}
	return m, nil
}

// wizardTestMsg carries the model form's connectivity probe result back to
// the Update loop (nil error = the endpoint answered).
type wizardTestMsg struct {
	err error
}

// modelListMsg carries a fetched /models catalogue back to the form's picker.
type modelListMsg struct {
	models []string
	err    error
}

// panelTestMsg is the result of the model panel's inline connectivity probe:
// which alias was probed, the outcome, and how long it took.
type panelTestMsg struct {
	alias string
	err   error
	dur   time.Duration
}

// interruptWindow is how long a second Esc/Ctrl-C during a turn counts as
// "quit" rather than a second cancel.
const interruptWindow = time.Second

// transcriptScrollStep is how far one wheel notch — or the arrow key a wheel
// notch becomes under alternate scroll — moves the transcript. Both paths share
// it so scrolling feels identical whether or not the app owns the mouse.
const transcriptScrollStep = 3

// scrollTranscript moves the transcript viewport: positive reads back toward
// older output, negative returns toward the live bottom. Offset 0 is the bottom
// anchor; the far end is clamped here against the content height View last
// published, so an overshoot cannot leave a phantom offset behind that makes the
// next few scroll-downs do nothing (see tuiModel.scrollLimit).
func (m *tuiModel) scrollTranscript(lines int) {
	offset := max(0, m.scrollOffset+lines)
	if m.scrollLimit != nil {
		offset = min(offset, max(0, *m.scrollLimit))
	}
	m.scrollOffset = offset
}

// pageLines is the jump PageUp/PageDown make: half a screen, at least one line,
// with a sane floor for a terminal too short to do arithmetic on.
func (m tuiModel) pageLines() int {
	avail := m.height - 4
	if avail <= 0 {
		avail = 10
	}
	return max(1, avail/2)
}

// arrowScrollLines maps an arrow key to the transcript movement it performs.
// When scrolled up into history (scrollOffset > 0), Up/Down arrows always navigate history.
// When at bottom, select mode maps Up/Down to history scroll.
func (m tuiModel) arrowScrollLines(msg tea.KeyMsg) (int, bool) {
	if m.scrollOffset > 0 {
		switch msg.Type {
		case tea.KeyUp:
			return transcriptScrollStep, true
		case tea.KeyDown:
			return -transcriptScrollStep, true
		}
	}
	if m.mouse.captured() {
		return 0, false
	}
	switch msg.Type {
	case tea.KeyUp:
		return transcriptScrollStep, true
	case tea.KeyDown:
		return -transcriptScrollStep, true
	}
	return 0, false
}

// arrowsScrollHere reports whether the transcript should take Up/Down in the
// chat modes. When scrolled up into history (scrollOffset > 0), arrows always navigate
// history. When at bottom, a single-line draft in select mode gives Up/Down to transcript.
func (m tuiModel) arrowsScrollHere() bool {
	if m.scrollOffset > 0 {
		return true
	}
	if m.mouse.captured() {
		return false
	}
	return m.ta.LineCount() <= 1
}

// onKey dispatches a keystroke according to the current mode.
func (m tuiModel) onKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// ctrl+t/F2 switch who owns the mouse. That is a device toggle rather than an
	// editing key, so it answers in every mode — including mid-turn and while a
	// slash command is running, which is exactly when a user notices that a drag
	// cannot select anything.
	if isMouseToggleKey(msg) {
		return m.toggleMouse()
	}
	// The side channel owns the whole keyboard while it is on screen. Its own
	// handler runs before any mode branch: the main thread's bindings (Esc to
	// interrupt, Ctrl+C to quit) would otherwise fire on the turn the user is
	// not looking at.
	if m.sideShowing() {
		return m.onSideKey(msg)
	}
	// The task rail answers Ctrl+B (and, once open, Alt+arrows and Ctrl+G) in
	// every mode that has a transcript in front of it — the point of the rail
	// is watching a fan-out while it runs, which is exactly when the input is
	// busy or a card is up.
	switch m.mode {
	case modeIdle, modeAsking, modeExec, modeApproving:
		if handled, next, cmd := m.sidebarKey(msg); handled {
			return next, cmd
		}
	}
	if m.mode == modeExec {
		if lines, ok := m.arrowScrollLines(msg); ok && strings.TrimSpace(m.ta.Value()) == "" {
			// Arrow scroll only wins while the draft is empty — once the user
			// is typing, arrows are cursor motion inside the input box.
			m.scrollTranscript(lines)
			return m, nil
		}
		switch msg.Type {
		case tea.KeyCtrlC:
			if m.exec != nil {
				m.exec.cancel()
			}
			return m, nil
		case tea.KeyEsc:
			// Esc clears a draft first — the same two-step it has in asking
			// mode — and only cancels the exec when there is nothing to edit.
			if strings.TrimSpace(m.ta.Value()) != "" {
				m.ta.Reset()
				m.ta.SetHeight(1)
				return m, nil
			}
			if m.exec != nil {
				m.exec.cancel()
			}
			return m, nil
		case tea.KeyEnter:
			// Busy input: the line lands on the pending queue and submits the
			// moment the exec frees the foreground — the queue-drain that
			// keeps mid-run submissions non-blocking.
			if text := strings.TrimSpace(m.ta.Value()); text != "" {
				m.ta.Reset()
				m.ta.SetHeight(1)
				return m.enqueuePending(text)
			}
			return m, nil
		case tea.KeyPgUp:
			m.scrollTranscript(m.pageLines())
			return m, nil
		case tea.KeyPgDown:
			m.scrollTranscript(-m.pageLines())
			return m, nil
		case tea.KeyHome:
			if m.scrollLimit != nil {
				m.scrollTranscript(*m.scrollLimit)
			}
			return m, nil
		case tea.KeyEnd:
			m.scrollOffset = 0
			return m, nil
		default:
			var cmd tea.Cmd
			m.ta, cmd = m.ta.Update(msg)
			m.ta.SetHeight(min(8, max(1, m.ta.LineCount())))
			return m, cmd
		}
	}
	switch msg.Type {
	case tea.KeyCtrlC:
		if m.mode == modeAsking {
			return m.interrupt(false)
		}
		m.quitting = true
		return m, tea.Quit
	case tea.KeyCtrlO:
		m.expandThought = !m.expandThought
		return m, nil
	case tea.KeyCtrlE:
		m.expandHints = !m.expandHints
		return m, nil
	}

	switch m.mode {
	case modeSplash:
		return m.onSplashKey(msg)
	case modeOnboarding:
		return m.handleOnboardingKey(msg)
	case modeList:
		return m.handleListKey(msg)
	case modeModelPanel:
		return m.handleModelPanelKey(msg)
	case modeModelWizard:
		return m.handleModelWizardKey(msg)
	case modeSkillsHub:
		return m.handleSkillsHubKey(msg)
	case modeConfirm:
		return m.onConfirmKey(msg)
	case modeAsking:
		if m.arrowsScrollHere() {
			if lines, ok := m.arrowScrollLines(msg); ok {
				m.scrollTranscript(lines)
				return m, nil
			}
		}
		if msg.Type == tea.KeyPgUp {
			m.scrollTranscript(m.pageLines())
			return m, nil
		}
		if msg.Type == tea.KeyPgDown {
			m.scrollTranscript(-m.pageLines())
			return m, nil
		}
		if msg.Type == tea.KeyHome {
			if m.scrollLimit != nil {
				m.scrollTranscript(*m.scrollLimit)
			}
			return m, nil
		}
		if msg.Type == tea.KeyEnd {
			m.scrollOffset = 0
			return m, nil
		}
		if msg.Type == tea.KeyEsc {
			if strings.TrimSpace(m.ta.Value()) != "" {
				m.ta.Reset()
				m.ta.SetHeight(1)
				return m, nil
			}
			// interrupt(false) drains the pending queue, so Esc on an empty box is
			// the harness-standard "stop, and run what I already queued".
			return m.interrupt(false)
		}
		if msg.Type == tea.KeyEnter {
			if text := strings.TrimSpace(m.ta.Value()); text != "" {
				return m.sendTurnInput(text)
			}
			return m, nil
		}
		// ctrl+x leads with the draft: interrupt the running turn and run this
		// line ahead of anything already queued. It is the explicit "send now"
		// harnesses offer, and it is deliberately NOT alt+enter — that chord is
		// the universal newline (isModifiedEnter) and stealing it would break
		// multi-line prompts to gain nothing.
		if msg.Type == tea.KeyCtrlX {
			if text := strings.TrimSpace(m.ta.Value()); text != "" {
				return m.injectQueued(text)
			}
			return m, nil
		}
		// ctrl+d retracts the line the last Enter queued. It is unbound in
		// asking mode (the textarea does not use it), and it is the honest
		// counterpart of Enter: that one parks the line, this one takes it
		// back before it becomes a turn. The idle binding — quit on an empty
		// box — would be a trap mid-turn, where a stray ctrl+d would kill a
		// running task instead of undoing a keystroke.
		if msg.Type == tea.KeyCtrlD {
			return m.dropLastQueued()
		}
		var cmd tea.Cmd
		m.ta, cmd = m.ta.Update(msg)
		m.ta.SetHeight(min(8, max(1, m.ta.LineCount())))
		return m, cmd
	case modeApproving:
		return m.onApprovalKey(msg)
	case modeClarifying:
		return m.onClarifyKey(msg)
	default:
		return m.onIdleKey(msg)
	}
}

// onSplashKey handles keys on the splash screen overlay.
func (m tuiModel) onSplashKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyCtrlC, tea.KeyEsc:
		m.quitting = true
		return m, tea.Quit
	case tea.KeyRunes:
		switch string(msg.Runes) {
		case "q", "Q":
			m.quitting = true
			return m, tea.Quit
		}
		newM, cmd := m.startFromSplash()
		if tm, ok := newM.(tuiModel); ok && tm.mode == modeIdle {
			var taCmd tea.Cmd
			tm.ta, taCmd = tm.ta.Update(msg)
			return tm, tea.Batch(cmd, taCmd)
		}
		return newM, cmd
	default:
		return m.startFromSplash()
	}
}

// startFromSplash transitions from splash to the model onboarding guide or main idle chat.
func (m tuiModel) startFromSplash() (tea.Model, tea.Cmd) {
	var onboarded, configured, termsCurrent, localeSet bool
	if m.r != nil {
		m.r.readConfig(func(c *config.Config) {
			if c == nil {
				return
			}
			onboarded = c.UI.Onboarded
			configured = modelConfigured(c)
			termsCurrent = c.UI.TermsCurrent()
			localeSet = strings.TrimSpace(c.UI.Locale) != ""
		})
	}
	// Consent is the gate, not wizard completion. `onboarded` is written by
	// the wizard's last step only, so anyone who left it halfway — Ctrl-C, a
	// closed terminal — lost every answer they had already given and was
	// walked through language → terms → approval again on the next launch,
	// and every launch after that. A current consent leaves the wizard
	// nothing to ask that the model guide cannot; a stale one re-opens the
	// license step alone for someone who has signed before.
	if m.r != nil && m.r.cfg != nil && !termsCurrent {
		// Any answer the wizard already recorded means it must not start from
		// the top again: the flags are written by its last step, but the
		// language choice is its first, and a model configured outside the
		// wizard says the same. Without this, someone who closed the wizard
		// halfway is walked through language → terms → approval on every
		// launch — the complaint this gate exists to answer.
		if onboarded || configured || localeSet {
			return m.startTermsReconsent()
		}
		return m.startOnboarding()
	}

	// `onboarded` records that the user saw the model step and chose
	// "Configure Later". Forcing the provider picker again on the next launch
	// contradicted that choice; the welcome banner carries the reminder
	// instead, and /model remains one keystroke away.
	if m.r == nil || m.r.cfg == nil || (!configured && !onboarded) {
		return m.startModelWizard()
	}

	m.mode = modeIdle
	m.scrollOffset = 0
	return m, nil
}

// interrupt answers Esc/Ctrl-C (preempt=false) or Ctrl+X preemption
// (preempt=true) during a turn. It releases this front end from the ask and
// signals cancellation.
//
// Pressing Esc/Ctrl-C twice inside interruptWindow quits. That is the escape
// hatch for the case where nothing can be released at all, and it is what
// keeps a wedged turn from trapping the user in the program. Preemption never
// triggers or arms the double-tap quit window.
func (m tuiModel) interrupt(preempt bool) (tea.Model, tea.Cmd) {
	if !preempt {
		now := time.Now()
		if !m.lastInterrupt.IsZero() && now.Sub(m.lastInterrupt) < interruptWindow {
			m.quitting = true
			return m, tea.Quit
		}
		m.lastInterrupt = now
	}

	if m.stream == nil {
		note := block{kind: blockNote, body: i18n.T(m.loc, "tui.turn.busy")}
		return m, m.printBlock(note)
	}

	m.stream.drop()
	m.mode = modeIdle
	m.stream = nil
	m.resetLive()
	m.ta.Reset()
	m.ta.SetHeight(1)
	m.ta.Placeholder = i18n.T(m.loc, "tui.input.placeholder")
	note := block{kind: blockNote, body: m.th.warn.Render("⏹ ") + i18n.T(m.loc, "tui.turn.stopped")}
	return m.withPending(
		m.turnEnded(),
		m.printBlock(note),
	)
}

// onIdleKey handles input while waiting at the prompt. When the slash-command
// menu is open it steals the navigation keys (arrows/Tab/Enter/Esc); otherwise
// Enter submits, Esc clears the line, Ctrl+D on an empty line quits, and every
// other key edits the textarea (after which the menu re-syncs to the new text).
func (m tuiModel) onIdleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.menu.active {
		if handled, next, cmd := m.onMenuKey(msg); handled {
			return next, cmd
		}
	}
	// While the terminal owns the mouse, alternate scroll turns a wheel notch
	// into Up/Down, so the transcript takes them whenever the input box cannot.
	if m.arrowsScrollHere() {
		if lines, ok := m.arrowScrollLines(msg); ok {
			m.scrollTranscript(lines)
			return m, nil
		}
	}
	switch msg.Type {
	case tea.KeyPgUp:
		m.scrollTranscript(m.pageLines())
		return m, nil
	case tea.KeyPgDown:
		m.scrollTranscript(-m.pageLines())
		return m, nil
	case tea.KeyHome:
		if m.scrollLimit != nil {
			m.scrollTranscript(*m.scrollLimit)
		}
		return m, nil
	case tea.KeyEnd:
		m.scrollOffset = 0
		return m, nil
	case tea.KeyEnter:
		m.scrollOffset = 0
		text := strings.TrimSpace(m.ta.Value())
		if text == "" {
			return m, nil
		}
		return m.submit(text)
	case tea.KeyEsc:
		if m.scrollOffset > 0 {
			m.scrollOffset = 0
			return m, nil
		}
		m.ta.Reset()
		m.menu.close()
		return m, nil
	case tea.KeyCtrlD:
		if strings.TrimSpace(m.ta.Value()) == "" {
			m.quitting = true
			return m, tea.Quit
		}
	}

	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(msg)
	// Grow the input box with its content up to the cap, so multi-line prompts
	// (Ctrl+J inserts a newline) stay fully visible.
	m.ta.SetHeight(min(8, max(1, m.ta.LineCount())))
	// Re-filter the popup against the edited line: it opens on a bare "/token",
	// then follows the argument position — "/lang " lists locale codes, the
	// token under the cursor filters them — and closes on a non-slash line.
	m.menu.sync(m.ta.Value(), m.argResolve())
	return m, cmd
}

// onMouse handles terminal mouse events across all modes. It only fires while
// the app owns the mouse (mouseScroll — see tui_mouse.go); in the default
// mouseSelect the terminal keeps the mouse, so a wheel notch reaches us as an
// arrow key instead and is handled by arrowScrollLines. Wheel gestures here
// scroll the transcript in the chat modes and page the selection in the list
// modes, where scrollOffset has no meaning. Clicks reach the approval options,
// the asking-mode footer buttons, and the slash-menu rows; every one of those
// surfaces also answers its keyboard path (y/n, Esc/Enter, arrows+Tab).
func (m tuiModel) onMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.quitting {
		return m, nil
	}

	// The wheel is handled before the mode gate below, so it stays live even
	// mid-exec. Reading back is exactly what one wants while a long task runs,
	// and the mode's other paths already allow it there: mouseSelect scrolls
	// with Up/Down once the input box is frozen, and PageUp/PageDown work
	// everywhere. Only *clicks* are gated — during exec there is no button on
	// screen to answer, and a stray click must not cancel a running task.
	switch msg.Button {
	case tea.MouseButtonWheelUp, tea.MouseButtonWheelDown:
		// delta is the direction of travel: wheel up reads back, so the chat
		// scroll offset grows and the list highlight moves toward the top.
		delta := transcriptScrollStep
		if msg.Button == tea.MouseButtonWheelUp {
			delta = -transcriptScrollStep
		}
		switch m.mode {
		case modeOnboarding:
			// The terms card is the one onboarding screen taller than the
			// terminal, so the wheel scrolls its clause window there. Every
			// other step is a selection list the wheel pages through
			// (MovePage clamps at both ends).
			if m.onboardingStep == onboardingStepTerms {
				m.scrollTerms(delta)
			} else if len(m.selectionList.Items) > 0 {
				m.selectionList.MovePage(delta, m.selectionPageRows())
			}
		case modeList, modeModelPanel, modeModelWizard, modeSkillsHub:
			// A wheel notch pages the highlight through the list.
			if len(m.selectionList.Items) > 0 {
				m.selectionList.MovePage(delta, m.selectionPageRows())
			}
		default:
			m.scrollTranscript(-delta)
		}
		return m, nil
	}

	if m.mode == modeExec {
		return m, nil
	}

	// Only process left mouse button presses. Ignoring release and motion
	// prevents double-triggering toggle actions (thought preview, stop double-tap).
	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}

	// 1. In modeApproving: a click answers the card only when it lands on one
	// of the two options of the choice row, and a click on the scope row only
	// re-picks the remember scope — never answers. Clicks anywhere else — the
	// transcript above, the card body, the frame — are ignored, so a stray
	// click can never approve an irreversible task.
	if m.mode == modeApproving && m.pending != nil {
		choice, scopeHit := m.approvalHit(msg.X, msg.Y)
		if scopeHit >= 0 {
			m.approvalScope = approvalScopes[scopeHit]
			return m, nil
		}
		switch choice {
		case 0:
			return m.approvePending()
		case 1:
			return m.denyPending()
		}
		return m, nil
	}

	// 2. In modeAsking: clicking [⏹ 停止], [⏎ 注入], or [⌃O 思考]
	if m.mode == modeAsking {
		if hit := m.askingButtonHit(msg.X, msg.Y); hit >= 0 {
			switch hit {
			case 0: // Stop
				return m.interrupt(false)
			case 1: // Steer / Inject
				text := strings.TrimSpace(m.ta.Value())
				if text != "" {
					return m.sendTurnInput(text)
				}
			case 2: // Drop last queued (queue non-empty) or Inject (queue empty), matching hintKeys()
				if len(m.pendingInputs) > 0 {
					return m.dropLastQueued()
				}
				if text := strings.TrimSpace(m.ta.Value()); text != "" {
					return m.injectQueued(text)
				}
				return m, nil
			}
		}
		var cmd tea.Cmd
		m.ta, cmd = m.ta.Update(msg)
		return m, cmd
	}

	// 3. In modeIdle:
	if m.mode == modeIdle {
		// If slash menu is active, clicking on menu rows selects that command or argument
		if m.menu.active && len(m.menu.items) > 0 && m.height > 0 {
			menuOutput := m.menu.render(m.th, max(1, m.textWidth()-4), m.menuRows())
			if menuOutput != "" {
				boxed := m.th.menuBox.Width(max(1, m.textWidth()-2)).Render(menuOutput)
				menuLines := strings.Split(boxed, "\n")
				menuCount := len(menuLines)
				// The popup renders directly above statusRow (at m.frameRows() - 1).
				bottomRow := m.frameRows() - 1
				startRow := bottomRow - menuCount
				if msg.Y >= startRow && msg.Y < bottomRow && msg.X >= 0 {
					lineIdx := msg.Y - startRow
					start := 0
					rows := m.menuRows()
					if m.menu.sel >= rows {
						start = m.menu.sel - rows + 1
					}
					// Line 0 is the card's top border; items fill 1..shown and
					// the overflow hint plus bottom border answer nothing. Only
					// a click on a shown row may pick — landing the index on an
					// item the window is not showing would select invisibly.
					shown := min(rows, len(m.menu.items)-start)
					itemIdx := start + lineIdx - 1
					if lineIdx >= 1 && lineIdx <= shown && itemIdx >= 0 && itemIdx < len(m.menu.items) {
						m.menu.sel = itemIdx
						if m.menu.argMode {
							return m.submit(m.menu.fill())
						}
						return m.submit(m.menu.selected())
					}
				}
			}
		}

		var cmd tea.Cmd
		m.ta, cmd = m.ta.Update(msg)
		return m, cmd
	}

	return m, nil
}

// argResolve adapts the repl's argument resolver for the popup. nil repl (some
// tests) disables argument candidates, leaving command completion intact.
func (m tuiModel) argResolve() argResolver {
	if m.r == nil {
		return nil
	}
	return m.r.argCandidates
}

// onMenuKey handles keystrokes while the slash-command popup is open — over
// command names or, past the first space, over argument candidates. It reports
// handled=false for keys the menu does not claim, so the caller falls through
// to normal editing (typing more of the filter, backspacing, etc.).
func (m tuiModel) onMenuKey(msg tea.KeyMsg) (handled bool, _ tea.Model, _ tea.Cmd) {
	switch msg.Type {
	case tea.KeyUp, tea.KeyCtrlP:
		m.menu.move(-1)
		return true, m, nil
	case tea.KeyDown, tea.KeyCtrlN:
		m.menu.move(1)
		return true, m, nil
	case tea.KeyTab:
		// Complete to the highlighted row and leave a trailing space so the
		// next argument can follow; the re-sync re-opens the popup on the new
		// argument position (or closes it when there is nothing to offer).
		if f := m.menu.fill(); f != "" {
			m.ta.SetValue(f)
			m.menu.sync(m.ta.Value(), m.argResolve())
		}
		return true, m, nil
	case tea.KeyEnter:
		// In command mode Enter runs the highlighted command outright — the
		// discovery path. In argument mode it applies the highlighted
		// candidate to the line and submits that: arrows pick, Enter answers.
		if m.menu.argMode {
			if f := m.menu.fill(); f != "" {
				model, cmd := m.submit(f)
				return true, model, cmd
			}
			return false, m, nil
		}
		if sel := m.menu.selected(); sel != "" {
			model, cmd := m.submit(sel)
			return true, model, cmd
		}
		return false, m, nil
	case tea.KeyEsc:
		// First Esc dismisses the popup but keeps the typed line for editing.
		m.menu.close()
		return true, m, nil
	}
	return false, m, nil
}

// submit acts on one submitted line. Bare words go to the ask engine; "!!"
// repeats the last prompt; "/cmd" routes through submitSlash, which keeps
// state-mutating commands on the Update goroutine (no exec goroutine races the
// View or the task watcher) and sends only read-only, output-producing work
// through the exec pump in tui_exec.go.
func (m tuiModel) submit(text string) (tea.Model, tea.Cmd) {
	m.ta.Reset()
	m.ta.SetHeight(1)
	m.menu.close()
	m.scrollOffset = 0
	text = strings.TrimSpace(text)
	if text == "" {
		return m, nil
	}
	if text == "!!" {
		return m.repeatLastTurn()
	}
	if strings.HasPrefix(text, "/") {
		name, arg := slashParts(text)
		return m.submitSlash(name, arg, text)
	}
	if strings.HasPrefix(text, "!") {
		return m.startExec(text)
	}
	return m.askTurn(text, "")
}

// pendingMax bounds the busy-mode queue. A line beyond it is refused loudly —
// the draft goes back into the input box instead of growing memory forever or
// vanishing into a queue the user can no longer reason about.
const pendingMax = 64

// enqueuePending lands one line on the busy-mode queue and echoes that fact
// into the transcript — the visible half of "it queues, nothing blocks". The
// queue itself drains FIFO from drainPending the moment the foreground frees.
func (m tuiModel) enqueuePending(text string) (tea.Model, tea.Cmd) {
	if len(m.pendingInputs) >= pendingMax {
		m.ta.SetValue(text)
		blk := block{kind: blockError, body: i18n.Tf(m.loc, "tui.queue.full", "n", strconv.Itoa(pendingMax))}
		return m, m.printBlock(blk)
	}
	m.pendingInputs = append(m.pendingInputs, text)
	blk := block{
		kind: blockNote,
		body: m.th.muted.Render("⏵ ") + i18n.Tf(m.loc, "tui.queue.queued", "text", text),
	}
	return m, m.printBlock(blk)
}

// drainPending submits queued lines while the foreground stays free — the
// send half of the queue contract. It pops FIFO and stops as soon as a
// submission claims the foreground (a turn, an exec, a picker) or the queue
// empties; a line that resolves without taking the foreground ("/clear",
// a print-and-done command) lets the next one run immediately rather than
// stranding the queue until some later event.
func (m tuiModel) drainPending() (tuiModel, tea.Cmd) {
	var cmds []tea.Cmd
	for len(m.pendingInputs) > 0 && m.mode == modeIdle && !m.quitting {
		next := m.pendingInputs[0]
		m.pendingInputs = m.pendingInputs[1:]
		nm, cmd := m.submit(next)
		tm, ok := nm.(tuiModel)
		if !ok {
			// A submit that does not come back as this model can never have
			// taken the line: put it back rather than dropping it silently.
			m.pendingInputs = append([]string{next}, m.pendingInputs...)
			break
		}
		m = tm
		cmds = append(cmds, cmd)
	}
	if len(cmds) == 0 {
		return m, nil
	}
	return m, tea.Batch(cmds...)
}

// drainAfter applies the busy-queue drain to any input-handling result: a
// handler that ends in modeIdle — a picker Esc, a dialog answer, a panel
// close — hands the foreground back, and queued lines must follow no matter
// which surface freed it. Centralizing the check at the dispatch sites means
// a future mode cannot forget the queue the way a per-site wrap could.
func (m tuiModel) drainAfter(nm tea.Model, cmd tea.Cmd) (tea.Model, tea.Cmd) {
	tm, ok := nm.(tuiModel)
	if !ok || tm.mode != modeIdle || len(tm.pendingInputs) == 0 {
		return nm, cmd
	}
	next, drain := tm.drainPending()
	return next, tea.Batch(cmd, drain)
}

// withPending appends the queue drain to a terminal path's command set: every
// place a turn or exec hands the foreground back (commit, error, interrupt,
// exec done) wraps its own commands with this so a queued line follows them.
func (m tuiModel) withPending(cmds ...tea.Cmd) (tea.Model, tea.Cmd) {
	nm, drain := m.drainPending()
	if drain == nil {
		return nm, tea.Batch(cmds...)
	}
	return nm, tea.Batch(append(cmds, drain)...)
}

// sendTurnInput is the single routing point for text submitted while a turn
// runs — Enter and the footer button land here identically.
//
//	/cmd, !cmd  — commands never become queued prompts: they either run now as
//	              a background exec or queue when they need the foreground.
//	plain text  — becomes the NEXT turn, parked in the pending queue. Ctrl+X
//	              instead interrupts the running turn and leads with the line.
//
// The line never joins the prompt that is already streaming. That is the rule
// this function exists to hold, and it is what Claude Code, Codex and Devin
// all do: a message sent mid-run is your next message, not an amendment to the
// last one. The old code folded it into the in-flight prompt, which made one
// sentence reach the model twice (inline in the user turn, then again as a
// board line) and rewrote the persisted transcript to say the user had typed
// something they had not.
func (m tuiModel) sendTurnInput(text string) (tea.Model, tea.Cmd) {
	m.ta.Reset()
	m.ta.SetHeight(1)
	if strings.HasPrefix(text, "/") || strings.HasPrefix(text, "!") {
		return m.submitDuringTurn(text)
	}
	return m.enqueuePending(text)
}

// injectQueued is the Ctrl+X gesture: lead with this line. It splices to the
// head of the same queue rather than opening a side channel, so anything typed
// after it keeps its place behind it, and then interrupts — interrupt(true)
// drains the queue without arming or firing double-tap quit, so the line just
// spliced becomes the very next turn.
//
// With no turn in flight there is nothing to preempt: the line is simply
// submitted, which is what the user meant.
func (m tuiModel) injectQueued(text string) (tea.Model, tea.Cmd) {
	text = strings.TrimSpace(text)
	if text == "" {
		return m, nil
	}
	m.ta.Reset()
	m.ta.SetHeight(1)
	if m.stream == nil {
		return m.submit(text)
	}
	if len(m.pendingInputs) >= pendingMax {
		m.ta.SetValue(text)
		blk := block{kind: blockError, body: i18n.Tf(m.loc, "tui.queue.full", "n", strconv.Itoa(pendingMax))}
		return m, m.printBlock(blk)
	}
	m.pendingInputs = append([]string{text}, m.pendingInputs...)
	blk := block{
		kind: blockNote,
		body: m.th.accent.Render("⚡ ") + i18n.Tf(m.loc, "tui.queue.injecting", "text", text),
	}
	nm, interruptCmd := m.interrupt(true)
	return nm, tea.Batch(interruptCmd, m.printBlock(blk))
}

// dropLastQueued retracts the most recently queued line — Ctrl+D's job while a
// turn streams, where the idle binding (quit) would be a trap. Only the tail is
// retractable: the head is already being dispatched the moment the foreground
// frees, so pulling it would race the dispatcher.
func (m tuiModel) dropLastQueued() (tea.Model, tea.Cmd) {
	if len(m.pendingInputs) == 0 {
		return m, m.printBlock(block{kind: blockNote, body: i18n.T(m.loc, "tui.queue.nothing")})
	}
	last := m.pendingInputs[len(m.pendingInputs)-1]
	m.pendingInputs = m.pendingInputs[:len(m.pendingInputs)-1]
	return m, m.printBlock(block{
		kind: blockNote,
		body: i18n.Tf(m.loc, "tui.queue.dropped", "text", last),
	})
}

// submitDuringTurn routes a /cmd or !cmd typed while a turn is live. The
// rule mirrors what the task board does with queue-vs-inject: commands that
// need the foreground — anything that spawns a turn, opens a picker, or
// mutates repl/UI state — join the pending queue; everything else runs NOW
// as a background exec and commits its output into the transcript, because a
// slash command is an immediate ask, not steering text.
func (m tuiModel) submitDuringTurn(text string) (tea.Model, tea.Cmd) {
	if strings.HasPrefix(text, "!") {
		if text == "!!" {
			// "!!" is a repeat — it re-runs the previous prompt as a full turn
			// (submit -> repeatLastTurn), so it needs the foreground exactly
			// like the line it replays. Backgrounding it would either spawn a
			// second concurrent turn or replay through the classic path.
			return m.enqueuePending(text)
		}
		return m.startBGExec(text)
	}
	name, arg := slashParts(text)
	switch name {
	case "quit", "exit":
		m.quitting = true
		return m, tea.Quit
	case "side", "btw":
		// Unlike a picker or a turn-spawning command, the side channel does
		// not need the foreground: it is a second ask worker beside this one,
		// which is exactly what a user wants while a turn is still streaming.
		return m, m.openSide(arg)
	case "clear", "cls", "claer":
		// Visual clear only — safe mid-turn; it never touches the stream.
		if m.chatHistory != nil {
			m.chatHistory.clear()
		}
		return m, tea.ClearScreen
	case "queue", "inject":
		// A note into a task is a store write, not a turn: it runs inline
		// while this turn streams, which is precisely when a user wants it.
		// Backgrounding it would look for a CLI verb that does not exist.
		return m.sendTaskNote(arg, name == "inject")
	case "sandbox":
		// The policy install applies at the next subprocess launch, so a live
		// turn is no reason to defer it — and the mode is exactly what an
		// operator reaches for while something looks wrong.
		return m.runSandbox(arg)
	}
	if m.turnNeedsForeground(name, arg) {
		return m.enqueuePending(text)
	}
	return m.startBGExec(text)
}

// turnNeedsForeground reports whether a slash command cannot run as a
// background exec while a turn is live: it either spawns a turn of its own,
// opens a picker that owns the mode, mutates repl/UI state, or is a
// long-lived stream no transcript commit could ever finish.
func (m tuiModel) turnNeedsForeground(name, arg string) bool {
	switch name {
	case "new", "resume", "fork", "authorize", "project", "pair", "team", "node",
		"ask", "goal", "plan", "spec", "rewind", "edit":
		return true
	case "sessions", "projects", "model":
		return arg == "" // bare opens a picker; an argument prints text
	case "skills", "skill":
		// Bare and "hub" both open the skills panel (submitSlash parity); any
		// other verb is a print.
		return arg == "" || arg == "hub"
	case "lang":
		return arg != "" // a bare "/lang" lists; an argument mutates locale
	case "task":
		return strings.HasPrefix(strings.TrimSpace(arg), "followup")
	case "tasks":
		fields := strings.Fields(arg)
		if len(fields) == 0 {
			return true // bare opens the board picker
		}
		for _, f := range fields {
			if f == "watch" || f == "-w" || f == "clear" {
				return true // a repaint stream never ends; clear needs the card
			}
		}
		return false
	}
	return false
}

// startBGExec runs a command concurrent with the live turn: same dispatch,
// same captured output, but the exec never takes the mode or the m.exec slot —
// its result lands in the transcript on completion.
func (m tuiModel) startBGExec(text string) (tea.Model, tea.Cmd) {
	m.execGen++
	e, cmd := startCommandExec(m.r, text, m.execGen)
	e.background = true
	return m, cmd
}

// slashParts splits "/name arg…" into the command word and its argument. The
// cut is at the first space OR newline so a multiline draft can still carry a
// mode line ("/goal\n<text>"), matching the classic dispatcher's first-word
// rule but forgiving of a Ctrl+J line break.
func slashParts(text string) (name, arg string) {
	body := strings.TrimPrefix(text, "/")
	if i := strings.IndexAny(body, " \n"); i >= 0 {
		return strings.ToLower(body[:i]), strings.TrimSpace(body[i+1:])
	}
	return strings.ToLower(body), ""
}

// submitSlash routes one parsed slash command. Anything that mutates repl or
// terminal state — screen clears, conversation wipes, session binds, project
// switches, standing consent — runs inline on the Update goroutine so it
// cannot interleave with a repainting View or a polling watcher. Everything
// else (listings, reports, one-shot lookups) runs through the exec pump.
func (m tuiModel) submitSlash(name, arg, text string) (tea.Model, tea.Cmd) {
	switch name {
	case "quit", "exit":
		m.quitting = true
		return m, tea.Quit
	case "side", "btw":
		// /side opens the read-only channel beside this thread; /btw is the
		// Claude Code spelling, kept as an alias. It is deliberately available
		// mid-turn — asking a question the main thread should not carry is the
		// whole reason it exists.
		return m, m.openSide(arg)
	case "edit":
		// The editor takes the terminal, so this hands off through ExecProcess
		// rather than running an exec pump.
		return m.editFile(arg)
	case "rewind":
		// Bare opens the picker; "/rewind <turn>" skips straight to the card.
		// Both end at the same confirmation — the argument changes how many
		// keystrokes a rewind costs, never whether it asks.
		if n, err := strconv.Atoi(strings.TrimSpace(arg)); err == nil && n > 0 {
			return m.confirmRewind(n)
		}
		return m.openRewindList()
	case "clear", "cls", "claer":
		// Visual clear only — the conversation survives (/new is the wipe).
		// Blocks vanish from the next frame; ClearScreen forces a repaint so
		// no stale cell lingers on the alternate screen.
		if m.chatHistory != nil {
			m.chatHistory.clear()
		}
		return m, tea.ClearScreen
	case "new":
		return m.newChat()
	case "sessions":
		// Bare opens the picker; an argument is the verb form (`/sessions rm
		// x` — cmdSessions hands it to cmdSession) and must reach dispatch.
		if arg == "" {
			return m.openSessionsList()
		}
	case "projects":
		if arg == "" {
			return m.openProjectsList()
		}
	case "resume":
		return m.resumeSession(arg)
	case "fork":
		return m.forkSession(arg)
	case "model":
		// Bare "/model" opens the picker; an argument is cmdModel business
		// ("test", "add", an alias to switch to) and must reach the handler —
		// intercepting it here swallowed the verb and silently opened the
		// panel instead.
		if arg == "" {
			return m.openModelPanel()
		}
	case "skills", "skill":
		if arg == "" || arg == "hub" {
			return m.openSkillsHub()
		}
	case "ask":
		if arg == "" {
			note := block{kind: blockNote, body: "/ask " + i18n.T(m.loc, "cmd.ask")}
			return m, m.printBlock(note)
		}
		return m.askTurn(arg, "")
	case "goal", "plan":
		message, prompt, err := m.r.modeCommand(name, arg)
		if err != nil {
			return m, m.printBlock(block{kind: blockError, body: err.Error()})
		}
		if prompt != "" {
			return m.askTurn(prompt, "plan")
		}
		return m, m.printBlock(block{kind: blockNote, body: message})
	case "spec":
		if arg == "" {
			note := block{kind: blockNote, body: i18n.Tf(m.loc, "tui.mode.usage", "cmd", "/"+name)}
			return m, m.printBlock(note)
		}
		return m.askTurn(arg, name)
	case "team":
		// Bare opens the roster picker; an argument is applied inline so the
		// status badge and the persisted session/file move together.
		if arg == "" {
			return m.openTeamPicker()
		}
		return m.applyTeamCommand(arg)
	case "node":
		// One-shot pin for the next ask — the terminal twin of the console's
		// node picker. Bare reports the current state.
		msg, err := m.r.nodeCommand(arg)
		if err != nil {
			return m, m.printBlock(block{kind: blockError, body: err.Error()})
		}
		m.nextNode = m.r.nextNodeNow()
		return m, m.printBlock(block{kind: blockNote, body: msg})
	case "project":
		if arg != "" {
			return m.enterProject(arg)
		}
		// Bare "/project" only reports the active pointer — read-only output.
	case "authorize":
		return m.toggleAuthorize()
	case "pair":
		// Bare opens the yes/no card for the newest request; a verb answers
		// without one. It runs inline rather than through the exec pump: the
		// pump cannot raise a card, and this is a store write the daemon's
		// confirm goroutine is already waiting on.
		return m.pairCommand(arg)
	case "sandbox":
		// A config write plus a process-wide policy install, and no
		// `panda sandbox` verb exists for the exec pump to find: inline keeps
		// the TUI and the classic REPL on one code path.
		return m.runSandbox(arg)
	case "lang":
		// A bare "/lang" only lists locales — read-only, fine on exec. With
		// an argument it writes r.loc, which the watcher's tea.Cmd goroutine
		// reads every poll (completionNote → i18n.Tf(r.loc)) — that write
		// belongs on the Update goroutine, plus m.loc must move with it or
		// the UI keeps rendering the old language.
		if arg != "" {
			return m.setLang(arg)
		}
	case "task":
		// "followup" feeds a task's result into a real ask turn — running it
		// on the exec pump would render the streamed answer as raw exec
		// output instead of a live turn, exactly what /ask avoids too.
		if fields := strings.Fields(arg); len(fields) > 0 && fields[0] == "followup" {
			return m.followUpTaskRef(strings.Join(fields[1:], " "))
		}
	case "queue", "inject":
		// The two send modes as first-class commands. No `panda queue` /
		// `panda inject` verb exists, so falling through to the exec pump would
		// dispatch a command that cannot resolve — this is a store write, and it
		// runs inline (see sendTaskNote).
		return m.sendTaskNote(arg, name == "inject")
	case "tasks":
		// "watch" streams the live board through exec; "clear" is destructive
		// and needs a y/N the exec goroutine cannot read — it gets the shared
		// confirm card, and "--yes" answers it ahead of time.
		var rest []string
		watch := false
		clear := false
		yes := false
		for _, f := range strings.Fields(arg) {
			switch f {
			case "clear":
				clear = true
			case "watch", "-w":
				watch = true
			case "-y", "--yes":
				yes = true
			default:
				rest = append(rest, f)
			}
		}
		if clear {
			if yes {
				return m.startExec("/tasks clear --yes")
			}
			return m.confirmTasksClear()
		}
		if watch {
			return m.startExec("/tasks " + strings.Join(append([]string{"watch"}, rest...), " "))
		}
		// The plain board opens as a picker: Enter on a finished task feeds
		// its result back to the model; a state word just narrows the list.
		return m.openTasksList(strings.Join(rest, " "))
	}
	return m.startExec(text)
}

// runSandbox reports or applies sandbox.mode from the TUI. It stays on the
// Update goroutine because the handler persists config.yaml and reinstalls the
// process-wide policy — a store/config write, like /queue's note, not a turn.
func (m tuiModel) runSandbox(arg string) (tea.Model, tea.Cmd) {
	if m.r == nil {
		return m, m.printBlock(block{kind: blockError, body: "panda: " + i18n.T(m.loc, "repl.sandbox.noConfig")})
	}
	msg, err := m.r.sandboxCommand(arg)
	if err != nil {
		return m, m.printBlock(block{kind: blockError, body: "panda: " + err.Error()})
	}
	return m, m.printBlock(block{kind: blockNote, body: msg})
}

// startExec sends one line through the classic dispatch on a worker goroutine.
// Output arrives incrementally and this generation alone owns the completion;
// Esc/Ctrl+C cancels its context without quitting the TUI.
func (m tuiModel) startExec(text string) (tea.Model, tea.Cmd) {
	m.mode = modeExec
	m.execGen++
	exec, cmd := startCommandExec(m.r, text, m.execGen)
	m.exec = exec
	return m, cmd
}

// newChat is "/new": detach from the current thread, clear the pane and the
// legacy bare-conversation file, and let the next prompt open a fresh session
// — the same blank sheet the classic handler spells.
func (m tuiModel) newChat() (tea.Model, tea.Cmd) {
	// Switching threads mid-turn would route the outcome into the new
	// conversation (recordOutcome reads the binding at commit time), so the
	// turn has to settle first.
	if m.mode == modeAsking {
		note := block{kind: blockNote, body: i18n.T(m.loc, "repl.ask.busy")}
		return m, m.printBlock(note)
	}
	if m.r != nil {
		// Detach, don't clear: the thread keeps its history and stays in the
		// console's rail; the next prompt lazily opens a new one.
		m.r.setSess(nil)
		m.r.setConvo(nil)
		// A new conversation starts with no roster and no pending pin —
		// the same blank sheet the console's 新对话 opens.
		_ = m.r.setTeam(nil)
		m.r.setNextNode("")
		m.nextNode = ""
		m.r.clearConvoNow()
	}
	m.team = nil
	// The side channel belonged to the conversation this pane just detached
	// from; it goes with it.
	m.dropSide(false)
	if m.chatHistory != nil {
		m.chatHistory.clear()
	}
	note := block{kind: blockNote, body: i18n.T(m.loc, "repl.new.fresh")}
	return m, tea.Batch(tea.ClearScreen, m.printBlock(note))
}

// resumeSession implements "/resume [id|-]": bare opens the picker, "-"
// detaches back to the bare conversation, and an id binds the session and
// replays its thread into the transcript. The bare convo is left alone —
// binding must not copy session turns into it, or detaching would leak the
// thread into the next bare ask and its persisted file.
func (m tuiModel) resumeSession(arg string) (tea.Model, tea.Cmd) {
	if arg == "" {
		return m.openResumeList()
	}
	if arg == "-" {
		if m.r != nil {
			m.r.setSess(nil)
			m.team = m.r.teamNow()
			m.nextNode = m.r.nextNodeNow()
		}
		note := block{kind: blockNote, body: i18n.T(m.loc, "repl.resume.detached")}
		return m, m.printBlock(note)
	}
	if m.r != nil && m.r.sessionsSt != nil {
		if sess, err := m.r.sessionsSt.Get(arg); err == nil {
			return m.attachSession(sess)
		}
	}
	note := block{kind: blockError, body: i18n.Tf(m.loc, "tui.resume.notFound", "id", arg)}
	return m, m.printBlock(note)
}

// forkSession implements "/fork [n]": split the bound session at turn n
// (default: whole thread) and re-attach to the child. It runs the same store
// + worktree steps as the REPL's cmdFork, then reseeds the transcript through
// attachSession — a truncated fork must drop the parent's tail from view, not
// leave it on screen while the child no longer owns those turns.
func (m tuiModel) forkSession(arg string) (tea.Model, tea.Cmd) {
	fail := func(key string) (tea.Model, tea.Cmd) {
		return m, m.printBlock(block{kind: blockNote, body: i18n.T(m.loc, key)})
	}
	if m.r == nil || m.r.sessionsSt == nil || m.r.sessID() == "" {
		return fail("repl.fork.nosess")
	}
	sid := m.r.sessID()
	parent, err := m.r.sessionsSt.Get(sid)
	if err != nil {
		m.r.setSess(nil)
		return m, m.printBlock(block{kind: blockError, body: i18n.Tf(m.loc, "tui.resume.notFound", "id", sid)})
	}
	at := len(parent.Turns)
	if arg = strings.TrimSpace(arg); arg != "" {
		n, err := strconv.Atoi(arg)
		if err != nil || n < 0 {
			return fail("repl.fork.usage")
		}
		at = n
	}
	child, err := m.r.sessionsSt.Fork(sid, at)
	if err != nil {
		return m, m.printBlock(block{kind: blockError, body: err.Error()})
	}
	// A partial fork still switches to the child — the thread exists and its
	// worktree is at the parent's branch — but the warning rides along so the
	// reader knows the uncommitted files did not all make it.
	var forkWarn *block
	if wt := openWorktreesForSession(m.r.cfg, parent); wt != nil {
		base := "HEAD"
		if parent.Branch != "" {
			base = parent.Branch
		}
		// Fork carries the parent's uncommitted work with the branch.
		path, ferr := wt.Fork(context.Background(), parent.ID, child.ID, base)
		if path != "" {
			_ = m.r.sessionsSt.SetWorktree(child.ID, path, sessions.Branch(child.ID))
			child, _ = m.r.sessionsSt.Get(child.ID)
		}
		if ferr != nil {
			warn := block{kind: blockError, body: i18n.Tf(m.loc, "repl.fork.incomplete", "err", ferr.Error())}
			forkWarn = &warn
		}
	}
	note := block{kind: blockNote, body: i18n.Tf(m.loc, "repl.fork.done", "parent", sid, "id", child.ID, "n", fmt.Sprint(child.ForkIndex))}
	model, cmd := m.attachSession(child)
	if forkWarn != nil {
		return model, tea.Sequence(m.printBlock(*forkWarn), m.printBlock(note), cmd)
	}
	return model, tea.Sequence(m.printBlock(note), cmd)
}

// attachSession binds a session and reseeds the transcript with its thread.
func (m tuiModel) attachSession(sess *sessions.Session) (tea.Model, tea.Cmd) {
	if sess == nil {
		return m, nil
	}
	// The side channel was opened beside a different thread: its snapshot, its
	// transcript and its approval bucket all belong to that one.
	m.dropSide(false)
	if m.r != nil {
		m.r.setSess(sess)
		// The roster is a property of the thread just opened.
		m.team = m.r.teamNow()
		m.nextNode = m.r.nextNodeNow()
	}
	m.mode = modeIdle
	m.seedTranscriptFromSession(sess)
	title := sess.Title
	if title == "" {
		title = shortID(sess.ID)
	}
	note := block{kind: blockNote, body: i18n.Tf(m.loc, "tui.resume.ok", "id", shortID(sess.ID), "title", title)}
	return m, m.printBlock(note)
}

// seedTranscriptFromSession repaints the scrollback from a thread's turns. A
// nil session clears it — the project switch with nothing to resume opens a
// blank sheet rather than leaving the previous project's conversation on
// screen while the next ask runs somewhere else.
func (m tuiModel) seedTranscriptFromSession(sess *sessions.Session) {
	m.seedTranscript(sessionTurnEntries(sess))
}

// sessionTurnEntries adapts a thread to the transcript's turn type. Both the
// launch replay and /resume paint through it, so the two cannot drift.
func sessionTurnEntries(sess *sessions.Session) []entry.Turn {
	if sess == nil {
		return nil
	}
	turns := make([]entry.Turn, 0, len(sess.Turns))
	for _, t := range sess.Turns {
		turns = append(turns, entry.Turn{Role: t.Role, Content: t.Text})
	}
	return turns
}

// seedTranscript repaints the scrollback from one conversation's turns. An
// empty slice clears it; the store-less fallback passes the legacy bare
// conversation so the pane still shows what the next ask will replay.
func (m tuiModel) seedTranscript(turns []entry.Turn) {
	if m.chatHistory == nil {
		return
	}
	m.chatHistory.clear()
	for _, t := range turns {
		switch t.Role {
		case "user":
			m.chatHistory.blocks = append(m.chatHistory.blocks, block{kind: blockUser, body: t.Content})
		case "assistant":
			m.chatHistory.blocks = append(m.chatHistory.blocks, block{kind: blockAnswer, body: t.Content})
		}
	}
}

// reseedProjectConversation rebinds after a project switch and repaints the
// pane from whatever the next ask will actually replay: the new project's
// newest thread, or the legacy bare conversation when there is none.
func (m tuiModel) reseedProjectConversation() {
	if m.r == nil {
		return
	}
	if sess := m.r.rebindProjectConversation(); sess != nil {
		m.seedTranscriptFromSession(sess)
		return
	}
	m.seedTranscript(m.r.convoNow())
}

// enterProject implements "/project <name>" inline: validate, create-then-
// enter like the classic handler, then rebind the engine and reload the
// conversation for the project's own scope — synchronously, so the watcher
// and the context line never see a half-switched pointer.
func (m tuiModel) enterProject(name string) (tea.Model, tea.Cmd) {
	r := m.r
	if r == nil || r.projStore == nil {
		note := block{kind: blockNote, body: i18n.T(m.loc, "cli.project.none")}
		return m, m.printBlock(note)
	}
	name = strings.TrimSpace(name)
	fail := func(err error) (tea.Model, tea.Cmd) {
		return m, m.printBlock(block{kind: blockError, body: err.Error()})
	}
	if name == "-" {
		if err := r.projStore.ClearActive(); err != nil {
			return fail(err)
		}
		r.setProject("")
		r.bindProject()
		m.reseedProjectConversation()
		m.team = r.teamNow()
		m.refreshProject()
		note := block{kind: blockNote, body: i18n.T(m.loc, "cli.project.noActive")}
		return m, m.printBlock(note)
	}
	if err := projectstore.ValidateName(name); err != nil {
		note := block{kind: blockNote, body: i18n.T(m.loc, "repl.project.bad")}
		return m, m.printBlock(note)
	}
	created := false
	if _, err := r.projStore.Get(name); err != nil {
		if _, cerr := r.projStore.EnsureFromName(name); cerr != nil {
			return fail(cerr)
		}
		if r.projects != nil {
			if serr := r.projects.Save(name, memory.MemFile{Limit: r.projects.Limit()}); serr != nil {
				return fail(serr)
			}
		}
		created = true
	}
	if err := r.projStore.SetActive(name); err != nil {
		return fail(err)
	}
	r.setProject(name)
	if pr, err := r.projStore.Get(name); err == nil && r.cfg != nil {
		// UsableWorkDir: entering a row whose tree the breadth rule refuses
		// must not relocate the node's work path onto it — every task would
		// then run with a sandbox root the executor rejects.
		if workDir := pr.UsableWorkDir(); workDir != "" {
			r.mutateConfig(func(c *config.Config) { c.Storage.WorkPath = workDir })
		}
	}
	r.bindProject()
	m.reseedProjectConversation()
	m.team = r.teamNow()
	m.refreshProject()
	body := ""
	if created {
		body = i18n.Tf(m.loc, "repl.project.created", "name", name) + "\n"
	}
	body += i18n.Tf(m.loc, "cli.project.entered", "name", name)
	return m, m.printBlock(block{kind: blockNote, body: body})
}

// repeatLastTurn re-runs the previous user prompt ("!!") through the TUI's own
// ask path — never through the classic repeatLast, which would grab the raw
// terminal for its interrupt watcher.
func (m tuiModel) repeatLastTurn() (tea.Model, tea.Cmd) {
	if m.r != nil {
		if sid := m.r.sessID(); sid != "" && m.r.sessionsSt != nil {
			if s, err := m.r.sessionsSt.Get(sid); err == nil {
				for i := len(s.Turns) - 1; i >= 0; i-- {
					if s.Turns[i].Role == "user" {
						return m.askTurn(s.Turns[i].Text, "")
					}
				}
			}
		}
		convo := m.r.convoNow()
		for i := len(convo) - 1; i >= 0; i-- {
			if convo[i].Role == "user" {
				return m.askTurn(convo[i].Content, "")
			}
		}
	}
	note := block{kind: blockNote, body: i18n.T(m.loc, "repl.bang.none")}
	return m, m.printBlock(note)
}

// toggleAuthorize flips the standing-consent flag inline: the exec path would
// write it on a worker goroutine while contextLine reads it every frame.
func (m tuiModel) toggleAuthorize() (tea.Model, tea.Cmd) {
	if m.r == nil {
		return m, nil
	}
	on := m.r.toggleAuth()
	key := "repl.auth.off"
	if on {
		key = "repl.auth.on"
	}
	return m, m.printBlock(block{kind: blockNote, body: i18n.T(m.loc, key)})
}

// setLang is the TUI's inline "/lang <code>": same switch as the classic
// handler (r.loc + engine + persisted ui.locale) plus m.loc, which is what
// every frame actually renders through. Runs here, not on exec, because the
// write must not race the watcher goroutine reading r.loc.
func (m tuiModel) setLang(arg string) (tea.Model, tea.Cmd) {
	if m.r == nil {
		return m, nil
	}
	loc, ok := matchLocale(arg)
	if !ok {
		return m, m.printBlock(block{kind: blockError,
			body: i18n.Tf(m.loc, "repl.lang.bad", "lang", arg, "list", localeCodes())})
	}
	persistErr := m.r.applyLocale(loc)
	m.applyLocale() // r.loc moved; pull it into m.loc, the theme and the menu
	cmds := []tea.Cmd{m.printBlock(block{kind: blockNote,
		body: i18n.Tf(m.loc, "repl.lang.set", "lang", i18n.LocaleNames[loc])})}
	if persistErr != nil {
		cmds = append(cmds, m.printBlock(block{kind: blockError,
			body: i18n.Tf(m.loc, "repl.lang.persistFail", "err", persistErr.Error())}))
	}
	return m, tea.Batch(cmds...)
}

// askTurn launches one engine turn for prompt with the slash-mode directive
// attached ("" = the classifier decides). It owns every piece of per-turn
// state: transcript echo, file-ref expansion, textarea reset, asking flag.
func (m tuiModel) askTurn(text, mode string) (tea.Model, tea.Cmd) {
	if m.engine == nil {
		if m.r != nil && m.r.engine.Load() != nil {
			m.engine = m.r.engine.Load()
		} else {
			note := block{
				kind: blockError,
				body: i18n.T(m.loc, "tui.error.noModel"),
			}
			return m, m.printBlock(note)
		}
	}

	m.turnMode = mode

	// Echo the prompt into the transcript so the committed conversation reads as
	// a dialogue, then start the ask. The mode banner rides ahead of the echo so
	// the transcript records which lens the answer was produced under.
	cmds := []tea.Cmd{}
	if mode != "" {
		cmds = append(cmds, m.printBlock(block{kind: blockNote, body: i18n.Tf(m.loc, "tui.mode.banner", "mode", mode)}))
	}
	cmds = append(cmds, m.printBlock(block{kind: blockUser, body: text}))

	// @path references become inline file blocks before the prompt leaves the
	// front end, so "explain @main.go" works without pasting the file. The
	// attachment notices are committed as transcript notes rather than printed,
	// which would land inside the frame Bubble Tea is repainting.
	prompt := text
	if m.r != nil {
		var notes []string
		prompt, notes = m.r.expandFileRefsNotes(text)
		for _, n := range notes {
			cmds = append(cmds, m.printBlock(block{kind: blockNote, body: n}))
		}
	}

	history, workDir := m.history(prompt)
	m.pendingPrompt = prompt
	m.turnWorkDir = workDir
	m.mode = modeAsking
	m.ta.Reset()
	m.ta.SetHeight(1)
	m.ta.Placeholder = i18n.T(m.loc, "tui.input.placeholder.running")
	m.started = time.Now()
	m.liveInputTokens, m.liveOutputTokens = 0, 0
	m.lastActivity = time.Time{}
	m.lastInterrupt = time.Time{} // each turn gets a fresh double-tap window
	m.liveAnswerChunks = nil
	m.liveAnswerBytes = 0
	m.thought = nil
	m.thoughtDone = false
	m.thoughtStarted = time.Time{}
	m.note = ""
	// The turn reports its own outcome, so the out-of-band watcher holds its
	// tongue until it commits (mirrors the classic loop's setAsking).
	//
	// A repl built without one (some tests) cannot report that it is busy and
	// asks without standing consent, which the approval gate turns into an
	// on-request refusal like any other.
	if m.r != nil {
		m.r.setAsking(true)
	}
	authorize := m.r != nil && m.r.authorized()
	sessID := ""
	if m.r != nil {
		sessID = m.r.sessID()
	}

	// A /node pin belongs to exactly this turn; the status row drops the badge
	// as the turn starts.
	node := m.r.takeNextNode()
	m.nextNode = ""
	stream, pump := startAsk(m.engine, history, prompt, workDir, sessID, m.r.teamForAsk(), node, authorize, mode)
	m.stream = stream
	return m, tea.Batch(append(cmds, m.sp.Tick, pump)...)
}
