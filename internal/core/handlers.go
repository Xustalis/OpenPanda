// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/ctxstore"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/plan"
	"github.com/Xustalis/OpenPanda/internal/scheduler"
	"github.com/Xustalis/OpenPanda/internal/trust"
	"github.com/Xustalis/OpenPanda/internal/util"
)

// handleDelegate processes an incoming task_delegate. It decides where the
// task runs: locally (Phase 0 behavior), forwarded to a capable peer (P2P
// per-edge delegation), or declined when nothing in the known network matches.
func (c *Core) handleDelegate(ctx context.Context, env bus.Envelope) {
	var p bus.TaskDelegatePayload
	if err := env.PayloadInto(&p); err != nil {
		c.logger.Warn("bad task_delegate", "err", err, "from", env.From)
		c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{
			TaskID: p.TaskID, AttemptID: p.AttemptID, Reason: "bad payload",
		})
		return
	}
	if p.TaskID == "" {
		c.logger.Warn("task_delegate missing task_id", "from", env.From)
		return
	}
	// The task id becomes a path segment under the task/shadow/work dirs, and
	// this is the first place a peer hands us one. Whitelist it at the wire
	// boundary: filepath.Join cleans "..", so an id like
	// "../../victim" would aim a later RemoveAll at an arbitrary directory.
	if !plan.ValidID(p.TaskID) {
		c.logger.Warn("task_delegate with unsafe task id", "task", p.TaskID, "from", env.From)
		c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{
			TaskID: "", AttemptID: p.AttemptID, Reason: "invalid task id",
		})
		return
	}

	// plan_id and stage_id become path segments of this node's stage work dir
	// (stageWorkDir), so they are whitelisted at the wire boundary — a peer
	// must never be able to aim execution or output packing at an arbitrary
	// directory (review P0-1).
	if (p.PlanID != "" && !plan.ValidID(p.PlanID)) || (p.StageID != "" && !plan.ValidID(p.StageID)) {
		c.logger.Warn("task_delegate with unsafe stage identity", "task", p.TaskID,
			"plan", p.PlanID, "stage", p.StageID, "from", env.From)
		c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{
			TaskID: p.TaskID, AttemptID: p.AttemptID, Reason: "invalid plan/stage id",
		})
		return
	}

	// Append this node to the delegation chain. Revisiting a node means a
	// routing loop, which we reject instead of echoing around forever; a chain
	// that has reached the depth cap is rejected too, so sub-schedulers cannot
	// hand work onward indefinitely (S2-5).
	//
	// A chain that is present but does not end at the sender is forged — the
	// last hop is always the node that dispatched this envelope, and anything
	// else means a peer is laundering a task through a chain it never walked
	// (M11). An explicitly empty chain (nil or []) predates the field and is
	// rebuilt from the authenticated sender.
	chain := p.Chain
	if len(chain) == 0 {
		chain = []string{env.From}
	} else if chain[len(chain)-1] != env.From {
		c.logger.Warn("delegation chain last hop mismatch", "task", p.TaskID,
			"from", env.From, "last", chain[len(chain)-1])
		c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{
			TaskID: p.TaskID, AttemptID: p.AttemptID, Reason: "delegation chain does not end at sender",
		})
		return
	}
	chain, err := scheduler.AppendChain(chain, c.nodeID)
	if err != nil {
		reason := "delegation loop"
		if errors.Is(err, scheduler.ErrChainTooDeep) {
			reason = fmt.Sprintf("delegation chain exceeds %d hops", scheduler.MaxChainDepth)
		}
		c.logger.Warn("delegation refused", "task", p.TaskID, "from", env.From, "reason", reason)
		c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{
			TaskID: p.TaskID, AttemptID: p.AttemptID, Reason: reason,
		})
		return
	}

	// A bundle that outlived its TTL in transit must not start executing
	// (docs/protocol.md): the deadline is the mesh-wide bound every hop shares, and
	// declining lets the delegator's own deadline sweep close its copy too.
	if p.DeadlineUnix > 0 && time.Now().Unix() > p.DeadlineUnix {
		c.logger.Warn("task_delegate arrived past deadline", "task", p.TaskID,
			"from", env.From, "deadline", p.DeadlineUnix)
		c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{
			TaskID: p.TaskID, AttemptID: p.AttemptID, Reason: "bundle expired in transit",
		})
		return
	}

	// docs/design/routing-and-scheduling.md token budget: a task that arrives with its quota already spent is
	// declined before any local resource goes to it. The budget is mesh-wide
	// — accepting an exhausted one here would launder the bound into a fresh
	// local quota.
	if p.TokenBudget < 0 {
		c.logger.Warn("task_delegate arrived with exhausted token budget",
			"task", p.TaskID, "from", env.From)
		c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{
			TaskID: p.TaskID, AttemptID: p.AttemptID, Reason: "token budget exhausted",
		})
		return
	}

	// Idempotency, AFTER the envelope has earned trust (a forged-chain
	// delegate must not evict a live copy — supersession below kills work):
	// if we already know this task, do not re-create. The exceptions are
	// attempt-ordered — only a strictly NEWER attempt may evict a prior copy:
	//
	//   - a CLOSED copy (done/failed/cancelled/expired) is deleted outright:
	//     the delegator's expiry re-route can land back on a node whose copy
	//     of an older attempt already settled; a stale verdict must not
	//     dead-end a fresh attempt. The event log keeps both attempts'
	//     history under the same task id.
	//   - a LIVE copy (submitted/queued/dispatched/running/waiting/review)
	//     is cancelled first, then deleted: a re-delivered newer attempt
	//     means the delegator already rotated the attempt and considers this
	//     node's custody dead — the standalone cancel may have been lost in
	//     a dying socket, so the delegate itself carries the stand-down
	//     order. Its own attempt fencing keeps the killed runner's deferred
	//     writes from touching the replacement row.
	//
	// A stale delivery carrying an older attempt id — a re-sent delegate
	// that wandered in after the reroute already landed — must not resurrect
	// abandoned work. Unordered stored ids (legacy rows without UUIDv7
	// lineage) have no order to defend and stay replaceable.
	if cur, err := c.store.Get(ctx, p.TaskID); err == nil {
		newer := p.AttemptID != "" && cur.AttemptID != p.AttemptID &&
			(!util.IsUUIDv7(cur.AttemptID) || attemptIsNewer(p.AttemptID, cur.AttemptID))
		if !newer {
			c.logger.Info("duplicate task_delegate ignored", "task", p.TaskID, "msg", env.MsgID)
			return
		}
		// Replacement kills or deletes the row we already hold — power that
		// belongs only to a node that legitimately held the task upstream of
		// us: any element of the stored chain before our own position. (Not
		// just the immediate predecessor — when a mid-chain link lapsed, an
		// ancestor may re-route straight past it.) Without the bind, any
		// peer could mint a fresh attempt id, frame a delegate for someone
		// else's task id, and wipe live work or resurrect a settled verdict.
		upstream := false
		for _, n := range cur.Chain {
			if n == c.nodeID {
				break // only elements strictly before self are upstream
			}
			if scheduler.SameRuntimeIdentity(env.From, n) {
				upstream = true
				break
			}
		}
		if !upstream {
			c.logger.Warn("supersede delegate from non-upstream peer refused",
				"task", p.TaskID, "from", env.From, "chain", cur.Chain,
				"prev_state", cur.State)
			return
		}
		if !Terminal(cur.State) && cur.State != StateFailed {
			// A live copy must die before the fresh row replaces it —
			// cascade the cancel (runner kill + pendingCtx + downstream
			// fan-out) first so nothing of the old dispensation outlives it.
			cancelled, cerr := c.store.CancelCascade(ctx, p.TaskID)
			if cerr != nil {
				c.logger.Warn("supersede cancel failed; delegate refused",
					"task", p.TaskID, "err", cerr)
				return
			}
			c.finishCancel(ctx, cancelled)
		}
		if derr := c.store.DeleteTerminal(ctx, p.TaskID); derr == nil {
			c.logger.Info("replaced task copy for re-routed attempt",
				"task", p.TaskID, "prev_attempt", cur.AttemptID, "prev_state", cur.State)
		} else {
			c.logger.Info("duplicate task_delegate ignored", "task", p.TaskID,
				"msg", env.MsgID, "state", cur.State)
			return
		}
	}

	// remote=true: the intent text came off the wire. Persisted because the
	// chain is peer-supplied — a delegate may write chain=[self, sender] and
	// claim we authored it, so executor policy cannot re-derive provenance.
	// The row is created BEFORE admission runs (handleLocalDelegate): a
	// refused or parked delegate still needs an audit record, and
	// terminalizeDeclined/the review park both write onto this row. The cost
	// is that a persistently refused peer adds one cancelled row per push —
	// deliberate audit bookkeeping, not an ordering mistake.
	t, err := c.store.CreateWithID(ctx, p.TaskID, p.ParentID, p.Project, p.TitleOrDefault(), c.nodeID, chain, true)
	if err != nil {
		c.logger.Error("create task from delegate", "err", err)
		return
	}
	// Adopt the upstream attempt so every copy of this task reports the same
	// attempt_id, and a result relayed along the chain is not flagged stale.
	if err := c.store.AdoptAttempt(ctx, t.TaskID, t.AttemptID, p.AttemptID); err != nil {
		c.logger.Warn("adopt attempt", "task", t.TaskID, "err", err)
	}
	// Resume hint (docs/design/routing-and-scheduling.md): the delegator only sends ResumeSessionID when it
	// believes this node minted the session — adopt it so the run loop picks
	// the conversation back up. A wrong hint costs one cold start, nothing
	// more; it names no capability and grants no privilege.
	if p.ResumeSessionID != "" {
		if err := c.store.SetAgentSession(ctx, t.TaskID, p.ResumeSessionID, c.nodeID, p.ResumeSessionAdapter); err != nil {
			c.logger.Warn("adopt resume session", "task", t.TaskID, "err", err)
		}
	}
	// — Trace: this node accepted a delegation hop (from=upstream delegator,
	// to=here). The orbit's delegation-chain reconstruction flattens these in
	// arrival order; best-effort only.
	c.EvTrace(ctx, t.TaskID, EvDelegationHop, map[string]any{
		"from_node":  env.From,
		"to_node":    c.nodeID,
		"via":        "direct",
		"chain":      chain,
		"attempt_id": p.AttemptID,
	})
	// Adopt the origin user's tier-2 consent so the executor's defense layer
	// honors what the delegating user already approved (the authenticated bus
	// is the trust boundary; see TaskDelegatePayload.Authorized). When the
	// payload carries a signed consent grant it must verify against the
	// origin node's recorded key — a relay minting another node's consent is
	// the P2-8 hole the grant exists to close, so an unverifiable signature
	// drops the consent rather than laundering it.
	if p.Authorized {
		stripConsent, stripWhy := c.foreignConsentStripped(ctx, chain, env.From)
		switch {
		case p.AuthHops < 0 || p.AuthMaxHops < 0 || (p.AuthMaxHops > 0 && p.AuthHops <= 0):
			p.Authorized = false
			c.logger.Warn("delegate consent hop budget spent or tampered; dropping authorized flag",
				"task", t.TaskID, "from", env.From, "auth_hops", p.AuthHops, "auth_max_hops", p.AuthMaxHops)
			c.audit(ctx, t.TaskID, "consent:hops_invalid", env.From, "rejected",
				"consent hop budget spent or inconsistent with signed auth_max_hops")
		case !c.consentGrantValid(p, env.From):
			p.Authorized = false
			c.logger.Warn("delegate consent grant failed verification; dropping authorized flag",
				"task", t.TaskID, "from", env.From)
			c.audit(ctx, t.TaskID, "consent:forged", "", "rejected",
				"invalid Ed25519 consent grant on delegate")
		case stripConsent:
			p.Authorized = false
			// A foreign consent is genuine but not ours: their user
			// approving the intent cannot silently stand in for THIS node's
			// operator approving an irreversible step on this machine —
			// either because the delegation path's least-trusting tier
			// strips it (a guarded relay is enough) or because the origin's
			// self-signed build makes its consent worth less under
			// accept.<tier>.self_signed. Dropping the grant lands the task
			// under the restricted tool face and parks any tier-2 step for
			// local approval — "their yes ≠ our yes". Set
			// accept.<tier>.foreign_consent: honor for the same-owner case
			// (an own VPS on an untrusted segment).
			c.logger.Info("foreign consent grant stripped by trust policy",
				"task", t.TaskID, "from", env.From)
			c.audit(ctx, t.TaskID, "consent:stripped", env.From, "applied", stripWhy)
		default:
			if p.AuthMaxHops > 0 && p.AuthHops > p.AuthMaxHops {
				p.AuthHops = p.AuthMaxHops
			}
			if err := c.store.SetAuthorizedGrant(ctx, t.TaskID, p.AuthSig, p.AuthPub, p.AuthTs); err != nil {
				// Recorded, not fatal. The task row already exists, so returning
				// here would strand it: nothing would ever answer the delegator.
				// An unstamped row is the safe failure — it fails closed at the
				// executor's defense gate rather than running unauthorized.
				c.logger.Error("adopt authorization failed", "task", t.TaskID, "err", err)
			}
		}
	}
	// A contract that arrives with a delegated task was authored on another
	// node and would be executed HERE, by this node's native executor, outside
	// the tier gate the task's own commands pass through. The origin keeps its
	// checks on its own row; this node does not take peer-authored commands as
	// its verification. Strip before the spec is persisted, so no later
	// requeue or restart can resurrect it.
	if cleaned, dropped := stripPeerAcceptance(p.SpecJSON); dropped {
		p.SpecJSON = cleaned
		c.audit(ctx, t.TaskID, "acceptance:stripped", env.From, "applied",
			"peer-supplied acceptance checks are not run on the executor")
	}
	// Persist the entry-model detail carried on the wire so the local queue
	// shows intent/context/complexity/risk even before execution starts.
	if err := c.store.SetDetail(ctx, t.TaskID, delegateDetail(p)); err != nil {
		// As above: losing the detail costs queue readability, not correctness.
		// Dropping the task costs both.
		c.logger.Error("set task detail failed", "task", t.TaskID, "err", err)
	}
	// Adopt the mesh budget the payload carries (docs/design/routing-and-scheduling.md): the row's remaining
	// delegation quota must reflect what the wire declared, or this node —
	// and every restart after it — would spend budget the mesh already used.
	// A nil budget marks a pre-budget peer: seed the default rather than
	// persisting an exhaustion marker the sender never meant.
	budget := scheduler.MaxDelegationBudget
	if p.DelegationBudget != nil {
		budget = *p.DelegationBudget
	}
	if err := c.store.SetDelegationBudget(ctx, t.TaskID, budget); err != nil {
		c.logger.Warn("adopt delegation budget", "task", t.TaskID, "err", err)
	}
	// The spawn generation travels the wire too (Depth; see docs/design/routing-and-scheduling.md): without it a
	// child delegated here would mint a fresh depth-0 view of a subtree
	// already near the cap, and this node's SpawnChildTask check would
	// approve grandchildren the origin's limit forbids.
	if p.Depth > 0 {
		if err := c.store.SetSpawnDepth(ctx, t.TaskID, p.Depth); err != nil {
			c.logger.Warn("adopt spawn depth", "task", t.TaskID, "err", err)
		}
	}
	// The depth bound travels with the generation (docs/design/routing-and-scheduling.md): the payload
	// advertises the tightest cap any hop enforced, and this node clamps it
	// against its own delegation.max_depth — never looser. The result lands
	// on the row so SpawnChildTask enforces min(local, inherited) for every
	// grandchild this task spawns here, restart or re-route notwithstanding.
	if p.MaxDepth > 0 {
		cap := c.delegateLimits().MaxDepth
		if p.MaxDepth < cap {
			cap = p.MaxDepth
		}
		if err := c.store.SetSpawnCap(ctx, t.TaskID, cap); err != nil {
			c.logger.Warn("adopt spawn cap", "task", t.TaskID, "err", err)
		}
	}
	// A scoped or isolated child carries the mode the origin's agent chose:
	// derive the same lock set here and stamp it on the row, so this node's
	// exec/queue locks honor it (disjoint siblings parallelize here too,
	// isolated ones lock nothing shared) instead of falling back to the
	// whole-project serialization the empty column would produce.
	if p.Project != "" && (len(p.Paths) > 0 || p.Isolate) {
		keys := childResourceKeys(t.TaskID, TaskInput{Project: p.Project, Paths: p.Paths, Isolate: p.Isolate, Requires: p.Requires, SpecJSON: p.SpecJSON})
		if err := c.store.SetResourceKeys(ctx, t.TaskID, keys); err != nil {
			c.logger.Warn("adopt child scope keys", "task", t.TaskID, "err", err)
		} else {
			t.ResourceKeys = keys
		}
		if paths := normalizeScopePaths(p.Paths); len(paths) > 0 {
			if err := c.store.SetScopePaths(ctx, t.TaskID, paths); err != nil {
				c.logger.Warn("adopt child scope paths", "task", t.TaskID, "err", err)
			} else {
				t.ScopePaths = paths
			}
		}
		if p.Isolate {
			if err := c.store.SetIsolate(ctx, t.TaskID, true); err != nil {
				c.logger.Warn("adopt child isolate", "task", t.TaskID, "err", err)
			} else {
				t.Isolate = true
			}
		}
	}
	// Same adoption for the token quota (docs/design/routing-and-scheduling.md): zero is the legacy/unbounded
	// default the column already carries, so only a declared remainder needs
	// persisting — and a negative wire value never reaches here (declined
	// above).
	if p.TokenBudget > 0 {
		if err := c.store.SetTokenBudget(ctx, t.TaskID, p.TokenBudget); err != nil {
			c.logger.Warn("adopt token budget", "task", t.TaskID, "err", err)
		}
	}
	// A delegated stage of a plan keeps its place in that plan and the artifacts
	// it must start from. Both are needed locally before execution: run() derives
	// the stage work dir from plan_id/stage_id, and fetchStageInputs pulls the
	// inputs from the nodes named here. The dependency graph is deliberately not
	// carried: only the node orchestrating the plan decides what runs next.
	if p.PlanID != "" || p.StageID != "" {
		if err := c.store.SetStage(ctx, t.TaskID, p.PlanID, p.StageID, nil); err != nil {
			c.logger.Error("set stage metadata failed", "task", t.TaskID, "err", err)
		}
		if len(p.Inputs) > 0 {
			if err := c.store.SetStageInputs(ctx, t.TaskID, p.Inputs); err != nil {
				c.logger.Error("set stage inputs failed", "task", t.TaskID, "err", err)
			}
		}
	} else if len(p.Inputs) > 0 {
		// A standalone task's inputs are its project tree. The column is the same
		// one a stage uses; run() pulls from it either way.
		if err := c.store.SetStageInputs(ctx, t.TaskID, p.Inputs); err != nil {
			c.logger.Error("set project inputs failed", "task", t.TaskID, "err", err)
		}
	}
	// Import any bundled artifacts carried in Fat Bundle (docs/protocol.md)
	if len(p.BundledArtifacts) > 0 && c.artifacts != nil {
		if _, err := c.ImportFatBundleArtifacts(ctx, p.BundledArtifacts); err != nil {
			c.logger.Warn("import bundled artifacts", "task", t.TaskID, "err", err)
		}
	}
	// The project's memory is unpacked here only for a MESH origin, which
	// admission auto-accepts anyway; that keeps a task parked for operator
	// review carrying its memory once approved. Any origin below mesh is
	// landed in handleLocalDelegate only after the trust gate — unpacking a
	// peer-supplied archive writes into this node's project directory, and an
	// `open` or refused origin must not get that write just by sending a
	// delegate. A forward hop carries the pack onward untouched.
	if c.meshOriginOf(ctx, chain, env.From) {
		c.landProjectPackForTask(ctx, t.TaskID, p.Project, p.ProjectPack)
	}
	// The wire-supplied timeout becomes this node's own lease on the task —
	// including the parked waiting_context state — so it must not exceed the
	// silence bound this node would grant itself. An unbounded value would let
	// a dead delegator's orphan squat an execution slot for as long as the
	// sender named; a live task never notices the cap because renewLease
	// extends the lease for as long as execution actually runs.
	if max := c.lease().Milliseconds(); p.TimeoutMS > max {
		p.TimeoutMS = max
	}
	if p.TimeoutMS > 0 {
		if err := c.store.SetLease(ctx, t.TaskID, p.TimeoutMS); err != nil {
			// The default lease still applies, so this is a warning, not a fail.
			c.logger.Warn("set lease failed, using default", "task", t.TaskID, "err", err)
		}
	}

	required := delegateRequired(p)
	var decision scheduler.Decision
	if strings.TrimSpace(p.TargetNode) != "" {
		// The pin is re-evaluated per hop: resolving to self accepts and runs
		// the task here; resolving onward forwards toward the named node;
		// resolving nowhere declines honestly. What it never does is fall
		// through to scored ranking — the pin names the destination, not a
		// preference.
		decision = c.routePinned(ctx, p.TargetNode, chain, required, resourceRequirement(p.ResourceJSON), p.SpecJSON)
	} else {
		// Trust zones (experimental): a next hop whose send ceiling cannot
		// hold what this delegate carries is not a candidate — the task
		// routes around it instead of arriving stripped of a need.
		decision = scheduler.RouteP(c.nodeID, chain,
			c.eligibleForSend(ctx, trust.NeedsOf(p), c.onlineEmployees(ctx)),
			c.localMatch(p.SpecJSON), required, resourceRequirement(p.ResourceJSON),
			p.PreferredNode, p.Project)
	}

	switch decision.Action {
	case scheduler.ActionLocal:
		c.handleLocalDelegate(ctx, env, t.TaskID, p, required, chain)
	case scheduler.ActionForward:
		// Sub-scheduler: hand the task to a capable peer. The peer's result
		// arrives later via handleResult, which relays it up the chain — so no
		// immediate reply to the parent here.
		//
		// Hop-limited consent (S2-8): the tier-2 consent minted at the origin
		// decays one hop per relay. This node already adopted it for its own
		// copy above; the copy forwarded onward carries one hop less, and once
		// the hops are spent the consent is cleared so a distant executor asks
		// for fresh approval instead of running irreversible work under a
		// consent it was never granted. A payload with AuthHops == 0 is a
		// legacy/unlimited sender and keeps propagating as before.
		forward := p
		if forward.Authorized {
			if forward.AuthMaxHops > 0 {
				if forward.AuthHops <= 0 {
					forward.Authorized = false
				} else if forward.AuthHops > forward.AuthMaxHops {
					forward.AuthHops = forward.AuthMaxHops
				}
			}
			if forward.Authorized && forward.AuthHops > 0 {
				forward.AuthHops--
				if forward.AuthHops == 0 {
					forward.Authorized = false
				}
			}
		}
		if err := c.forwardDelegated(ctx, t.TaskID, decision.Target, forward, chain); err != nil {
			c.logger.Warn("forward delegated", "task", t.TaskID, "target", decision.Target, "err", err)
			c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{
				TaskID: t.TaskID, AttemptID: p.AttemptID, Reason: err.Error(),
			})
			c.terminalizeDeclined(ctx, t.TaskID, err.Error())
		}
	case scheduler.ActionDecline:
		c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{
			TaskID: t.TaskID, AttemptID: p.AttemptID, Reason: decision.Reason,
		})
		c.terminalizeDeclined(ctx, t.TaskID, decision.Reason)
	}
}

// terminalizeDeclined moves a locally-created task row to a terminal state when
// this node declines to run it (no matching capability, or a failed forward).
// Without this the row lingers in submitted/queued/dispatched, polluting the
// queue and — on restart — being resurrected by Recover. Cancel is the only
// terminal transition legal from every pre-execution state.
func (c *Core) terminalizeDeclined(ctx context.Context, taskID, reason string) {
	if err := c.store.Cancel(ctx, taskID); err != nil {
		c.logger.Warn("terminalize declined task", "task", taskID, "err", err)
	}
}

// meshOriginOf reports whether a delegate's ORIGIN (chain[0], falling back to
// the carrier for a legacy payload with no chain) sits in the mesh trust
// zone. Mesh is auto-admitted by the accept policy, which is what lets the
// project pack land before routing without opening a write to a peer the gate
// would refuse or park.
func (c *Core) meshOriginOf(ctx context.Context, chain []string, from string) bool {
	origin := from
	if len(chain) > 0 && chain[0] != "" {
		origin = chain[0]
	}
	return c.peerTrustOf(ctx, origin) == trust.Mesh
}

// landProjectPackForTask is the degraded-not-fatal wrapper around the unpack:
// a task without its memory still runs, and the gap is recorded so the
// operator can see why context was thin.
func (c *Core) landProjectPackForTask(ctx context.Context, taskID, project string, pack []byte) {
	if err := c.landProjectPack(project, pack); err != nil {
		if c.store == nil {
			return
		}
		if recordErr := c.store.RecordEvent(ctx, taskID, EvContextDegraded, map[string]any{
			"stage": "land_memory", "project": project, "err": err.Error(),
		}); recordErr != nil {
			c.logger.Error("record context degraded event failed", "err", recordErr)
		}
	}
}

// handleLocalDelegate runs a task this node can execute, resolving its context
// first (docs/design/execution-and-defense.md). A pointer hit executes immediately (zero transfer);
// a pointer miss parks the task in waiting_context and fetches the snapshot
// from the source node; summary and inline-full need no fetch.
//
// Capacity-driven accept/decline (DCPS τ_adp mapping; see docs/design/routing-and-scheduling.md): a node
// whose execution slots are full declines instead of silently queueing, so the
// delegator learns immediately and can re-route to a peer with free capacity.
func (c *Core) handleLocalDelegate(ctx context.Context, env bus.Envelope, taskID string, p bus.TaskDelegatePayload, required []string, chain []string) {
	if c.node != nil && c.node.draining(ctx) {
		// Maintenance drain (Track 2): decline new work so the delegator
		// re-routes, while tasks already in flight finish undisturbed.
		c.logger.Info("declining delegated task: node draining", "task", taskID)
		c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{TaskID: taskID, AttemptID: p.AttemptID, Reason: "node draining"})
		c.terminalizeDeclined(ctx, taskID, "node draining")
		return
	}
	// Trust-zone admission (experimental): the origin's tier decides whether
	// push-mode work is even admissible, and the tier's accept policy may
	// refuse it or park it for this node's operator before a slot is ever
	// reserved. mesh resolves to admit — an all-mesh fleet takes this branch
	// unconditionally, exactly as before.
	if adm := c.admitDelegate(ctx, taskID, p, chain, env.From); !adm.admit {
		if adm.review {
			c.parkDelegateReview(ctx, env, taskID, adm.reason, p.AttemptID)
			return
		}
		c.logger.Info("declining delegated task: trust admission", "task", taskID,
			"reason", adm.reason, "code", adm.code, "from", env.From)
		c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{
			TaskID: taskID, AttemptID: p.AttemptID, Reason: adm.reason, ReasonCode: adm.code,
		})
		c.terminalizeDeclined(ctx, taskID, adm.reason)
		return
	}
	// Admission passed: only now may a sub-mesh origin's project memory be
	// unpacked into this node's project directory. Mesh origins already
	// landed it before routing (see handleDelegate); landing twice would just
	// re-extract the same tree, so it is skipped here.
	if !c.meshOriginOf(ctx, chain, env.From) {
		c.landProjectPackForTask(ctx, taskID, p.Project, p.ProjectPack)
	}
	release, ok := c.reserveCapacity(ctx)
	if !ok {
		c.logger.Info("declining delegated task: capacity full", "task", taskID)
		c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{TaskID: taskID, AttemptID: p.AttemptID, Reason: "capacity full"})
		c.terminalizeDeclined(ctx, taskID, "capacity full")
		return
	}
	c.proceedLocalDelegate(ctx, env, taskID, p, required, chain, release)
}

// parkDelegateReview holds a just-arrived delegate for this node's operator
// under the tier's accept mode "review". The row was saved by handleDelegate
// before the gate ran, so the admission park reuses the ordinary review →
// approve lifecycle: `panda approve` queues it, the queue scheduler runs it
// here, and the finished result rides back along chain. The delegator sees a
// held task — holdReviewUpstream renews its lease with progress beats and
// marks the first beat "held for operator admission review", so its copy
// waits rather than expiring into a misdiagnosed re-route.
func (c *Core) parkDelegateReview(ctx context.Context, env bus.Envelope, taskID string, reason, attemptID string) {
	err := c.store.transitionToReview(ctx, taskID, StateSubmitted, StateReview,
		c.nodeID, EvReview, map[string]any{"reason": reason}, ApprovalAdmissionReview)
	if err == nil {
		c.logger.Info("delegated task parked for admission review", "task", taskID)
		c.holdReviewUpstream(ctx, taskID)
		return
	}
	// A park that failed to persist must not silently drop the delegate:
	// fall back to declining so the delegator can re-route honestly.
	c.logger.Warn("delegate admission park failed; declining instead",
		"task", taskID, "err", err)
	c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{
		TaskID: taskID, AttemptID: attemptID, Reason: "admission review park failed", ReasonCode: bus.DeclineCodeTrustRefused,
	})
	c.terminalizeDeclined(ctx, taskID, "admission review park failed")
}

// holdReviewUpstream keeps the delegator's copy of an admission-parked task
// alive while it waits on this node's operator. Nothing executes for a parked
// row, so nothing renews its lease — left alone the delegator's lease monitor
// would expire the task mid-review and re-route the same work to a second
// node, racing a later approval. A progress beat each lease tick marks the
// custody "held, deciding" up the chain — the first beat carries a note so
// `task logs` on the delegator shows why the task is quiet; later beats are
// noteless so a long hold does not spam its audit trail. The loop exits when
// the row leaves review — approval hands it to the queue (whose run renews
// its own lease), a reject or cancel ends it.
func (c *Core) holdReviewUpstream(ctx context.Context, taskID string) {
	t, err := c.store.Get(ctx, taskID)
	if err != nil || t.State != StateReview || len(t.Chain) <= 1 {
		return
	}
	if _, dup := c.reviewHolds.LoadOrStore(taskID, struct{}{}); dup {
		return // a hold is already beating for this row — don't stack loops
	}
	interval := c.lease() / leaseRenewDivisor
	if interval < minLeaseRenewInterval {
		interval = minLeaseRenewInterval
	}
	beat := func(ctx context.Context, attemptID, note string) {
		beatCtx, cancel := context.WithTimeout(ctx, interval)
		defer cancel()
		c.relayToParent(beatCtx, bus.MsgTaskProgress, t.Chain,
			bus.TaskProgressPayload{TaskID: taskID, AttemptID: attemptID, Note: note})
	}
	beat(ctx, t.AttemptID, "held for operator admission review (trust zone)")
	if !c.goWork("review hold "+taskID, func() {
		defer c.reviewHolds.Delete(taskID)
		tk := time.NewTicker(interval)
		defer tk.Stop()
		// The hold is bounded: a review parked past a full day has become a
		// stall, and the delegator's lease expiring then is the honest answer
		// — not a custody claim that silently outlives the work's relevance.
		holdCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultDTNTTL)
		defer cancel()
		for {
			select {
			case <-tk.C:
			case <-c.workStop:
				return
			case <-holdCtx.Done():
				return
			}
			cur, gerr := c.store.Get(holdCtx, taskID)
			if gerr != nil || cur.State != StateReview {
				return
			}
			beat(holdCtx, cur.AttemptID, "")
		}
	}) {
		c.reviewHolds.Delete(taskID)
	}
}

// resumeReviewHolds restarts the upstream hold for every remote-origin task
// still parked in review after a restart — the keepalive lives in memory, so
// a daemon bounce would otherwise silently drop the beats and let the
// delegator's lease expire mid-review exactly as if the hold never existed.
// Covers any remote review row (trust admission park and the older defense
// park share the expiry hazard); holdReviewUpstream itself skips local rows.
func (c *Core) resumeReviewHolds(ctx context.Context) {
	rows, err := c.store.ListByState(ctx, StateReview)
	if err != nil {
		c.logger.Debug("resume review holds: list failed", "err", err)
		return
	}
	for _, t := range rows {
		if len(t.Chain) > 1 {
			c.holdReviewUpstream(ctx, t.TaskID)
		}
	}
}

// proceedLocalDelegate is the post-admission body of handleLocalDelegate,
// split out so a task resumed from an artifact-push park re-enters the same
// context-resolution and execution path without taking a second capacity
// reservation (its parked row was countable the whole wait). The release
// contract is unchanged: held until the row claims a countable slot, fired
// on every early return instead.
func (c *Core) proceedLocalDelegate(ctx context.Context, env bus.Envelope, taskID string, p bus.TaskDelegatePayload, required []string, chain []string, release func()) {
	level := p.ContextLevel
	hash := p.ContextHash

	if level == "full" && len(p.ContextData) > 0 {
		// Inline snapshot: cache it and proceed without a round-trip — but only
		// after the same integrity check handleContextAck applies. Put keys the
		// entry on the caller-supplied hash without verifying it, so an
		// unchecked blob would be cached under a name its bytes do not hash to
		// (M1): a later pointer fetch for that hash would then hand the
		// executor attacker-chosen context that verifies "correctly".
		if hash == "" || ctxstore.Hash(p.ContextData) != hash {
			c.logger.Warn("inline context hash mismatch", "task", taskID, "hash", hash)
			c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{
				TaskID: taskID, AttemptID: p.AttemptID, Reason: "inline context hash mismatch",
			})
			c.terminalizeDeclined(ctx, taskID, "inline context hash mismatch")
			release()
			return
		}
		if err := c.ctx.Put(ctx, hash, p.ContextType, p.ContextData, nil); err != nil {
			c.logger.Warn("store inline context", "task", taskID, "err", err)
		}
	}

	// docs/protocol.md fat-push: a dtn task's payload may still be on the wire behind the
	// delegate. Failing now — the old outcome — would defeat the push; the
	// task parks in waiting_context until every missing input verifies or the
	// bundle's own deadline expires. Live-transport tasks keep the pull path
	// inside run(), which fails fast as before.
	if p.Transport == "dtn" {
		if missing := c.missingPushInputs(p); len(missing) > 0 {
			c.parkForArtifactPush(ctx, env, taskID, p, required, missing, release)
			return
		}
	}

	if level == "pointer" && hash != "" {
		if ok, _ := c.ctx.Contains(ctx, hash); !ok {
			if err := c.prepare(ctx, taskID); err != nil {
				c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{TaskID: taskID, AttemptID: p.AttemptID, Reason: err.Error()})
				release()
				return
			}
			// A task parked in waiting_context must carry a lease (P1-6):
			// without one the timeout monitor never scans it, and if the
			// context_fetch answer never arrives the task — and its pendingCtx
			// entry — would leak forever. Fall back to the default delegation
			// deadline when the wire carried no explicit timeout. Stamp the
			// lease BEFORE the state flip: the flip is the last write, so a
			// reader that observes waiting_context — the expiry sweep, the
			// exec-hold check, a poller like TestWaitingContextCarriesLease —
			// always finds the lease already there.
			timeoutMS := p.TimeoutMS
			if timeoutMS <= 0 {
				timeoutMS = c.lease().Milliseconds()
			}
			if err := c.store.SetLease(ctx, taskID, timeoutMS); err != nil {
				c.logger.Warn("lease waiting-context task", "task", taskID, "err", err)
			}
			if err := c.store.SetWaitingContext(ctx, taskID, c.nodeID); err != nil {
				c.reply(ctx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{TaskID: taskID, AttemptID: p.AttemptID, Reason: err.Error()})
				release()
				return
			}
			// The fetch goes to the peer that handed us the task, not the
			// origin: chain[0] is unreachable by construction on a partial
			// mesh (the very delegation topology that made the task
			// multi-hop), while env.From just sent us a frame. A
			// predecessor that does not hold the snapshot relays the fetch
			// up its own chain (relayContextFetch), so the origin's answer
			// still arrives — one hop at a time.
			src := env.From
			if src == "" {
				src = chain[0]
			}
			c.pendingCtx.Store(taskID, &pendingContext{intent: p.Intent, required: required, ctxType: p.ContextType, source: src, hash: hash, attempt: p.AttemptID, release: release})
			c.sendContextFetch(ctx, src, taskID, hash, p.ContextType)
			return
		}
	}

	// Execute asynchronously so the message loop stays responsive to
	// task_cancel while a long native/agent command runs. The result (or a
	// decline) is reported back via the env captured here.
	//
	// The run must NOT be bound to this handler's ctx: that ctx is the peer
	// connection's read loop, so a dropped link (a laptop lid, a Wi-Fi flap, a
	// NAT timeout) cancelled a task that was already executing here and the
	// delegator saw a failure for work that was in fact still running. The
	// task's own lifetime is governed by its lease, its deadline and
	// cancelRunning — the transport is not a supervisor.
	if !c.goWork("delegated exec "+taskID, func() {
		execCtx, cancel := detachedRunContext(ctx)
		defer cancel()
		result, err := c.execute(execCtx, taskID, p.Intent, required, release)
		if err != nil {
			if errors.Is(err, ErrCancelled) {
				c.logger.Info("task cancelled during execution", "task", taskID)
				return
			}
			if errors.Is(err, ErrAlreadyRunning) {
				// Another runner already owns the row (a duplicate delivery's
				// first invocation, a resume that raced ahead): it reports the
				// outcome through its own env, and declining here would cancel
				// a live task the delegator is waiting on.
				c.logger.Info("delegated task already running; standing down", "task", taskID)
				return
			}
			c.logger.Warn("route delegated task", "err", err, "task", taskID)
			c.reply(execCtx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{TaskID: taskID, AttemptID: p.AttemptID, Reason: err.Error()})
			// The decline tells the parent to re-route, but the local row must
			// not linger in submitted/queued: Recover would resurrect it on
			// restart as an orphan nobody dispatches (P1-9).
			c.terminalizeDeclined(execCtx, taskID, err.Error())
			return
		}
		// One execute call is one attempt; without the shared retry/review
		// loop a resumable watchdog stall (exit 124 + live session) reported
		// failure upstream where the identical local failure would have
		// checkpoint-resumed (observed: a peer-run task died on a 4-minute
		// silence kill holding a minted session). settleDelegated also maps
		// an exhausted-retry park to State:review so the delegator mirrors it.
		_, result, err = c.settleDelegated(execCtx, taskID, p.Intent, required, result)
		if err != nil {
			// ErrConflict means the row left the failed state under us — a
			// task_resume or a sibling runner claimed it: that runner owns the
			// reply now, and declining would race it. Same for ErrCancelled.
			if errors.Is(err, ErrCancelled) || errors.Is(err, ErrConflict) {
				c.logger.Info("task moved on during retry settlement", "task", taskID)
				return
			}
			c.logger.Warn("settle delegated task", "err", err, "task", taskID)
			c.reply(execCtx, env, bus.MsgTaskDecline, bus.TaskDeclinePayload{TaskID: taskID, AttemptID: p.AttemptID, Reason: err.Error()})
			c.terminalizeDeclined(execCtx, taskID, err.Error())
			return
		}
		relayed, rerr := c.replyWithDelivery(execCtx, env, bus.MsgTaskResult, result)
		if rerr != nil {
			c.logger.Warn("send task_result", "err", rerr, "task", taskID)
			// The delegator is unreachable at the moment the result is ready
			// (review P0-2): park it so the outcome is redelivered on reconnect
			// instead of the delegator's lease expiring into a false failed.
			if result.TaskID == "" {
				result.TaskID = taskID
			}
			c.outboxPersist(execCtx, env.From, result)
		} else if relayed {
			// A relay took the frame but did not confirm the final hop. Keep
			// custody until a direct send (or an idempotent duplicate) lands.
			if result.TaskID == "" {
				result.TaskID = taskID
			}
			c.logger.Info("task_result handed to transit; keeping outbox row", "task", taskID)
			c.outboxPersist(execCtx, env.From, result)
		} else {
			c.outboxDrop(execCtx, env.From, taskID)
		}
	}) && release != nil {
		release()
	}
}

// reserveCapacity claims one execution slot for an incoming delegated task
// (DCPS capacity-driven accept/decline; see docs/design/routing-and-scheduling.md): true unless the
// capability card declares a MaxConcurrent limit and the active-task count —
// plus the reservations already handed out — has reached it. A node with no
// declared limit always accepts (unknown capacity is not a limit); a
// load-count failure fails closed (declining is recoverable — the delegator
// re-routes — while over-committing a saturated node is not).
//
// The returned release must be called exactly once. The reservation is a
// promise: the row does not occupy a countable slot until it reaches
// running/waiting_context, and without the in-memory counter every delegate
// that arrived in the gap would read the same "active < max" and all accept
// (M14).
func (c *Core) reserveCapacity(ctx context.Context) (release func(), ok bool) {
	maxConcurrent := c.executionConcurrency()
	if maxConcurrent <= 0 {
		return func() {}, true
	}
	active, err := c.store.CountActive(ctx, c.nodeID)
	if err != nil {
		c.logger.Warn("count active tasks", "err", err)
		return nil, false
	}
	reserved := c.execSlots.Add(1)
	if active+int(reserved) > maxConcurrent {
		c.execSlots.Add(-1)
		return nil, false
	}
	var once sync.Once
	return func() { once.Do(func() { c.execSlots.Add(-1) }) }, true
}

// delegateRequired resolves the abilities a delegated task needs, defaulting
// to the context type when the payload carries no explicit requires.
func delegateRequired(p bus.TaskDelegatePayload) []string {
	if len(p.Requires) > 0 {
		return p.Requires
	}
	if p.ContextType != "" {
		return []string{p.ContextType}
	}
	return nil
}

// resourceRequirement decodes a task's declared hardware requirement into the
// form routing compares against a node's card. The task side is
// entry.ResourceProfile (floats — a model asked for "1.5 GiB" is a legitimate
// answer), the node side is ledger.ResourceProfile (whole units — a card declares
// the hardware that is physically there), so the crossing rounds *up*: needing
// 1.5 GiB of VRAM means an 1 GiB card will not do.
//
// An unparseable or absent profile is no requirement at all rather than an error.
// The field is optional, most tasks have none, and a task must not become
// unroutable because its resource hint was malformed.
func resourceRequirement(resourceJSON string) ledger.ResourceProfile {
	if resourceJSON == "" {
		return ledger.ResourceProfile{}
	}
	var want entry.ResourceProfile
	if err := json.Unmarshal([]byte(resourceJSON), &want); err != nil {
		return ledger.ResourceProfile{}
	}
	return ledger.ResourceProfile{
		CPU:          want.CPU,
		RAMGB:        int(math.Ceil(want.RAMGB)),
		GPUVRAMGB:    int(math.Ceil(want.GPUVRAMGB)),
		DurationHint: want.DurationHint,
	}
}

// Local admission considers the same roster and permissions as execution,
// including when this node is accepting a task from a peer.
func (c *Core) localMatch(specJSON string) func([]string) bool {
	return func(required []string) bool {
		ok, _ := c.localMatchReason(required, specJSON)
		return ok
	}
}

func (c *Core) localMatchReason(required []string, specJSON string) (bool, string) {
	router := c.currentRouter()
	if router == nil {
		return false, "no router on this node"
	}
	spec := routingTaskSpec(specJSON)
	router, err := taskRosterRouter(router, spec, required)
	if err != nil {
		return false, err.Error()
	}
	plan, err := router.DispatchTaskRoute(required, routingTraits(Task{}, spec))
	if err != nil {
		return false, err.Error()
	}
	if plan.Kind == "agent" && (defense.NormalizeMode(spec.PermissionMode) == defense.ModePlan || spec.Kind == entry.TaskInvestigation || spec.Kind == entry.TaskCodeQuestion) {
		if _, err := planModeAgent(router, plan); err != nil {
			return false, err.Error()
		}
	}
	return true, ""
}

// onlineEmployees returns the known online nodes (self included) from the
// local capability directory, with this node's own active-task count refreshed
// from the tasks table.
//
// The refresh matters now that routing scores this node against its peers: self's
// row is only as fresh as the last heartbeat tick, so a burst of tasks published
// in one breath would all be scored against a count of zero and all stay home —
// exactly the load-balancing case the scoring exists for. Peers' counts arrive by
// heartbeat and cannot be better than that; ours can, and it is one COUNT.
func (c *Core) onlineEmployees(ctx context.Context) []ledger.Node {
	nodes, err := ledger.Query(c.db, "online", "")
	if err != nil {
		c.logger.Warn("query employees", "err", err)
		return nil
	}
	var active int
	if err := c.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tasks WHERE state IN ('running','waiting_context')`).Scan(&active); err != nil {
		c.logger.Warn("count active tasks for routing", "err", err)
		return nodes
	}
	for i := range nodes {
		if scheduler.IsSelfRow(nodes[i].ID, c.nodeID) {
			nodes[i].Capacity.CurrentTasks = active
			break
		}
	}
	nodes = c.applyPeerBlockers(nodes)
	c.annotateReputation(ctx, nodes)
	return nodes
}

// applyPeerBlockers strips agents a peer's heartbeats report as circuit-open
// from that peer's ability set, so Route weighs the peer's failure history
// into candidate selection instead of learning it one bounce-decline at a
// time: a node whose only match for the task is a failing agent loses the
// match and the task routes to a healthier candidate directly. The self row
// is left alone — the local breaker is enforced at execution time (run),
// where a half-open trial can still clear the circuit.
func (c *Core) applyPeerBlockers(nodes []ledger.Node) []ledger.Node {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for i := range nodes {
		if scheduler.IsSelfRow(nodes[i].ID, c.nodeID) || len(nodes[i].Agents) == 0 {
			continue
		}
		blocked := c.peerBlocked[nodes[i].ID]
		if len(blocked) == 0 {
			continue
		}
		hit := false
		for _, name := range blocked {
			if _, ok := nodes[i].Agents[name]; ok {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		agents := make(map[string]ledger.Agent, len(nodes[i].Agents))
		for name, ag := range nodes[i].Agents {
			agents[name] = ag
		}
		for _, name := range blocked {
			delete(agents, name)
		}
		nodes[i].Agents = agents
	}
	return nodes
}

// defaultDelegateTimeout is the fallback task lease, used when the wire payload
// carries no explicit timeout and no config override is in force. It bounds how
// long a delegator waits on a *silent* executor before failing the task and
// propagating the failure upstream — not how long the work may take: a live
// executor heartbeats the lease (renewLease) for as long as it runs.
//
// It must stay above commander.AgentHardTimeout(); SetTimeouts enforces that
// for configured values.
const defaultDelegateTimeout = 20 * time.Minute

// forwardDelegated records the task as dispatched to target and sends the
// delegate onward, carrying the appended chain.
func (c *Core) forwardDelegated(ctx context.Context, taskID, target string, p bus.TaskDelegatePayload, chain []string) error {
	if err := c.store.Queue(ctx, taskID, c.nodeID); err != nil {
		return fmt.Errorf("queue: %w", err)
	}
	return c.dispatchDelegated(ctx, taskID, target, p, chain, false)
}

// defaultDTNTTL bounds how long a parked DTN task stays deliverable when the
// task itself declares no deadline (docs/protocol.md). Store-and-forward is measured in
// hours, not lease seconds.
const defaultDTNTTL = 24 * time.Hour

// delegationBudget resolves the remaining docs/design/routing-and-scheduling.md forward budget for taskID and
// spends one hop, returning what the wire should carry. The persisted row is
// authoritative — a received task's row was seeded from the wire on arrival —
// with the caller's payload as fallback for a row that has no record yet. An
// origin row (chain of self only, budget unset) seeds the default; a
// mid-chain task whose budget is spent is refused: decrementing a zero would
// launder the bound, since the receiver seeds its row from the wire.
func (c *Core) delegationBudget(ctx context.Context, taskID string, wireBudget int) (int, error) {
	if t, err := c.store.Get(ctx, taskID); err == nil {
		switch {
		case t.DelegationBudget < 0:
			return 0, scheduler.ErrBudgetExceeded
		case t.DelegationBudget > 0:
			wireBudget = t.DelegationBudget
		case len(t.Chain) <= 1 && wireBudget <= 0:
			wireBudget = scheduler.MaxDelegationBudget
		}
	}
	if wireBudget <= 0 {
		return 0, scheduler.ErrBudgetExceeded
	}
	return wireBudget - 1, nil
}

// derefBudget reads the wire's optional budget field (nil = pre-budget peer).
func derefBudget(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// tokenBudgetWire resolves the docs/design/routing-and-scheduling.md token quota the wire should carry for
// taskID. The persisted row is authoritative — local execution spend has
// already been deducted from it — so a stored non-zero value replaces the
// payload's. An exhausted row (-1) refuses the hop outright: forwarding it
// would let the next node spend quota the mesh already declared gone.
func (c *Core) tokenBudgetWire(ctx context.Context, taskID string, wireBudget int64) (int64, error) {
	if t, err := c.store.Get(ctx, taskID); err == nil && t.TokenBudget != 0 {
		wireBudget = t.TokenBudget
	}
	if wireBudget < 0 {
		return 0, scheduler.ErrBudgetExceeded
	}
	return wireBudget, nil
}

// dispatchDelegated is forwardDelegated for a task already in queued state —
// e.g. a declined task being re-routed (P1-5), where Decline already moved it
// dispatched -> queued and a second queue transition would conflict.
func (c *Core) dispatchDelegated(ctx context.Context, taskID, target string, p bus.TaskDelegatePayload, chain []string, awaitRevival bool) error {
	if err := c.requireArtifactProtocol(ctx, target, p.SpecJSON); err != nil {
		return err
	}
	// Trust-zone send ceiling (experimental): clamp the payload to what this
	// next hop's tier may receive, BEFORE any budget is spent or the dispatch
	// is recorded. A target whose ceiling strips a need the task cannot run
	// without is refused outright — the caller re-routes or fails honestly
	// rather than shipping a lobotomized delegate. mesh resolves to a no-op
	// policy, so a fleet that never opted in runs this as a pure pass-through.
	if !c.clampForPeer(target, &p) {
		return fmt.Errorf("peer %s trust ceiling refuses the task's needs (%s)", target, bus.DeclineCodeTrustCeiling)
	}
	// docs/design/routing-and-scheduling.md mesh budget: every forward hop spends one delegation, on the wire
	// and in the row, so the mesh-wide bound survives restarts and relays.
	remaining, err := c.delegationBudget(ctx, taskID, derefBudget(p.DelegationBudget))
	if err != nil {
		return err
	}
	p.DelegationBudget = &remaining
	tokens, err := c.tokenBudgetWire(ctx, taskID, p.TokenBudget)
	if err != nil {
		return err
	}
	p.TokenBudget = tokens
	// Dispatch records the new delegation target on the audit trail — the
	// supersede check must read the PREVIOUS target first, so it runs before
	// the transition, not after.
	c.supersedeTarget(ctx, taskID, target)
	if err := c.store.Dispatch(ctx, taskID, c.nodeID, target); err != nil {
		return fmt.Errorf("dispatch: %w", err)
	}
	dtn := p.Transport == "dtn"
	// A hard-pinned task shares DTN's delivery contract: the named peer is the
	// only acceptable destination, so a dead link means park-and-wait — and a
	// parked copy must hold no lease. An expiry ticking while custody still
	// intends delivery would fail the local row, and the real result would
	// land on a terminal task after the peer's reconnect.
	pinned := p.TargetNode != ""
	// awaitRevival extends the park contract to the one-executor mesh: when
	// the only capable node is the one whose custody just lapsed, a dead
	// link parks the delivery for its next hello instead of failing work
	// that has nowhere else to go.
	parkable := dtn || pinned || awaitRevival
	// The deadline a parked bundle or a deferred push lives under: the wire's
	// absolute TTL, else the default DTN lifetime. Computed once here because
	// both the fat-bundle attachment below and the send-failure park use it.
	pushDeadline := p.DeadlineUnix
	if pushDeadline <= 0 {
		pushDeadline = time.Now().Add(defaultDTNTTL).Unix()
	}
	park := parkable && !c.sendableTo(target)
	// Stamp a lease on the local copy so a dead executor is detected and the
	// failure propagated, instead of leaving this copy dispatched forever (D3).
	// The timeout is carried on the wire so every hop inherits the same
	// deadline. A DTN task is exempt (docs/protocol.md): a store-and-forward path has no
	// heartbeat to renew against, so the absolute DeadlineUnix is its bound.
	// A pinned task about to be parked is exempt for the same reason.
	timeoutMS := p.TimeoutMS
	if !park && !dtn {
		if timeoutMS <= 0 {
			timeoutMS = c.lease().Milliseconds()
			p.TimeoutMS = timeoutMS
		}
		if err := c.store.SetLease(ctx, taskID, timeoutMS); err != nil {
			return fmt.Errorf("set lease: %w", err)
		}
	} else if dtn {
		// Inline what fits the envelope; everything else becomes a chunked
		// push obligation the flush drains once the link carries the delegate.
		for _, h := range c.attachFatBundle(ctx, &p) {
			c.artifactPushEnqueue(ctx, target, taskID, h, pushDeadline)
		}
	}
	if dtn || park {
		// A DTN or to-be-parked copy holds no lease; its bound is the
		// absolute deadline (docs/protocol.md). Stamping it also marks the dispatched,
		// lease-less row as in-flight custody, so the stale-claim sweep does
		// not requeue a delegation that is merely riding store-and-forward.
		if derr := c.store.SetDeadlineIfUnset(ctx, taskID, pushDeadline); derr != nil {
			c.logger.Warn("delegate: stamp dtn deadline", "task", taskID, "err", derr)
		}
	}
	p.Chain = chain
	msgID, err := newUUID()
	if err != nil {
		return err
	}
	env, err := bus.NewEnvelope(bus.MsgTaskDelegate, c.nodeID, msgID, p)
	if err != nil {
		return err
	}
	env.To = target
	delivered := false
	var sendErr error
	if !park {
		sendErr = c.sendTo(target, env)
		delivered = sendErr == nil
	}
	if !delivered {
		kind := "dtn"
		if pinned && !dtn {
			kind = "pin"
		} else if awaitRevival {
			kind = "revive"
		}
		if !dtn {
			// Custody and a running lease are mutually exclusive. The row is
			// now parked in task_outbox, so a lease left stamped here would
			// expire 20 minutes later and requeue the task locally — the
			// parked bundle could then be delivered on the peer's next hello
			// and the same work would run twice, once on each node. Drop the
			// lease and bound the parked copy with the custody deadline
			// instead; flush re-stamps a lease when the bundle is handed over.
			if cerr := c.store.ClearLease(ctx, taskID); cerr != nil {
				c.logger.Warn("clear lease for parked task", "task", taskID, "err", cerr)
			}
			if derr := c.store.SetDeadlineIfUnset(ctx, taskID, pushDeadline); derr != nil {
				c.logger.Warn("delegate: stamp custody deadline", "task", taskID, "err", derr)
			}
		}
		// A parked cancel for this pair stood down the task's PREVIOUS
		// dispensation — the delegate being parked carries a newer attempt
		// that itself supersedes that custody, so a cancel landing after it
		// would kill the fresh run. Only dispensation-scoped rows go: a
		// parked tree cancel is a human's decision no delegate supersedes.
		c.cancelOutboxDropDispensation(ctx, target, taskID)
		c.logger.Info("delegation undeliverable; parked in task_outbox for the peer's next contact",
			"target", target, "task", taskID, "kind", kind, "err", sendErr)
		c.taskOutboxPersist(ctx, target, p, kind, pushDeadline)
	} else {
		c.logger.Info("forwarded delegated task", "task", taskID, "to", target)
		if dtn {
			// The delegate is on the wire — drain the push custody now rather
			// than waiting for the next sweep, so chunks follow the task into
			// the same contact window.
			c.goWork("outbox flush "+target, func() { c.outboxFlush(context.WithoutCancel(ctx), target) })
		}
	}
	// Persist the spent budget only once the hop is committed — sent or
	// parked. A build/lookup failure above leaves the row untouched so a
	// retry does not burn a second hop.
	if err := c.store.SetDelegationBudget(ctx, taskID, remaining); err != nil {
		c.logger.Warn("persist delegation budget", "task", taskID, "err", err)
	}
	// — Trace: this node handed the task one hop downstream (from=here,
	// to=target). Recorded on this node's copy so the origin's task detail
	// shows the outbound leg too.
	c.EvTrace(ctx, taskID, EvDelegationHop, map[string]any{
		"from_node":  c.nodeID,
		"to_node":    target,
		"via":        "direct",
		"chain":      chain,
		"attempt_id": p.AttemptID,
	})
	return nil
}

// delegateDetail maps the wire payload's entry-model fields onto the persisted
// TaskDetail. resource_json is not present on the Phase 1 wire format, so it is
// left empty until a later phase adds it.
func delegateDetail(p bus.TaskDelegatePayload) TaskDetail {
	specJSON := p.SpecJSON
	if p.TargetNode != "" || p.PreferredNode != "" {
		// The wire carries the canonical pin identity (k:<pubkey> when the
		// destination proved a key); persist THAT into spec.node so a later
		// local re-dispatch — restart recovery, a requeue — resolves by
		// identity instead of the raw name the origin user typed, which could
		// collide with a same-named ghost row on this node's directory.
		var m map[string]any
		if err := json.Unmarshal([]byte(specJSON), &m); err != nil || m == nil {
			m = map[string]any{}
		}
		if p.TargetNode != "" {
			m["node"] = p.TargetNode
		}
		if p.PreferredNode != "" {
			m["preferred"] = p.PreferredNode
		}
		if b, err := json.Marshal(m); err == nil {
			specJSON = string(b)
		}
	}
	if p.UserLocale != "" {
		var m map[string]any
		if err := json.Unmarshal([]byte(specJSON), &m); err == nil && m != nil {
			if _, ok := m["user_locale"]; !ok {
				m["user_locale"] = p.UserLocale
				if b, err := json.Marshal(m); err == nil {
					specJSON = string(b)
				}
			}
		} else if specJSON == "" {
			m = map[string]any{"user_locale": p.UserLocale}
			if b, err := json.Marshal(m); err == nil {
				specJSON = string(b)
			}
		}
	}
	return TaskDetail{
		ContextType:  p.ContextType,
		ContextHash:  p.ContextHash,
		Intent:       p.Intent,
		SpecJSON:     specJSON,
		Complexity:   p.Complexity,
		Risk:         p.Risk,
		ResourceJSON: p.ResourceJSON,
		Requires:     delegateRequired(p),
		UserLocale:   p.UserLocale,
		Transport:    p.Transport,
		DeadlineUnix: p.DeadlineUnix,
	}
}
