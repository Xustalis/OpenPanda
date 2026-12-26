// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !lite

package main

// Turn handlers: how the model folds streamed events into the in-flight turn and
// commits the finished turn to the transcript. Kept apart from the keystroke
// routing in tui_update.go so each file reads as one concern.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/cliui"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	projectstore "github.com/Xustalis/OpenPanda/internal/projects"
)

// onDelta appends one streamed answer chunk. The first answer text also closes
// the thought: reasoning precedes the answer on reasoning models, so once prose
// starts, the thought block is committed to the transcript (folded or expanded
// per the current Ctrl+O state) and the answer streams live below it.
func (m tuiModel) onDelta(msg deltaMsg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	m.lastActivity = time.Now()
	if !m.thoughtDone {
		m.thoughtDone = true
		if len(m.thought) > 0 {
			tb := block{kind: blockThought, thoughtLines: m.thought}
			cmds = append(cmds, m.printBlock(tb))
		}
	}
	if msg.text != "" {
		m.liveAnswerChunks = append(m.liveAnswerChunks, msg.text)
		m.liveAnswerBytes += len(msg.text)
	}
	cmds = append(cmds, waitForActivity(msg.stream))
	return m, tea.Batch(cmds...)
}

// onProgress folds one lifecycle event into the turn. A task/plan event opens the
// delegated-task card (committing any thought that led to the delegation, the way
// the first answer delta does); the routing/exec/judge milestones that follow
// advance that card's trail. The note is kept either way, for the status line on
// turns that never delegate.
func (m tuiModel) onProgress(msg progressMsg) (tea.Model, tea.Cmd) {
	p := msg.progress
	now := time.Now()
	m.lastActivity = now
	// Usage is a counter update, not a phase: it must not overwrite the status
	// note or advance the task card's trail.
	if p.Kind == askengine.ProgressUsage {
		m.liveInputTokens, m.liveOutputTokens = p.InputTokens, p.OutputTokens
		m.liveTokensEst = p.Estimated
		if m.liveTask != nil {
			m.liveTask.tokens = m.liveInputTokens + m.liveOutputTokens
			m.liveTask.tokensEstimated = p.Estimated
		}
		return m, waitForActivity(msg.stream)
	}
	label := progressNote(m.loc, p)
	if p.Kind != askengine.ProgressAgentText {
		m.note = label
	}

	var cmds []tea.Cmd
	switch p.Kind {
	case askengine.ProgressTask, askengine.ProgressPlan:
		if !m.thoughtDone {
			m.thoughtDone = true
			if len(m.thought) > 0 {
				tb := block{kind: blockThought, thoughtLines: m.thought}
				cmds = append(cmds, m.printBlock(tb))
			}
		}
		m.liveTask = newTaskProgress(p.Name, now, m.loc)
		// Carry whatever usage already arrived before the card opened.
		m.liveTask.tokens = m.liveInputTokens + m.liveOutputTokens
		m.liveTask.tokensEstimated = m.liveTokensEst
	case askengine.ProgressTool:
		if m.liveTask != nil {
			m.liveTask.recordTool(label, now)
		}
	case askengine.ProgressAgentText:
		// The delegated agent's own output: it belongs under the task card,
		// not on the engine's status line.
		if m.liveTask != nil {
			m.liveTask.say(p.Detail)
		}
	case askengine.ProgressModel, askengine.ProgressRetry, askengine.ProgressOffline, askengine.ProgressClarify:
		// A model retry, outage wait, or clarify prompt belongs on the status
		// line only — folding it into the delegated-task card's trail would
		// masquerade as a lifecycle stage.
	default:
		if m.liveTask != nil {
			m.liveTask.advance(p.Kind, label, now)
		}
	}
	cmds = append(cmds, waitForActivity(msg.stream))
	return m, tea.Batch(cmds...)
}

// onDone commits the finished turn. It records the exchange into conversation
// memory, then pushes the answer / task / plan / error block into the transcript
// and clears the live region. A tier-2 task parked for approval switches the
// model into approving mode instead of committing.
func (m tuiModel) onDone(msg doneMsg) (tea.Model, tea.Cmd) {
	// An ask the user stopped waiting on still finishes — releasing the front
	// end never stopped the work. The watcher announces that outcome, since
	// turnEnded re-armed it when the turn was detached; committing here as
	// well would print the same result twice.
	if msg.stream == nil || msg.stream != m.stream || msg.stream.detached {
		return m, nil
	}
	m.mode = modeIdle
	m.stream = nil
	// The turn is over: a note staged against it can no longer be promoted
	// (its task row, if any, has run past the round the steer would lead), and
	// the next mid-turn Enter must start a fresh queue rather than escalating
	// stale text. The board row itself stays — it is durable and may still be
	// read by the task's next round.
	m.streamTask = ""

	if msg.err != nil {
		// A user-initiated cancel (Esc / Ctrl+C mid-stream) surfaces as a context
		// error; that is a quiet "interrupted" note, not a red failure block —
		// but the streamed prose stays. The reply is not coming back (the ask
		// was cancelled, not requeued), so dropping it would erase everything
		// the user had already read.
		done := m.turnEnded()
		prompt := m.pendingPrompt
		// Whatever had already streamed is work the user watched arrive. A
		// transport drop or a provider error must not make it vanish: commit it
		// as an answer block labelled partial, then report the failure beneath.
		streamed := m.liveAnswerText()
		partial := strings.TrimSpace(streamed)
		m.resetLive()
		if errors.Is(msg.err, context.Canceled) {
			if strings.TrimSpace(streamed) != "" {
				blk := block{kind: blockAnswer, body: streamed}
				return m.withPending(done, m.printBlock(blk))
			}
			note := block{kind: blockNote, body: i18n.T(m.loc, "repl.interrupted")}
			return m.withPending(done, m.printBlock(note))
		}
		if partial != "" && m.chatHistory != nil {
			// Appended directly rather than through printBlock: printBlock
			// returns a command, and two batched commands may run in either
			// order — the error could land above the text it truncated.
			m.chatHistory.blocks = append(m.chatHistory.blocks, block{
				kind: blockAnswer,
				body: partial,
				meta: i18n.T(m.loc, "tui.answer.partial"),
			})
		}
		blk := block{kind: blockError, body: msg.err.Error()}
		// A classified model failure carries its kind + provider detail into
		// the block, which renders a foldable troubleshooting tail under the
		// headline (ctrl+e) instead of leaving the user alone with "HTTP 429".
		var ce *entry.ClassifyError
		if errors.As(msg.err, &ce) {
			blk.errKind = ce.Kind
			blk.errDetail = ce.Detail
		}
		// Pair the persisted user turn with the failure (same guard as the
		// classic loop): a thread left dangling on a user turn 400s on its
		// every following ask. prompt was captured before resetLive, which
		// clears pendingPrompt — passing the field itself would silently
		// drop the bare-mode pair.
		if m.r != nil {
			m.r.recordErrorTurn(prompt, msg.err)
		}
		return m.withPending(done, m.printBlock(blk))
	}
	// A queued submission drains only when the foreground is truly free — an
	// approval card still owns it, so the pending line waits for the answer
	// and drains on the resumed commit instead.
	if msg.err != nil {
		done := m.turnEnded()
		m.resetLive()
		return m.withPending(done, m.printBlock(block{kind: blockError, body: msg.err.Error()}))
	}
	out := msg.out
	if out != nil && out.NeedsApproval && out.Approval != nil {
		// The watcher stays quiet while the card is up: the parked task's own
		// "review" state is what the card is showing.
		return m.enterApproval(out, m.turnWorkDir)
	}
	return m.commit(out)
}

// enterApproval parks a NeedsApproval result on the approval card: the human
// gate holds the turn open until a keypress answers it (View renders the card;
// onApprovalKey handles the keys). workDir is where an approve's resume runs —
// the ask's tree for a turn-raised gate, the resume's own tree for a chained
// plan gate.
func (m tuiModel) enterApproval(out *askengine.Result, workDir string) (tea.Model, tea.Cmd) {
	m.pending = out
	m.pendingWorkDir = workDir
	m.mode = modeApproving
	m.approvalSel = 1 // arrows + Enter start on deny, the [y/N] safe default
	m.approvalScope = out.Approval.Scope
	if m.approvalScope == "" {
		m.approvalScope = projectstore.ScopeSession
	}
	return m, nil
}

// onResumed commits the outcome of a ResumeApproved re-run.
func (m tuiModel) onResumed(msg resumedMsg) (tea.Model, tea.Cmd) {
	if msg.stream == nil || msg.stream != m.stream || msg.stream.detached {
		return m, nil
	}
	m.mode = modeIdle
	m.stream = nil
	m.pending = nil
	resumeWorkDir := m.pendingWorkDir
	m.pendingWorkDir = ""
	if msg.err != nil {
		done := m.turnEnded()
		m.resetLive()
		return m.withPending(done, m.printBlock(block{kind: blockError, body: msg.err.Error()}))
	}
	out := msg.out
	// A resumed plan stage can surface the NEXT parked stage — the follow
	// chained inside startResume ends at the human gate again. The same card
	// answers it; commit would have rendered the gate as a finished turn.
	if out != nil && out.NeedsApproval && out.Approval != nil {
		return m.enterApproval(out, resumeWorkDir)
	}
	return m.commit(out)
}

// turnEnded releases the out-of-band watcher and hands back the command that
// absorbs this turn's terminal states into its baseline, so a task the turn just
// finished is reported once — by the turn — and not again by the watcher.
func (m tuiModel) turnEnded() tea.Cmd {
	if m.r == nil {
		return nil
	}
	m.r.setAsking(false)
	return absorbBaseline(m.r)
}

// commit records the turn into conversation memory and pushes its result block
// into the transcript, clearing the live region. Persistence goes through the shared
// repl helper, so a turn taken inside a /resume'd session lands in that thread
// (and a spawned task is bound to it) exactly as the classic loop would.
func (m tuiModel) commit(out *askengine.Result) (tea.Model, tea.Cmd) {
	done := m.turnEnded()
	if out == nil {
		m.resetLive()
		return m.withPending(done)
	}
	if m.r != nil {
		m.r.recordOutcome(context.Background(), m.pendingPrompt, out)
	}
	blk := resultBlock(out, m.liveAnswerText(), m.loc)
	// A parked clarification is the one outcome the transcript cannot answer
	// by being read: carry the question into the block, and — when the agent
	// offered bounded choices — open the same choice card the running turn
	// uses. Answering it resumes the task through the approval path.
	if q := strings.TrimSpace(out.Question); q != "" {
		if out.QuestionSpec != nil {
			if blk.body == "" {
				blk.body = q
			} else {
				blk.body += "\n\n" + q
			}
			m.pendingQuestion = &clarifyPrompt{
				spec:    *out.QuestionSpec,
				picked:  map[string]bool{},
				taskID:  out.TaskID,
				planID:  out.PlanID,
				workDir: m.turnWorkDir,
			}
			m.mode = modeClarifying
		} else {
			hint := i18n.Tf(m.loc, "cli.ask.question.hint", "id", out.TaskID)
			if blk.body == "" {
				blk.body = q + "\n" + hint
			} else {
				blk.body += "\n\n" + q + "\n" + hint
			}
		}
	}
	// A delegated turn carries its card's title and stage trail into the
	// transcript, so the committed block records the same route/exec/judge
	// evidence the live card showed rather than just the final output.
	if blk.kind == blockTask && m.liveTask != nil {
		blk.title = m.liveTask.title
		blk.stages = m.liveTask.trail(time.Since(m.liveTask.started))
	}
	m.resetLive()
	if blk.body == "" && blk.kind == blockAnswer {
		return m.withPending(done)
	}
	return m.withPending(done, m.printBlock(blk))
}

// resultBlock turns an engine Result into the transcript block for its kind.
// liveAnswer is the streamed text already accumulated (used for answers so the
// committed block matches exactly what streamed).
func resultBlock(out *askengine.Result, liveAnswer string, loc i18n.Locale) block {
	b := buildResultBlock(out, liveAnswer, loc)
	if review := proposalReview(loc, out, b.body); review != "" {
		b.body = strings.TrimSpace(b.body + "\n\n" + review)
	}
	// Stamp the row id once here rather than at each of the five construction
	// sites: every task block is addressable by id, and the rail's locate
	// action reads exactly that.
	if b.kind == blockTask {
		b.taskRef = out.TaskID
		b.files = out.FilesChanged
		if isTerminalState(out.TaskState) {
			b.taskState = out.TaskState
		} else if out.OK {
			b.taskState = "done"
		}
	}
	return b
}

func buildResultBlock(out *askengine.Result, liveAnswer string, loc i18n.Locale) block {
	switch out.Kind {
	case "task":
		meta := ""
		if out.TaskID != "" && out.TaskState != "" {
			meta = i18n.Tf(loc, "repl.ask.task", "id", out.TaskID, "state", out.TaskState)
		}
		appendCostMeta := func(base string) string {
			cm := resultCostMeta(out)
			if cm == "" {
				return base
			}
			if base == "" {
				return cm
			}
			return base + " · " + cm
		}
		if report := strings.TrimSpace(out.Answer); report != "" {
			body := report
			// Only a result with failure evidence gets the exit line: a task
			// that never failed (queued, parked, released) carries OK=false
			// and an empty stderr, and "exit 0: " under a fine report reads
			// as a failure that never happened.
			if !out.OK && (out.ExitCode != 0 || strings.TrimSpace(out.Stderr) != "") {
				body += fmt.Sprintf("\nexit %d: %s", out.ExitCode, strings.TrimSpace(out.Stderr))
			}
			if out.TaskID != "" && out.TaskState != "" {
				meta = i18n.Tf(loc, "repl.ask.taskReport", "id", out.TaskID, "state", out.TaskState)
			}
			return block{kind: blockTask, ok: out.OK, body: body, meta: appendCostMeta(meta), agent: out.Agent, model: out.Model, injected: out.Injected, executor: out.Executor, routeFallback: out.RouteFallback, verification: out.Verification}
		}
		if summary := strings.TrimSpace(out.Report); summary != "" {
			// The LLM summary is the whole display, matching the classic REPL:
			// it prints the summary and stops. Appending the raw stdout here
			// buried the readable report under a wall of execution log.
			return block{kind: blockTask, ok: out.OK, body: summary, meta: appendCostMeta(meta), agent: out.Agent, model: out.Model, injected: out.Injected, executor: out.Executor, routeFallback: out.RouteFallback, verification: out.Verification}
		}
		if out.OK {
			// When no LLM summary was generated (queue-parked, budget-cut, summarizer
			// degraded), fall back to the cleaned agent output so the user sees the
			// actual work result rather than a blank note.
			if log := cleanedTaskLog(loc, out.Stdout); log != "" {
				return block{kind: blockTask, ok: true, body: log, meta: appendCostMeta(meta), agent: out.Agent, model: out.Model, injected: out.Injected, executor: out.Executor, routeFallback: out.RouteFallback, verification: out.Verification}
			}
			body := i18n.T(loc, "tui.task.noSummary")
			if out.TaskID != "" {
				body += " " + i18n.Tf(loc, "tui.task.rawLogHint", "id", out.TaskID)
			}
			return block{kind: blockTask, ok: true, body: body, meta: appendCostMeta(meta), agent: out.Agent, model: out.Model, injected: out.Injected, executor: out.Executor, routeFallback: out.RouteFallback, verification: out.Verification}
		}
		// Failure keeps its exit evidence, with a runaway stderr tail-capped
		// so a noisy command cannot flood the transcript.
		return block{kind: blockTask, ok: false, body: fmt.Sprintf("exit %d: %s", out.ExitCode, cleanedTaskLog(loc, out.Stderr)), meta: appendCostMeta(meta), agent: out.Agent, model: out.Model, injected: out.Injected, executor: out.Executor, routeFallback: out.RouteFallback, verification: out.Verification}
	case "plan":
		// A plan that failed to start has no board to follow and no stages, so
		// its summary line would read "plan  · 0 stages" — a failure rendered
		// as a success. A non-empty board means the engine followed the plan
		// to a stage's failure: surface that, not "could not start".
		if !out.OK && len(out.PlanStages) == 0 {
			return block{kind: blockError, body: i18n.Tf(loc, "cli.plan.failed", "err", out.Stderr)}
		}
		board := planChecklist(out, loc)
		if !out.OK {
			return block{kind: blockError, body: i18n.Tf(loc, "cli.plan.stageFailed", "err", out.Stderr) + "\n" + board}
		}
		if out.Answer != "" {
			return block{kind: blockAnswer, body: board + "\n\n" + out.Answer, meta: resultCostMeta(out)}
		}
		return block{kind: blockInfo, body: board}
	default: // answer
		// Whatever the live stream withheld still lands: the parsed Answer
		// is the model's full reply, so the committed block reconciles the
		// accumulated deltas against it instead of trusting that "something
		// streamed" means "everything streamed".
		body := liveAnswer
		switch tail := answerTail(liveAnswer, out.Answer); {
		case tail == "":
		case body == "":
			body = tail
		case tail == out.Answer:
			body += "\n" + tail // divergent replay: keep both, visually separated
		default:
			body += tail // strict suffix: seamless continuation of the stream
		}
		body = strings.TrimSpace(body)
		if note := strings.TrimSpace(out.Note); note != "" {
			body = note + "\n" + body
		}
		return block{kind: blockAnswer, body: body, meta: resultCostMeta(out)}
	}
}

// taskLogMaxLines caps the degraded raw-output fallback: without an LLM
// summary the transcript shows the log's tail, which is where the outcome
// lands, rather than every line the agent ever printed.
const taskLogMaxLines = 40

// cleanedTaskLog makes a raw agent log presentable for the transcript: ANSI
// artefacts stripped, trailing blank lines dropped, and an over-long log cut
// to its last taskLogMaxLines lines behind a note counting the elided ones.
// The note is localized, so it takes the turn's locale.
func cleanedTaskLog(loc i18n.Locale, stdout string) string {
	text := ansi.Strip(strings.TrimRight(stdout, "\n"))
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	if len(lines) <= taskLogMaxLines {
		return text
	}
	elided := len(lines) - taskLogMaxLines
	note := i18n.Tf(loc, "tui.task.logElided",
		"total", strconv.Itoa(len(lines)), "shown", strconv.Itoa(taskLogMaxLines))
	return note + "\n" + strings.Join(lines[elided:], "\n")
}

func resultCostMeta(out *askengine.Result) string {
	if out == nil {
		return ""
	}
	var parts []string
	// The meta line leads with the serving model — on an answer it is the
	// model that wrote the text; on a task it is the entry model that
	// classified it (the agent's own model rides the execBy arm instead).
	if out.EntryModel != "" {
		parts = append(parts, out.EntryModel)
	}
	if out.Latency > 0 {
		parts = append(parts, cliui.HumanDuration(out.Latency))
	}
	tok := out.Tokens()
	if tok > 0 {
		parts = append(parts, cliui.HumanCount(tok)+" tokens")
	}
	if out.Cost > 0 {
		parts = append(parts, fmt.Sprintf("($%.4f)", out.Cost))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}

// planChecklist preserves the last reported state of each stage in the transcript.
func planChecklist(out *askengine.Result, loc i18n.Locale) string {
	var b strings.Builder
	b.WriteString(planSummaryLine(out))
	for _, stage := range out.PlanStages {
		mark := "◌"
		plain := "o"
		switch stage.State {
		case core.StateDone:
			mark, plain = "✓", "x"
		case core.StateRunning, core.StateDispatched:
			mark, plain = "◔", "*"
		case core.StateFailed:
			mark, plain = "✗", "!"
		case core.StateExpired, core.StateCancelled:
			mark, plain = "⊘", "-"
		case core.StateReview, core.StateWaitingCtx:
			mark, plain = "◐", "?"
		}
		if isLinuxConsole() {
			mark = plain
		}
		title := stage.Title
		if title == "" {
			title = stage.StageID
		}
		fmt.Fprintf(&b, "\n%s %s · %s", mark, title, stateWord(loc, stage.State))
	}
	return b.String()
}

// planSummaryLine is the one-line commit for a plan result: what it is, and
// where the follow ended — all stages done, a stage parked for a human, or
// the watch detached with work still running.
func planSummaryLine(out *askengine.Result) string {
	s := fmt.Sprintf("plan %s · %d stages · %s", out.PlanID, len(out.PlanStages), out.PlanGoal)
	switch planBoardState(out.PlanStages) {
	case "done":
		return s + " · done"
	case "awaiting":
		return s + " · awaiting approval"
	default:
		return s
	}
}

// approvalScopes is the card's remember-scope axis in display order: the
// scope row renders them left to right, and the 1/2/3 hotkeys index it.
var approvalScopes = []string{
	projectstore.ScopeOnce,
	projectstore.ScopeSession,
	projectstore.ScopeProject,
}

// onApprovalKey handles the tier-2 approval card: y approves (resume the task
// authorized), n/Esc denies and commits a note. The arrows move the focus
// between the two choices and Enter answers the focused one, so the card can
// be answered without leaving the navigation keys — the y/n hotkeys remain.
// 1/2/3 (or o/s/p) pick the remember scope the answer is stored under.
func (m tuiModel) onApprovalKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// The card only renders while pending is set, but Update sees every
	// keystroke, so guard the dereference instead of trusting the mode flag to
	// stay in step with the field.
	if m.pending == nil || m.pending.Approval == nil {
		m.mode = modeIdle
		return m, nil
	}
	switch strings.ToLower(msg.String()) {
	case "y":
		return m.approvePending()
	case "n", "esc":
		return m.denyPending()
	case "1", "o":
		m.approvalScope = projectstore.ScopeOnce
		return m, nil
	case "2", "s":
		m.approvalScope = projectstore.ScopeSession
		return m, nil
	case "3", "p":
		m.approvalScope = projectstore.ScopeProject
		return m, nil
	case "up", "down", "left", "right":
		// Two choices: any arrow hops to the other one. Holding a key
		// toggles between them, which is the honest reading of a
		// two-option picker.
		m.approvalSel = 1 - m.approvalSel
		return m, nil
	case "enter":
		if m.approvalSel == 0 {
			return m.approvePending()
		}
		return m.denyPending()
	}
	return m, nil
}

// rememberApproval writes the card's answer into the selected scope and
// returns a transcript note when one was stored ("" for "once" or no engine).
// A project-scope answer without a project context degrades to the session
// scope rather than silently writing nothing.
func (m tuiModel) rememberApproval(approved bool) string {
	if m.engine == nil || m.pending == nil || m.pending.Approval == nil {
		return ""
	}
	req := m.pending.Approval
	scope := m.approvalScope
	if scope == "" {
		scope = projectstore.ScopeSession
	}
	if scope == projectstore.ScopeOnce {
		return ""
	}
	if scope == projectstore.ScopeProject && req.Project == "" {
		scope = projectstore.ScopeSession
	}
	decision := projectstore.DecisionDeny
	if approved {
		decision = projectstore.DecisionApprove
	}
	sess := ""
	if m.r != nil {
		sess = m.r.sessID()
	}
	if err := m.engine.RememberApproval(sess, req.Project, scope, decision); err != nil {
		return ""
	}
	return i18n.Tf(m.loc, "repl.approval.remembered", "decision", decision, "scope", scope)
}

// approvePending answers the approval card with yes: the parked task resumes
// authorized, in the worktree this turn was running in.
func (m tuiModel) approvePending() (tea.Model, tea.Cmd) {
	req := m.pending.Approval
	note := m.rememberApproval(true)
	m.mode = modeAsking
	m.started = time.Now()
	m.liveInputTokens, m.liveOutputTokens = 0, 0
	m.liveTokensEst = false
	m.lastActivity = time.Time{}
	m.lastInterrupt = time.Time{} // the re-run gets its own double-tap window
	// Resume in the tree the card was raised for. A task started inside a
	// /resume'd session must not silently re-run under the engine's default
	// work path — for an irreversible task that is the wrong directory, not
	// merely a cosmetic difference. An out-of-band task (watcher-raised card)
	// carries no session tree, and an empty workDir keeps its persisted one.
	// A stage parked inside a plan resumes the pipeline, not just the task:
	// pass the plan id (the plan result carries it; so does the synthesized
	// watcher card for a stage row) so the resume stream re-enters the stage
	// watch and the next parked stage or verdict lands back on this turn.
	stream, pump := startResume(m.engine, req.TaskID, m.pending.PlanID, m.pendingWorkDir)
	m.stream = stream
	cmds := []tea.Cmd{m.sp.Tick, pump}
	if note != "" {
		cmds = append(cmds, m.printBlock(block{kind: blockNote, body: note}))
	}
	return m, tea.Batch(cmds...)
}

// denyPending answers the approval card with no: the task stays in review and
// a note says how to run it later.
func (m tuiModel) denyPending() (tea.Model, tea.Cmd) {
	id := m.pending.Approval.TaskID
	note := m.rememberApproval(false)
	m.pending = nil
	m.pendingWorkDir = ""
	m.mode = modeIdle
	done := m.turnEnded()
	cmds := []tea.Cmd{done, m.printBlock(block{kind: blockNote, body: i18n.Tf(m.loc, "repl.approval.denied", "id", id)})}
	if note != "" {
		cmds = append(cmds, m.printBlock(block{kind: blockNote, body: note}))
	}
	return m.withPending(cmds...)
}

// liveAnswerText materializes the streamed answer only at render/commit boundaries.
// Chunks make appending O(1) amortized instead of copying the complete answer for
// every delta.
func (m tuiModel) liveAnswerText() string {
	if len(m.liveAnswerChunks) == 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(m.liveAnswerBytes)
	for _, chunk := range m.liveAnswerChunks {
		b.WriteString(chunk)
	}
	return b.String()
}

// resetLive clears the in-flight turn state after a turn commits.
func (m *tuiModel) resetLive() {
	m.liveAnswerChunks = nil
	m.liveAnswerBytes = 0
	if m.liveRC != nil {
		// A committed turn must not leak into the next one's live region:
		// inside the 90ms throttle window the cache would otherwise serve
		// the OLD answer's render for a frame on the new stream's first
		// delta. Dropping the memo costs one fresh render per turn.
		*m.liveRC = liveRenderCache{}
	}
	m.thought = nil
	m.thoughtDone = false
	m.thoughtStarted = time.Time{}
	m.note = ""
	m.pendingPrompt = ""
	m.turnMode = "" // the slash-mode lens is per-turn, never sticky
	m.liveTask = nil
	m.ta.Placeholder = i18n.T(m.loc, "tui.input.placeholder")
}

// appendReasoning folds a reasoning chunk into the running thought lines: it
// keeps whole lines, so a chunk that splits mid-line extends the last line
// rather than starting a new one. Display-only (D14).
func appendReasoning(lines []string, chunk string) []string {
	if chunk == "" {
		return lines
	}
	parts := strings.Split(chunk, "\n")
	if len(lines) == 0 {
		lines = append(lines, "")
	}
	lines[len(lines)-1] += parts[0]
	lines = append(lines, parts[1:]...)
	return lines
}
