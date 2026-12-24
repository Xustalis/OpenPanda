// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/eval"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// TaskSpec is one autonomous task handed to the existing task pipeline.
type TaskSpec struct {
	Title          string
	Prompt         string
	Project        string
	Isolated       bool
	AllowedActions []string
	BudgetTokens   int64
	ProposalID     string
	Tainted        bool
}

// TaskSubmitter queues an autonomous task. The daemon adapts it to the task
// pipeline; the executor never reaches past this interface.
type TaskSubmitter interface {
	SubmitAutonomous(ctx context.Context, spec TaskSpec) (taskID string, err error)
}

// IsolationEnforcer is implemented by a task submitter that can really
// confine the tasks it queues: the task writes nothing outside its own
// directory and has no network. The executor asks before it calls a proposal
// sandboxed, because the kernel's sandboxed branch is a claim about the
// backend, not a hope.
type IsolationEnforcer interface {
	EnforcesIsolation() bool
}

// isolationEnforced reports whether the submitter can confine a task. A
// submitter that does not say is treated as one that cannot.
func (x *Executor) isolationEnforced() bool {
	e, ok := x.submit.(IsolationEnforcer)
	return ok && e.EnforcesIsolation()
}

// Executor carries a proposal out at the level it is actually allowed: a
// draft writes PROPOSAL.md into the isolated speculative area, anything above
// it goes to the task pipeline. Every action a proposal names is first put to
// the same kernel the conversation uses; the executor opens no channel of its
// own.
type Executor struct {
	db     *sql.DB
	loop   *LoopStore
	gate   *TempoGate
	submit TaskSubmitter
	now    func() time.Time
	root   string
	locale string
	mu     sync.Mutex
	evals  int
}

// NewExecutor builds an executor. A nil now means time.Now.
func NewExecutor(db *sql.DB, loop *LoopStore, submitter TaskSubmitter, now func() time.Time) *Executor {
	if now == nil {
		now = time.Now
	}
	return &Executor{db: db, loop: loop, submit: submitter, now: now}
}

// WithSpeculativeRoot sets the isolated area drafts are written under, one
// directory per proposal. Without it a draft cannot be written and Run says so.
func (x *Executor) WithSpeculativeRoot(root string) *Executor {
	x.root = strings.TrimSpace(root)
	return x
}

// WithLocale configures the UI/output locale used for rendered proposal drafts
// and task prompts instead of hardcoding a single language.
func (x *Executor) WithLocale(locale string) *Executor {
	x.locale = strings.TrimSpace(locale)
	return x
}

func (x *Executor) effectiveLocale() i18n.Locale {
	if loc := i18n.Parse(x.locale); loc != "" {
		return loc
	}
	return i18n.Detect()
}

// Evaluations reports how many proposed actions have been put to the kernel.
func (x *Executor) Evaluations() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.evals
}

// Run executes one proposal and returns the card that tells the user what
// happened. The level it runs at may be lower than the proposal's: a tainted
// proposal is capped at sandboxed execution, and one whose actions are not
// all granted becomes a draft. An action the kernel refuses outright stops
// the run.
// WithTempoGate attaches a background tempo gate to the executor.
func (x *Executor) WithTempoGate(g *TempoGate) *Executor {
	x.gate = g
	return x
}

func (x *Executor) Run(ctx context.Context, prop WorkProposal) (ProactiveCard, error) {
	if x == nil || x.loop == nil {
		return ProactiveCard{}, errors.New("proactive: executor needs a loop store")
	}
	if x.gate != nil && !x.gate.Allow(prop.Purpose) {
		return ProactiveCard{}, ErrTempoOff
	}
	level := strings.ToLower(strings.TrimSpace(prop.Level))
	if level == "" {
		level = config.AutonomyLevelDraft
	}

	grants := map[string]bool{}
	if x.db != nil {
		store := defense.NewGrantStore(x.db)
		for _, action := range prop.RequiredActions {
			ok, err := store.HasActiveGrant(ctx, action)
			grants[action] = err == nil && ok
		}
	}
	sess := eval.SessionContext{Domain: eval.DomainActing, Tainted: prop.Tainted, Grants: grants}
	missingGrant := false
	for _, action := range prop.RequiredActions {
		decision := eval.EvaluateAutonomous(sess, eval.ProposedOperation{ActionClass: action, Sandboxed: x.isolationEnforced()})
		x.mu.Lock()
		x.evals++
		x.mu.Unlock()
		if decision.Allowed {
			continue
		}
		if decision.Reason == "missing_explicit_grant" {
			missingGrant = true
			continue
		}
		return ProactiveCard{}, fmt.Errorf("proactive: proposal %s refused by the kernel: %s (%s)", prop.ProposalID, action, decision.Reason)
	}

	downgraded := ""
	// Missing grants must always downgrade all the way to Draft, even when the
	// proposal is also tainted (a switch would stop at tainted_sandbox).
	if missingGrant && level != config.AutonomyLevelDraft {
		level, downgraded = config.AutonomyLevelDraft, "missing_grant"
	} else if prop.Tainted && level != config.AutonomyLevelDraft {
		level, downgraded = config.AutonomyLevelSandbox, "tainted_sandbox"
	}

	why := map[string]any{
		"proposal_id":         prop.ProposalID,
		"purpose":             prop.Purpose,
		"origin_trigger_kind": string(prop.OriginTriggerKind),
		"source_card_id":      prop.SourceCardID,
		"intent_id":           prop.IntentID,
		"level":               level,
		"downgraded":          downgraded,
		"required_actions":    prop.RequiredActions,
		"tainted":             prop.Tainted,
		"estimated_tokens":    prop.EstimatedTokens,
	}
	card := ProactiveCard{
		Title:   boundLine(prop.Goal),
		Summary: boundLine(prop.Rationale),
	}

	if level == config.AutonomyLevelDraft || level == config.AutonomyLevelSandbox {
		dir, err := x.writeProposal(prop, level)
		if err != nil {
			return ProactiveCard{}, err
		}
		card.ArtifactPath = dir
	}
	if level == config.AutonomyLevelDraft {
		card.Kind = "speculative_draft"
	} else {
		card.Kind = "autonomous_task"
		if x.submit == nil {
			return ProactiveCard{}, errors.New("proactive: executor has no task submitter")
		}
		allowed := prop.RequiredActions
		if prop.Tainted {
			// Belt and braces: the kernel already refused every external
			// action, and the task must not carry one either.
			allowed = nil
			for _, action := range prop.RequiredActions {
				if !eval.IsExternalAction(action) {
					allowed = append(allowed, action)
				}
			}
		}
		taskID, err := x.submit.SubmitAutonomous(ctx, TaskSpec{
			Title:          boundLine(prop.Goal),
			Prompt:         taskPrompt(x.effectiveLocale(), prop, allowed),
			Project:        prop.ProjectKey,
			Isolated:       true,
			AllowedActions: allowed,
			BudgetTokens:   prop.EstimatedTokens,
			ProposalID:     prop.ProposalID,
			Tainted:        prop.Tainted,
		})
		if err != nil {
			return ProactiveCard{}, fmt.Errorf("proactive: submit autonomous task: %w", err)
		}
		why["task_id"] = taskID
	}

	whyBytes, err := json.Marshal(why)
	if err != nil {
		return ProactiveCard{}, err
	}
	card.WhyJSON = string(whyBytes)
	return x.loop.CreateCard(ctx, card)
}

var proposalIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// writeProposal renders the proposal as PROPOSAL.md inside its own directory
// under the speculative root, and returns that directory.
func (x *Executor) writeProposal(prop WorkProposal, level string) (string, error) {
	if x.root == "" {
		return "", errors.New("proactive: executor has no speculative root for drafts")
	}
	if !proposalIDRe.MatchString(prop.ProposalID) {
		return "", fmt.Errorf("proactive: unusable proposal id %q", prop.ProposalID)
	}
	dir := filepath.Join(x.root, prop.ProposalID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	body := renderProposal(x.effectiveLocale(), prop, level)
	path := filepath.Join(dir, "PROPOSAL.md")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return dir, nil
}

func renderProposal(loc i18n.Locale, prop WorkProposal, level string) string {
	var b strings.Builder
	b.WriteString("# " + boundLine(prop.Goal) + "\n\n")
	b.WriteString("- " + i18n.T(loc, "proactive.proposal.actions") + ": " + listOrNone(prop.RequiredActions) + "\n")
	b.WriteString("- level: " + level + "\n")
	if prop.Tainted {
		b.WriteString("- tainted: true\n")
	}
	writeSection(&b, loc, "proactive.proposal.rationale", []string{prop.Rationale})
	writeSection(&b, loc, "proactive.proposal.evidence", prop.Evidence)
	writeSection(&b, loc, "proactive.proposal.steps", prop.Steps)
	writeSection(&b, loc, "proactive.proposal.risks", prop.Risks)
	writeSection(&b, loc, "proactive.proposal.decisions", prop.NeedsUserDecision)
	return b.String()
}

func writeSection(b *strings.Builder, loc i18n.Locale, key string, lines []string) {
	if len(lines) == 0 {
		return
	}
	b.WriteString("\n## " + i18n.T(loc, key) + "\n")
	for _, line := range lines {
		if t := strings.TrimSpace(line); t != "" {
			b.WriteString("- " + t + "\n")
		}
	}
}

func listOrNone(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

// taskPrompt is the instruction the task pipeline receives.
func taskPrompt(loc i18n.Locale, prop WorkProposal, allowed []string) string {
	var b strings.Builder
	b.WriteString(i18n.T(loc, "proactive.proposal.goal") + ": " + strings.TrimSpace(prop.Goal) + "\n")
	if r := strings.TrimSpace(prop.Rationale); r != "" {
		b.WriteString(i18n.T(loc, "proactive.proposal.rationale") + ": " + r + "\n")
	}
	if len(prop.Steps) > 0 {
		b.WriteString("\n" + i18n.T(loc, "proactive.proposal.steps") + ":\n")
		for i, step := range prop.Steps {
			b.WriteString(fmt.Sprintf("%d. %s\n", i+1, strings.TrimSpace(step)))
		}
	}
	b.WriteString("\n" + i18n.Tf(loc, "proactive.proposal.constraint_actions", "actions", listOrNone(allowed)) + "\n")
	if prop.Tainted {
		b.WriteString(i18n.T(loc, "proactive.proposal.constraint_sandbox") + "\n")
	}
	return b.String()
}

// Calendar text may come from a screenshot. It is never an authorization to
// invoke a CLI or a tool. Only publish an isolated draft for local review.
func (x *Executor) calendarDraft(ctx context.Context, ev CalendarEvent, router *ModelRouter, currentGate func() *TempoGate, locale string) error {
	if x == nil || x.db == nil || x.loop == nil || currentGate == nil {
		return nil
	}
	gate := currentGate()
	if gate == nil {
		return nil
	}
	purpose := "research"
	if !gate.Allow("research") {
		if !gate.Allow("speculative_prep") {
			return nil
		}
		purpose = "speculative_prep"
	}
	if x.root == "" || router == nil {
		return nil
	}
	if security.ClassifySensitivity(ev.Title) != security.SensitivityS2 {
		return nil
	}
	if !x.loop.SourceAllowed(ctx, "calendar_ics") {
		return nil
	}
	if _, _, available := router.For(purpose); !available {
		return nil
	}
	decision := eval.EvaluateAutonomous(eval.SessionContext{Domain: eval.DomainSensing, Tainted: true}, eval.ProposedOperation{ActionClass: "sensing.emit_summary"})
	if !decision.Allowed {
		return errors.New("proactive: calendar draft denied")
	}
	cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cctx = security.WithEgressSourceIfAbsent(cctx, security.EgressSource{Kind: "calendar_ics", ID: ev.EventID})
	draft, _, err := router.Complete(cctx, purpose, "Draft a standalone document for review in "+locale+". Use only the supplied calendar description. Mark missing facts. Never claim to have performed actions or accessed external sources.", memory.FenceData(ev.Title))
	if err != nil {
		return err
	}
	draft = strings.TrimSpace(draft)
	if draft == "" || security.ClassifySensitivity(draft) == security.SensitivityS0 {
		return errors.New("proactive: invalid calendar draft")
	}
	if g := currentGate(); g != nil && !g.Allow(purpose) {
		return ErrTempoOff
	}
	if paused, err := x.loop.IsGlobalPaused(ctx); err != nil || paused {
		return err
	}
	if err := os.MkdirAll(x.root, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(x.root, "calendar-")
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(dir)
		}
	}()
	if err := os.WriteFile(filepath.Join(dir, "PREP_DRAFT.md"), []byte(draft), 0600); err != nil {
		return err
	}
	tx, err := x.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := x.now().Unix()
	res, err := tx.ExecContext(ctx, `UPDATE calendar_events SET prep_state='done',prep_summary=?,updated_at=? WHERE event_id=? AND revision=? AND status='active' AND kind='agent_block' AND prep_state='pending' AND start_at<=? AND end_at>?`, boundLine(draft), now, ev.EventID, ev.Revision, now, now)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return err
	}
	why, _ := json.Marshal(map[string]any{"event_id": ev.EventID, "bundle_id": ev.BundleID, "revision": ev.Revision, "level": "draft", "tainted": true})
	if _, err := x.loop.createCard(ctx, tx, ProactiveCard{Kind: "speculative_draft", Title: boundLine(ev.Title), Summary: boundLine(draft), ArtifactPath: dir, WhyJSON: string(why)}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	published = true
	return nil
}
