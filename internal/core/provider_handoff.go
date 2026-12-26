// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/commander"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/scheduler"
	"github.com/Xustalis/OpenPanda/internal/security"
)

type peerFallbackKey struct{}

type providerHandoff struct {
	requests    []TaskMessage
	updatedSpec string
	task        Task
	decision    scheduler.Decision
	reason      string
}

func (h *providerHandoff) Error() string { return h.reason }

// The destination receives the original goal and the pending user's text
// constraints, never the stopped adapter's transcript. Only a read-only
// request may add constraints during transfer. Files need separate consent.
func (h *providerHandoff) includeDirectives(notes []*steerNote) bool {
	if len(notes) == 0 || len(notes) > 16 {
		return false
	}
	var corrections []string
	size := 0
	for _, n := range notes {
		if !isUserSender(n.msg.Sender) || len(n.msg.Attachments) != 0 {
			return false
		}
		h.requests = append(h.requests, n.msg)
		if HandoffTarget(n.body) != "" {
			continue
		}
		size += len(n.body)
		if size > 4096 || taskPermissionMode(h.task.SpecJSON) != defense.ModePlan ||
			security.ClassifySensitivity(n.body) != security.SensitivityS2 || security.Redact(n.body) != n.body {
			return false
		}
		corrections = append(corrections, n.body)
	}
	if len(corrections) == 0 {
		return true
	}
	var spec map[string]json.RawMessage
	if json.Unmarshal([]byte(h.task.SpecJSON), &spec) != nil || spec == nil {
		return false
	}
	var constraints []string
	if raw := spec["constraints"]; raw != nil && json.Unmarshal(raw, &constraints) != nil {
		return false
	}
	// Keep immutable scope, permissions and checks. Newest correction first.
	spec["constraints"], _ = json.Marshal(append(constraints, corrections...))
	data, err := json.Marshal(spec)
	if err != nil {
		return false
	}
	h.updatedSpec = string(data)
	return true
}

// Only the origin can move untouched work. Already-retried tasks may have
// side effects from an earlier attempt even if this attempt never started.
func (c *Core) providerFallbackPeer(ctx context.Context, t Task, reason string) *providerHandoff {
	if t.Remote || len(t.Chain) > 1 || targetNodeOf(t) != "" || len(t.Requires) == 0 || (t.WorkDir != "" && t.ContextType != "file") {
		return nil
	}
	if n, err := c.store.RetryCount(ctx, t.TaskID); err != nil || n != 0 {
		return nil
	}
	declined, err := c.store.DeclinedBy(ctx, t.TaskID)
	if err != nil {
		return nil
	}
	evicted, err := c.store.EvictedExecutors(ctx, t.TaskID)
	if err != nil {
		return nil
	}
	peers := c.eligibleExecutors(ctx, needsForTask(t), t.SpecJSON)
	peers = slices.DeleteFunc(peers, func(n ledger.Node) bool {
		return scheduler.IsSelfRow(n.ID, c.nodeID) || !n.Matches(t.Requires) || !c.sendableTo(n.ID)
	})
	decision := scheduler.RouteP(c.nodeID, append(declined, evicted...), peers, func([]string) bool { return false }, t.Requires, resourceRequirement(t.ResourceJSON), preferredNodeOf(t), t.Project)
	if decision.Action != scheduler.ActionForward {
		return nil
	}
	return &providerHandoff{task: t, decision: decision, reason: reason}
}

// The old worker has already released its leases and cancellation handler.
// Fence its attempt before delegating, without exposing a terminal failure to
// the plan scheduler between the local refusal and the remote acceptance.
func (c *Core) handoffUnstartedTask(ctx context.Context, h *providerHandoff) (bus.TaskResultPayload, error) {
	t := h.task
	aid, err := newUUID()
	if err != nil {
		return bus.TaskResultPayload{}, err
	}
	err = c.store.withTx(ctx, func(tx *sql.Tx) error {
		if err := checkConversationTaskTx(ctx, tx, t.TaskID); err != nil {
			return err
		}
		// Fence all edits and newly arrived user instructions in the same
		// transaction as the attempt rotation. Do not silently lose a prior
		// prompt that the current handoff cannot reconstruct.
		now := time.Now().Unix()
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM task_messages WHERE scope=? AND rcpt=? AND (sender='user' OR sender LIKE 'user:%') AND expires_at>?`,
			"task:"+t.TaskID, t.TaskID, now).Scan(&count); err != nil {
			return err
		}
		if count != len(h.requests) {
			return ErrConflict
		}
		for _, m := range h.requests {
			claimed, err := tx.ExecContext(ctx, `UPDATE task_messages SET consumed_at=?
				WHERE scope=? AND rcpt=? AND sender=? AND sender_seq=? AND consumed_at=0
				AND expires_at>? AND grade=? AND handoff_id=''`,
				now, "task:"+t.TaskID, t.TaskID, m.Sender, m.SenderSeq, now, MsgGradeSteer)
			if err != nil {
				return err
			}
			if n, err := claimed.RowsAffected(); err != nil || n != 1 {
				return ErrConflict
			}
		}
		// Read the budget after charging the interrupted attempt, not from
		// the task snapshot captured before launching its adapter.
		spec := t.SpecJSON
		if h.updatedSpec != "" {
			spec = h.updatedSpec
		}
		err := tx.QueryRowContext(ctx, `UPDATE tasks SET state=?,attempt_id=?,spec_json=?,agent_session_id='',agent_session_node='',agent_session_adapter='',state_version=state_version+1,updated_at=?
			WHERE task_id=? AND attempt_id=? AND owner_node=? AND state=? AND COALESCE(spec_json,'')=?
			RETURNING token_budget,delegation_budget,spec_json`, StateDispatched, aid, spec, c.store.now(), t.TaskID, t.AttemptID, c.nodeID, StateRunning, t.SpecJSON).Scan(&t.TokenBudget, &t.DelegationBudget, &t.SpecJSON)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		return c.store.recordEventTx(ctx, tx, t.TaskID, EvRetry, map[string]any{"reason": h.reason, "target": h.decision.Target, "attempt_id": aid})
	})
	if errors.Is(err, ErrConflict) {
		// A correction or permission change won the race. The old runner
		// has exited, so leave a visible review state, never a ghost run.
		reason := i18n.T(i18n.Parse(t.UserLocale), "handoff.deviceBlocked")
		if pauseErr := c.store.PauseAttempt(ctx, t.TaskID, c.nodeID, t.AttemptID, reason); pauseErr != nil {
			return bus.TaskResultPayload{}, pauseErr
		}
		return bus.TaskResultPayload{TaskID: t.TaskID, AttemptID: t.AttemptID, State: StateReview, ApprovalDisposition: string(ApprovalNeedsChangedInput), Stderr: reason, ExitCode: 1}, nil
	}
	if err != nil {
		return bus.TaskResultPayload{}, err
	}
	t.AttemptID, t.State = aid, StateDispatched
	t.AgentSessionID, t.AgentSessionNode, t.AgentSessionAdapter = "", "", ""
	w := c.waiters.add(t.TaskID)
	defer c.waiters.remove(t.TaskID, w)
	if !c.forwardClaimTo(ctx, t, t.Chain, h.decision, false) {
		err = fmt.Errorf("local provider unavailable (%s); could not transfer work to %s", h.reason, h.decision.Target)
		c.failLocal(ctx, t.TaskID, err, aid)
		return bus.TaskResultPayload{}, err
	}
	if t.Scheduled {
		return bus.TaskResultPayload{TaskID: t.TaskID, AttemptID: aid, State: StateDispatched}, nil
	}
	_, result, err := c.waitRemoteResult(ctx, t, w.ch, "provider handoff")
	return result, err
}

func handoffCandidate(n ledger.Node, roster []string) ledger.Node {
	if len(roster) == 0 {
		return n
	}
	allowed := make(map[string]ledger.Agent)
	for name, a := range n.Agents {
		if rosterIncludes(roster, name) {
			allowed[name] = a
		}
	}
	n.Agents = allowed
	n.Native = nil
	n.Manual = nil
	n.Actuators = nil
	return n
}

// A decline after scoring must not discard a task for which the only
// missing component is a registry CLI. The normal claim path parks it before
// execution so an install can be offered without an implicit authorization.
func (c *Core) canOfferInstall(ctx context.Context, t Task) bool {
	if t.Remote || t.AgentSessionID != "" || t.SpawnDepth != 0 || len(t.Chain) > 1 {
		return false
	}
	_, _, _, err := c.resolveRunPlan(ctx, t.TaskID, t.Requires)
	var missing *commander.MissingCLIError
	return errors.As(err, &missing)
}
