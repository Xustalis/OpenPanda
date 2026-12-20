// SPDX-License-Identifier: AGPL-3.0-or-later

// Package proxy implements the v0.2.0 Alter-Ego / Cognitive Proxy orchestrator:
// when the owner is overloaded, it decomposes a multi-track workload into
// autonomous parallel tracks (enriched with taste & working rules via BriefCompiler)
// while isolating irreversible / external-commitment forks into CommitmentLedger drafts.
package proxy

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/commander"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/memory"
)

// PromptCompleter abstracts an LLM call for cognitive workload decomposition.
type PromptCompleter interface {
	Complete(ctx context.Context, system, user string) (string, error)
}

// ProxyTrack is one decomposed sub-stream of an overloaded user's workload.
type ProxyTrack struct {
	ID                   string   `json:"id"`
	Title                string   `json:"title"`
	Kind                 string   `json:"kind"` // "autonomous_prep" | "autonomous_code" | "autonomous_research" | "decision_fork"
	RequiresExternalSign bool     `json:"requires_external_sign"`
	Counterparty         string   `json:"counterparty,omitempty"`
	ActionClass          string   `json:"action_class,omitempty"`
	TargetNodeHint       string   `json:"target_node_hint,omitempty"`
	RequiresAbilities    []string `json:"requires_abilities,omitempty"`
	Instruction          string   `json:"instruction"`
	SuccessCriteria      string   `json:"success_criteria"`
	PreparedPrompt       string   `json:"prepared_prompt,omitempty"` // compiled with <cognitive_proxy_brief>
	CommitmentDraftID    string   `json:"commitment_draft_id,omitempty"`
	DispatchedTaskID     string   `json:"dispatched_task_id,omitempty"`
}

// DelegationPlan is the structured Alter-Ego workload split ready for OpenPanda's
// multi-device parallel plan engine + CommitmentLedger safety gates.
type DelegationPlan struct {
	Goal             string       `json:"goal"`
	Project          string       `json:"project,omitempty"`
	AutonomousTracks []ProxyTrack `json:"autonomous_tracks"`
	DecisionForks    []ProxyTrack `json:"decision_forks"`
	AbsorbedRatioPct int          `json:"absorbed_ratio_pct"`
	ExecutiveBriefMD string       `json:"executive_brief_md"`
}

// AlterEgo decomposes overloaded user work into parallel autonomous tracks +
// minimal human decision forks, compiling the user's shareable taste & working
// rules into every autonomous track via BriefCompiler.
type AlterEgo struct {
	db        *sql.DB
	compiler  *commander.BriefCompiler
	ledger    *defense.CommitmentLedger
	submitter func(ctx context.Context, tr ProxyTrack, project string) (string, error)
}

func NewAlterEgo(db *sql.DB) *AlterEgo {
	lt := memory.NewLongTermStore(db)
	return &AlterEgo{
		db:       db,
		compiler: commander.NewBriefCompiler(lt).WithAuditDB(db),
		ledger:   defense.NewCommitmentLedger(db),
	}
}

// WithSubmitter wires an optional task queue submitter so approved autonomous
// tracks can be dispatched immediately with per-task brief audit trails.
func (a *AlterEgo) WithSubmitter(fn func(ctx context.Context, tr ProxyTrack, project string) (string, error)) *AlterEgo {
	a.submitter = fn
	return a
}

// PlanDelegation analyzes an overloaded request, splits out the 60%~80%
// autonomous workstreams from true human decision/commitment forks, records
// external-commitment forks as CommitmentLedger drafts, and enriches each
// autonomous track with <cognitive_proxy_brief>.
func (a *AlterEgo) PlanDelegation(
	ctx context.Context,
	goal, project string,
	availableDevices []string,
	completer PromptCompleter,
) (DelegationPlan, error) {
	goal = strings.TrimSpace(goal)
	if goal == "" {
		return DelegationPlan{}, fmt.Errorf("proxy: goal is required")
	}
	if completer == nil {
		return DelegationPlan{}, fmt.Errorf("proxy: completer is required")
	}

	const sys = `You are OpenPanda's Alter-Ego (Cognitive Proxy) Orchestrator.
The owner is overloaded and needs you to absorb 60-80% of the work autonomously in parallel, while surfacing ONLY the 1-2 irreversible or external-commitment forks that genuinely need the owner's signature.
Return STRICT JSON ONLY (no markdown fences):
{
  "tracks": [
    {
      "id": "t1",
      "title": "concise track title",
      "kind": "autonomous_research|autonomous_code|autonomous_prep|decision_fork",
      "requires_external_sign": false,
      "counterparty": "",
      "action_class": "commitment.accept",
      "target_node_hint": "",
      "requires_abilities": ["coding"],
      "instruction": "complete self-contained instruction",
      "success_criteria": "verifiable output artifact"
    }
  ]
}
Rules:
- Put all reversible research, code prototyping, tests, document drafting, and data organization into autonomous_* tracks.
- Mark any external message, contract/order commitment, money transfer, or irreversible publish as kind="decision_fork" with requires_external_sign=true.`

	var user strings.Builder
	fmt.Fprintf(&user, "Overloaded owner workload:\n%s\n", goal)
	if strings.TrimSpace(project) != "" {
		fmt.Fprintf(&user, "Project: %s\n", strings.TrimSpace(project))
	}
	if len(availableDevices) > 0 {
		fmt.Fprintf(&user, "Available devices/nodes: %s\n", strings.Join(availableDevices, ", "))
	}

	raw, err := completer.Complete(ctx, sys, user.String())
	if err != nil {
		return DelegationPlan{}, fmt.Errorf("proxy: decompose workload: %w", err)
	}
	cleaned := raw
	if i := strings.Index(cleaned, "{"); i >= 0 {
		if j := strings.LastIndex(cleaned, "}"); j > i {
			cleaned = cleaned[i : j+1]
		}
	}
	var parsed struct {
		Tracks []ProxyTrack `json:"tracks"`
	}
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
		return DelegationPlan{}, fmt.Errorf("proxy: parse decomposition JSON: %w", err)
	}
	if len(parsed.Tracks) == 0 {
		return DelegationPlan{}, fmt.Errorf("proxy: no tracks produced")
	}

	// Compile whitelisted <cognitive_proxy_brief> (respects memory isolation wall).
	// Decomposition runs before any task exists, so there is no task ID to audit against.
	brief := ""
	if a.compiler != nil {
		brief, _, _ = a.compiler.CompileWithAudit(ctx, "", project, goal)
	}

	plan := DelegationPlan{
		Goal:    goal,
		Project: project,
	}
	for _, tr := range parsed.Tracks {
		isFork := tr.Kind == "decision_fork" || tr.RequiresExternalSign
		if isFork {
			tr.Kind = "decision_fork"
			tr.RequiresExternalSign = true
			if a.ledger != nil {
				cp := strings.TrimSpace(tr.Counterparty)
				if cp == "" {
					cp = "external"
				}
				ac := strings.TrimSpace(tr.ActionClass)
				if ac == "" {
					ac = "commitment.accept"
				}
				if cm, err := a.ledger.RecordDraft(ctx, cp, tr.Title+": "+tr.Instruction, ac, 0); err == nil {
					tr.CommitmentDraftID = cm.CommitmentID
				}
			}
			plan.DecisionForks = append(plan.DecisionForks, tr)
		} else {
			trackBrief := brief
			if trackBrief != "" {
				tr.PreparedPrompt = trackBrief + "\n\n" + tr.Instruction
			} else {
				tr.PreparedPrompt = tr.Instruction
			}
			if a.submitter != nil {
				if taskID, serr := a.submitter(ctx, tr, project); serr == nil && strings.TrimSpace(taskID) != "" {
					tr.DispatchedTaskID = strings.TrimSpace(taskID)
					if a.compiler != nil {
						if audited, _, aerr := a.compiler.CompileWithAudit(ctx, tr.DispatchedTaskID, project, tr.Instruction); aerr == nil && audited != "" {
							trackBrief = audited
							tr.PreparedPrompt = trackBrief + "\n\n" + tr.Instruction
						}
					}
				}
			}
			plan.AutonomousTracks = append(plan.AutonomousTracks, tr)
		}
	}

	total := len(plan.AutonomousTracks) + len(plan.DecisionForks)
	if total > 0 {
		plan.AbsorbedRatioPct = (len(plan.AutonomousTracks) * 100) / total
	}
	plan.ExecutiveBriefMD = formatExecutiveBrief(plan)
	return plan, nil
}

func formatExecutiveBrief(p DelegationPlan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### 🧠 认知分身减负方案（分身接管 %d%% 线程）\n\n", p.AbsorbedRatioPct)
	if len(p.AutonomousTracks) > 0 {
		b.WriteString("**分身后台并行推进（已注入你的品味与工作规范）**：\n")
		for _, tr := range p.AutonomousTracks {
			node := ""
			if tr.TargetNodeHint != "" {
				node = fmt.Sprintf(" `@%s`", tr.TargetNodeHint)
			}
			fmt.Fprintf(&b, "- [%s]%s **%s** — 交付标准：%s\n", tr.Kind, node, tr.Title, tr.SuccessCriteria)
		}
	}
	if len(p.DecisionForks) > 0 {
		b.WriteString("\n**仅需你拍板的外部承诺 / 关键分岔点（已登记草稿）**：\n")
		for _, fk := range p.DecisionForks {
			idNote := ""
			if fk.CommitmentDraftID != "" {
				idNote = fmt.Sprintf(" (`%s`)", fk.CommitmentDraftID)
			}
			fmt.Fprintf(&b, "- ⚖️ **%s**%s：%s\n", fk.Title, idNote, fk.Instruction)
		}
	}
	return strings.TrimSpace(b.String())
}
