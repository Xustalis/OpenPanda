// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/scheduler"
)

// PinnedNode exposes the hard pin a task carries (spec.node), for callers
// outside this package that render or reason about where the task is allowed
// to run. "" means unpinned — normal scored routing applies.
func PinnedNode(t Task) string { return targetNodeOf(t) }

// PreferredNode exposes the SOFT device hint a task carries (spec.preferred).
// It is the counterpart to PinnedNode and deliberately weaker: the scorer
// favours that node, and a miss falls back to the best remaining candidate
// with a route_fallback event. Nothing may treat a non-empty value here as a
// constraint — that is the bug the soft/hard split exists to prevent.
func PreferredNode(t Task) string { return preferredNodeOf(t) }

// pinResolution is the outcome of mapping a user-named HARD node reference
// (spec.node, task_submit's node, plan-stage node, --nodes) onto the
// capability directory. The reference is a HARD pin: once the user names a
// destination the task runs there, waits for it, or fails with the reason —
// it never silently reroutes to a higher-scored candidate. Soft scoring
// remains the default only for submissions that name nobody; --preferred is
// resolved by the scorer (PreferredNode) and never reaches this type.
type pinResolution struct {
	// targetID is the canonical directory row id the reference resolved to.
	// Empty when found is false.
	targetID string
	// node is the directory row the reference resolved to (capability and
	// fit checks read it), zero-valued when found is false.
	node ledger.Node
	// self marks the reference naming this node — execution stays local.
	self bool
	// found marks at least one directory row matching the reference (by row
	// id or display name, case-insensitive). An offline row still counts:
	// the pin is deliverable later even though the link is down now.
	found bool
	// online marks the resolved row currently advertising online status.
	online bool
	// ambiguous marks the reference matching several DISTINCT online rows —
	// a name collision the resolver refuses to guess at. Offline duplicates
	// resolve to their freshest row instead (ghost entries decay, the real
	// node's row is the one that beat most recently).
	ambiguous bool
	// viaLink marks a resolution that came from network configuration — the
	// addr→id bindings recorded at hello (peer_addrs) or a live authenticated
	// conn — rather than a directory row. The directory does not gossip: a
	// node configured to dial a peer it has never met holds no row for it,
	// and this fallback is what keeps the pin deliverable there. Callers
	// report it so the fallback is visible, never silent.
	viaLink bool
	// viaGraph marks a resolution that came from the gossiped topology: no
	// local row exists for the destination, but an online peer's Neighbors
	// advertisement names it — the node is real, just more than one hop away.
	// The forward goes to the path's first hop, and every hop re-resolves the
	// pin until it lands on a node that does hold the row.
	viaGraph bool
}

// resolvePin maps ref to a node in this node's directory view. Resolution
// order:
//
//  1. Self — the routing participant id, the self row's id, and the self
//     row's display name all resolve to local execution. Checking self
//     first keeps a forwarded pin landing on its destination even when the
//     executor's directory holds same-named ghost rows for other machines.
//  2. Online rows — an unambiguous online match wins outright.
//  3. Offline rows — the most recently seen match, so a name shared by
//     stale ghost entries still tracks the node that used it last.
//
// Two or more distinct ONLINE rows answering to one name resolve to
// ambiguous: pinning "the Mac" onto whichever duplicate happened to sort
// first is the silent-misrouting this resolver exists to kill.
func (c *Core) resolvePin(ctx context.Context, ref string) pinResolution {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return pinResolution{}
	}
	// A ref naming this node directly (instance id or stable key) resolves to
	// self without a directory row, so a pin survives a directory that has not
	// recorded this node yet.
	selfRef := strings.EqualFold(ref, c.nodeID) || strings.EqualFold(ref, c.selfStableID())
	// A "k:<pubkey>" ref names a stable identity, not an instance: resolve it
	// to pubkey-hex for row matching so a pin by stable key works on every
	// hop, including the target itself (whose self row id is its instance id).
	keyRef := strings.TrimPrefix(ref, stableIDPrefix)
	isKeyRef := strings.HasPrefix(ref, stableIDPrefix)
	nodes, err := ledger.Query(c.db, "", "")
	if err != nil {
		c.logger.Warn("resolve pin: directory query failed", "ref", ref, "err", err)
		if selfRef {
			// An explicit self-name still resolves on a broken directory: the
			// ref names this node's own live identity, no row needed.
			return pinResolution{self: true, found: true, online: true}
		}
		return pinResolution{}
	}
	var selfRow ledger.Node
	var onlineHit, staleHit ledger.Node
	var onlineCount, staleCount int
	for _, n := range nodes {
		if scheduler.IsSelfRow(n.ID, c.nodeID) {
			selfRow = n
			continue
		}
		matched := strings.EqualFold(n.ID, ref) || strings.EqualFold(n.Name, ref) ||
			strings.EqualFold(scheduler.NodeNamePart(n.ID), ref) ||
			(n.PubKey != "" && strings.EqualFold(n.PubKey, keyRef))
		if isKeyRef {
			matched = n.PubKey != "" && strings.EqualFold(n.PubKey, keyRef)
		}
		if !matched {
			continue
		}
		if n.Status == "online" {
			onlineCount++
			if onlineHit.ID == "" {
				onlineHit = n
			}
			continue
		}
		staleCount++
		if staleHit.ID == "" || n.LastSeen > staleHit.LastSeen {
			staleHit = n
		}
	}
	if selfRef || (selfRow.ID != "" &&
		(strings.EqualFold(ref, selfRow.ID) || strings.EqualFold(ref, selfRow.Name) ||
			strings.EqualFold(ref, scheduler.NodeNamePart(selfRow.ID)) ||
			(selfRow.PubKey != "" && strings.EqualFold(selfRow.PubKey, keyRef) &&
				(isKeyRef || strings.EqualFold(ref, selfRow.PubKey))))) {
		// The self row rides along so callers can run the same resource-fit
		// check on this node that a remote resolution would get; a node the
		// directory has not recorded yet yields a zero row, and Fits treats
		// an undeclared profile as unknown-permissive.
		return pinResolution{self: true, node: selfRow, found: true,
			online: selfRef || selfRow.Status == "online"}
	}
	switch {
	case onlineCount == 1:
		return pinResolution{targetID: onlineHit.ID, node: onlineHit, found: true, online: true}
	case onlineCount > 1:
		return pinResolution{found: true, online: true, ambiguous: true}
	case staleCount > 0:
		return pinResolution{targetID: staleHit.ID, node: staleHit, found: true}
	default:
		if res := c.resolvePinViaLink(ctx, ref); res.found {
			return res
		}
		return resolvePinViaGraph(ref, nodes, c.nodeID)
	}
}

// resolvePinViaLink is the directory fallback for a pin naming a peer this
// node knows only through its network configuration: the addr→id bindings
// recorded at hello (peer_addrs) plus the live conn registry. Without it, a
// `--preferred <addr>` declines "not in the directory" on a node whose
// directory simply never gossiped that peer — while a perfectly good
// configured link to it sits idle (the cross-subnet case, where LAN beacons
// cannot fill the gap). Security posture is unchanged: only an explicitly
// configured address or an already-authenticated live conn can produce an
// id; nothing a stranger says creates a resolution, and an unresolved ref
// still declines honestly.
func (c *Core) resolvePinViaLink(ctx context.Context, ref string) pinResolution {
	if c.db == nil {
		return pinResolution{}
	}
	live := map[string]bool{}
	c.mu.RLock()
	for id := range c.peers {
		live[id] = true
	}
	c.mu.RUnlock()
	bindings, err := ledger.PeerAddrBindings(c.db)
	if err != nil {
		c.logger.Warn("resolve pin: peer bindings", "ref", ref, "err", err)
		return pinResolution{}
	}
	// A ref naming a configured ADDRESS resolves through its binding: the
	// address is what the operator wrote down, and the binding says which
	// node answered it. An offline binding still resolves — the pin parks
	// for the peer's return, the same posture an offline directory row gets.
	for addr, id := range bindings {
		if strings.EqualFold(addr, ref) {
			return pinResolution{targetID: id, found: true, viaLink: true, online: live[id]}
		}
	}
	// Name/id refs match against the candidates (bindings' ids and live
	// conns): the node's config-name segment is how the operator refers to
	// it, even when its row never reached this directory.
	var hit string
	consider := func(id string) pinResolution {
		if !strings.EqualFold(id, ref) && !strings.EqualFold(scheduler.NodeNamePart(id), ref) {
			return pinResolution{}
		}
		if hit != "" && hit != id {
			return pinResolution{found: true, viaLink: true, ambiguous: true}
		}
		hit = id
		return pinResolution{}
	}
	for _, id := range bindings {
		if amb := consider(id); amb.ambiguous {
			return amb
		}
	}
	for id := range live {
		if amb := consider(id); amb.ambiguous {
			return amb
		}
	}
	if hit == "" {
		return pinResolution{}
	}
	return pinResolution{targetID: hit, found: true, viaLink: true, online: live[hit]}
}

// resolvePinViaGraph is the last-resort resolution for a pin naming a node
// this directory never gossiped a row for: a node visible only as a
// neighbour of a node we DO know. Mac↔Pi through Windows is the canonical
// case — Mac's directory holds the Windows row, whose Neighbors advertise
// "opi3b", and that edge is the only place the Pi exists at all. Without
// this, a `--preferred` or stage pin to a multi-hop node declines "not in
// the directory" while the unscored route reaches it fine.
//
// The match is against advertised neighbour ids (and their configured-name
// segments), the same forms a live-conn fallback accepts. Two or more
// DISTINCT advertised ids answering to one ref stay ambiguous — the same
// misrouting guard the row scan applies. A stable-identity ref (k:<pubkey>)
// cannot graph-resolve: no row means no pubkey is on file here, and the
// next hop needs a routable id to re-resolve against its own directory.
//
// Trust posture: the edge comes from an authenticated peer's own link-state
// advertisement — the same data unpinned graph routing already routes on —
// so believing it is no new trust. The pin's honesty contract is preserved
// downstream: the hop that does hold the destination's row runs the real
// capability fit, and the destination's own pin gate is the final check.
func resolvePinViaGraph(ref string, nodes []ledger.Node, self string) pinResolution {
	if strings.HasPrefix(ref, stableIDPrefix) {
		return pinResolution{}
	}
	var dest string
	var sawOnline bool
	ambiguous := false
	for _, n := range nodes {
		for _, nb := range n.Neighbors {
			if !strings.EqualFold(nb, ref) && !strings.EqualFold(scheduler.NodeNamePart(nb), ref) {
				continue
			}
			if dest == "" {
				dest = nb
			} else if !strings.EqualFold(dest, nb) {
				ambiguous = true
			}
			if n.Status == "online" || scheduler.IsSelfRow(n.ID, self) {
				sawOnline = true
			}
		}
	}
	switch {
	case dest == "":
		return pinResolution{}
	case ambiguous:
		return pinResolution{found: true, online: sawOnline, viaGraph: true, ambiguous: true}
	default:
		return pinResolution{targetID: dest, found: true, online: sawOnline, viaGraph: true}
	}
}

// pinGraphDirectory loads the directory rows RouteToFirstHop walks, plus this
// node's own row (the graph's source vertex). A query failure or a node with
// no self row yet yields a zero self — the path search then finds nothing,
// which reads identically to "no live path" and parks the pin honestly.
func (c *Core) pinGraphDirectory() (ledger.Node, []ledger.Node) {
	var self ledger.Node
	nodes, err := ledger.Query(c.db, "", "")
	if err != nil {
		c.logger.Warn("route pin: directory query failed", "err", err)
		return self, nil
	}
	for _, n := range nodes {
		if scheduler.IsSelfRow(n.ID, c.nodeID) {
			self = n
			break
		}
	}
	return self, nodes
}

// pinWireDest names the identity the task's pin should carry on the wire:
// the ultimate destination when the pin resolved through topology (the
// decision's Target is then only the first hop), the forward target itself
// otherwise.
func pinWireDest(d scheduler.Decision) string {
	if d.PinDest != "" {
		return d.PinDest
	}
	return d.Target
}

// pinRefHint explains a pin that resolved to no directory row. The common
// LAN case is a node whose signed beacon is arriving right now: online and
// reachable, but discovery deliberately keeps it out of the capability
// directory until an operator pairs it. A hard pin must still decline —
// resolving it to a different directory member would be a silent reroute —
// yet "not in the directory" reads as "the machine is gone" and offers no
// way forward. Name the exact command when the ref matches a live beacon.
func (c *Core) pinRefHint(ref string) string {
	const generic = "run `panda nodes` to list the fleet"
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return generic
	}
	c.autoDialMu.Lock()
	defer c.autoDialMu.Unlock()
	for id, cand := range c.autoDialCands {
		if !strings.EqualFold(id, ref) && !strings.EqualFold(cand.addr, ref) {
			continue
		}
		return fmt.Sprintf("visible on the LAN as %q but not paired — run `panda nodes admit %s` first, or `panda nodes` to list the fleet", id, id)
	}
	return generic
}

// routePinned produces the routing decision for a task carrying a hard node
// pin. Unlike scheduler.RouteP it never scores alternatives: the pin resolves
// to self (run locally — when this node can actually serve the task), to a
// directory row (forward — reachability is a delivery concern handled
// downstream, where a dead link parks rather than diverts), to several live
// rows (ambiguous — refuse to guess), or to nothing (decline honestly). A pin
// that names a node already in the chain declines too: re-entering a hop is
// the loop the chain exists to prevent, pin or not.
//
// Capability is part of the pin's honesty contract: a node the user named but
// that cannot serve the task's requires/profile declines up front with the
// missing ability named, instead of accepting and erroring mid-run.
func (c *Core) routePinned(ctx context.Context, ref string, chain []string,
	requires []string, resReq ledger.ResourceProfile, specJSON ...string) scheduler.Decision {
	res := c.resolvePin(ctx, ref)
	if !res.self && len(specJSON) > 0 {
		res.node = handoffCandidate(res.node, routingTaskSpec(specJSON[0]).AllowAgents)
	}
	switch {
	case res.self:
		// Local execution is a terminal sink, not a hop: a chain that already
		// contains this node is the normal origin-queued case, not a loop to
		// refuse (revisiting via delegation is rejected upstream by
		// AppendChain before this resolver runs).
		if len(requires) > 0 || len(specJSON) > 0 && specJSON[0] != "" {
			var spec string
			if len(specJSON) > 0 {
				spec = specJSON[0]
			}
			if ok, why := c.localMatchReason(requires, spec); !ok {
				// Name the failing check, not just the requirement: "cannot
				// satisfy [agent:claude_code]" is true of a missing CLI, an
				// unconfigured model and a dead relay alike, and the operator
				// cannot tell which of the three to go fix.
				reason := fmt.Sprintf("pinned node %q (this node) cannot satisfy requires %v", ref, requires)
				if why != "" {
					reason += " — " + why
				}
				return scheduler.Decision{Action: scheduler.ActionDecline, Reason: reason}
			}
		}
		// The same honesty a remote pin gets: the user's destination is
		// fixed, but a declared profile this node positively cannot fit is
		// still a decline, not a quiet under-provisioned run.
		if !res.node.Fits(resReq) {
			return scheduler.Decision{Action: scheduler.ActionDecline,
				Reason: fmt.Sprintf("pinned node %q (this node) does not fit the resource profile", ref)}
		}
		return scheduler.Decision{Action: scheduler.ActionLocal, Reason: "pinned to this node"}
	case res.ambiguous:
		what := "online rows"
		if res.viaGraph {
			what = "advertised neighbours"
		}
		return scheduler.Decision{Action: scheduler.ActionDecline,
			Reason: fmt.Sprintf("pinned node %q matches multiple %s; use the node id", ref, what)}
	case !res.found:
		return scheduler.Decision{Action: scheduler.ActionDecline,
			Reason: fmt.Sprintf("pinned node %q is not in the directory (%s)", ref, c.pinRefHint(ref))}
	case slices.Contains(chain, res.targetID):
		return scheduler.Decision{Action: scheduler.ActionDecline,
			Reason: fmt.Sprintf("pinned node %q is already in the delegation chain", ref)}
	case res.viaLink:
		// Resolved through network configuration, not the directory: forward
		// exactly where the user pointed and say so. There is no row to run
		// the capability checks against — the executor's own admission gate
		// is the honest check for a node this directory cannot see — and the
		// pin keeps its no-reroute contract: the target is fixed, delivery
		// parks for it when the link is down.
		return scheduler.Decision{Action: scheduler.ActionForward, Target: res.targetID,
			Reason: fmt.Sprintf("pinned to %s (configured peer — not in the local directory)", res.targetID)}
	case res.viaGraph:
		// Resolved through the gossiped topology only: the destination is
		// real (a peer advertises the edge) but its row — and therefore any
		// capability check — lives at least one hop out. The forward goes to
		// the cheapest path's first hop, which re-runs this resolver against
		// its fuller directory; the destination's own admission gate stays
		// the final check. No live path means the pin parks for one, exactly
		// the offline-row contract: the outbox holds custody until a link
		// advertises a way through.
		seen := make(map[string]bool, len(chain)+1)
		for _, n := range chain {
			seen[n] = true
		}
		self, nodes := c.pinGraphDirectory()
		if hop := scheduler.RouteToFirstHop(self, nodes, res.targetID, seen); hop != "" {
			return scheduler.Decision{Action: scheduler.ActionForward, Target: hop,
				PinDest: res.targetID,
				Reason:  fmt.Sprintf("pinned to %s — forwarded via %s (topology advertisement)", res.targetID, hop)}
		}
		return scheduler.Decision{Action: scheduler.ActionForward, Target: res.targetID,
			PinDest: res.targetID,
			Reason:  fmt.Sprintf("pinned to %s — no live path in the advertised topology; parking until reachable", res.targetID)}
	case len(requires) > 0 && !res.node.Matches(requires):
		return scheduler.Decision{Action: scheduler.ActionDecline,
			Reason: fmt.Sprintf("pinned node %q cannot satisfy requires %v", ref, requires)}
	case !res.node.Fits(resReq):
		return scheduler.Decision{Action: scheduler.ActionDecline,
			Reason: fmt.Sprintf("pinned node %q does not fit the resource profile", ref)}
	default:
		return scheduler.Decision{Action: scheduler.ActionForward, Target: res.targetID,
			Reason: fmt.Sprintf("pinned to %s", res.targetID)}
	}
}
