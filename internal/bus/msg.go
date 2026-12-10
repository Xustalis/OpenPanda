// SPDX-License-Identifier: AGPL-3.0-or-later

// Package bus implements the WebSocket transport and wire protocol for
// node-to-node task delegation (docs/protocol.md).
package bus

import (
	"encoding/json"
	"fmt"
)

// Message types. These strings are the routing key in the envelope's "type"
// field and are part of the cross-node protocol.
const (
	MsgHello = "hello"
	// MsgHelloReject is the only pre-auth frame a server sends back: the
	// peer's hello failed verification, and this is the reason it is about
	// to be dropped. Without it a rejected dialer saw "connected" then EOF —
	// indistinguishable from a network flap — and kept redialing forever.
	MsgHelloReject       = "hello_reject"
	MsgJoin              = "join"
	MsgHeartbeat         = "heartbeat"
	MsgTaskDelegate      = "task_delegate"
	MsgTaskAccept        = "task_accept"
	MsgTaskDecline       = "task_decline"
	MsgTaskProgress      = "task_progress"
	MsgTaskActivities    = "task_activities"
	MsgTaskActivityFetch = "task_activity_fetch"
	MsgTaskResult        = "task_result"
	MsgTaskRetry         = "task_retry"
	MsgTaskTransfer      = "task_transfer"
	MsgTaskCancel        = "task_cancel"
	// MsgTaskResume is the delegator's approval for a task the executor
	// parked in review for lack of tier-2 consent: the user granted it, and
	// the re-run belongs on the node that holds the task (its capability
	// match, context, and worktree), not wherever the approval was given.
	// With Payload.Accept set it is the mirror of that decision: the parked
	// copy closes as done instead of re-running (work that already ran was
	// accepted on the other side).
	MsgTaskResume = "task_resume"
	// MsgTaskMessage carries a sibling-board post between tasks of one scope
	// (plan stages, or a parent's delegate children). It is best-effort
	// signal traffic: member → scope owner → addressed fan-out copies, the
	// per-sender slot making a lost frame silently correctable by the next
	// post — which is why it carries no outbox of its own.
	MsgTaskMessage  = "task_message"
	MsgContextFetch = "context_fetch"
	MsgContextAck   = "context_ack"
	// Artifact transfer is a pull in fixed-size chunks: the node that needs a
	// task's output asks the node that holds it, one offset at a time. It is
	// chunked because a single frame may not exceed readLimit (4 MiB) and an
	// artifact is a build tree or a trained model.
	MsgArtifactFetch = "artifact_fetch"
	MsgArtifactChunk = "artifact_chunk"
	// Artifact push is the proactive half of the data plane (docs/protocol.md
	// fat-push): instead of waiting for the consumer to pull, the holder
	// streams chunks out of a persisted outbox. The receiver stages them on
	// disk and reports contiguous progress (status) plus the terminal
	// verification verdict (done) — the custody signals that let a transfer
	// resume from the receiver's own offset after a reconnect instead of
	// restarting a multi-hundred-MiB archive.
	MsgArtifactPush       = "artifact_push"
	MsgArtifactPushStatus = "artifact_push_status"
	MsgArtifactPushDone   = "artifact_push_done"
	// Agent horizontal negotiation signaling (docs/protocol.md).
	MsgAgentNegotiate = "agent_negotiate"
	MsgAgentGrant     = "agent_grant"
	MsgAgentYield     = "agent_yield"
	// MsgDTNBundle carries a signed CBOR DTN bundle (docs/protocol.md) on the wire: the
	// bundle — not a plain task_delegate — is the canonical form a
	// store-and-forward task takes once it leaves the origin, so a parked
	// row redelivers byte-identical signed data and a live DTN dispatch is
	// the same object as its outboxed copy.
	MsgDTNBundle = "dtn_bundle"
	// Punch coordination (docs/protocol.md). The offer/ready pair are control
	// envelopes routed through the mesh (direct conn or link-state next hop)
	// to arrange a UDP pinhole between two NAT-bound nodes; the actual
	// punching is raw punch/ack datagrams, not envelopes. TTL inside the
	// payload bounds the relay hops, and the receiver's msg-id dedup kills
	// any residual loop.
	MsgPunchOffer = "punch_offer"
	MsgPunchReady = "punch_ready"
	// MsgPunchWant is the auto-punch hint (cross-network mesh M3): the
	// sender tells the receiver "please send ME a punch_offer" — the fix
	// for the election's blind end, where only the lexicographically
	// larger node observed the send failure but the smaller one owns the
	// offerer role. It relays like punch_offer (TTL-bounded); a receiver
	// honoring it punches env.From.
	MsgPunchWant = "punch_want"
	// MsgTransit is the blind-relay envelope (cross-network mesh design M3):
	// it carries a sealed inner frame toward a destination the sender cannot
	// reach directly. Relays read only the payload's outer shell — the
	// destination's stable key, a decremented TTL and a byte size — never the
	// contents, which are end-to-end sealed under the destination's X25519
	// identity (or the member-level mesh seal when the peer published none).
	MsgTransit = "transit"
	// MsgDirPull/MsgDirRows are the epidemic directory sync pair
	// (cross-network mesh design M1). A heartbeat's dir_digest mismatch
	// prompts the receiver to send dir_pull carrying its id→content_hash
	// stamp table; the peer answers dir_rows with the differing/missing
	// signed rows plus a want list of the ids IT lacks, so one exchange
	// converges both sides. Old nodes ignore both frames — their digest
	// field is absent, their pull never comes, sync simply never starts.
	MsgDirPull = "dir_pull"
	MsgDirRows = "dir_rows"
	// MsgMemorySyncPull/MsgMemorySyncPush carry v0.2.0 personal long-term
	// memory, cognitive state, deletion receipts, and Open Vault incremental
	// replication between trusted mesh-tier peers across subnets (riding
	// direct WS, punched UDP, or E2E-sealed blind transit relay).
	MsgMemorySyncPull = "memory_sync_pull"
	MsgMemorySyncPush = "memory_sync_push"
	// MsgDialCheck/MsgDialCheckAck are the AutoNAT-style proof (cross-network
	// mesh M2/P5): a node that wants to CLAIM rendezvous asks peers to dial
	// its advertised address back. The ability is verified, not asserted —
	// the claim rides the capability card only after an ack says the dial
	// actually reached us.
	MsgDialCheck    = "dial_check"
	MsgDialCheckAck = "dial_check_ack"
	// Bluetooth-style LAN pairing (pair_hello is the ONLY frame accepted on
	// an unauthenticated connection besides hello — it runs an ephemeral
	// X25519 exchange so the two operators can compare a short code and the
	// responder can hand the shared secret over the sealed channel; see
	// internal/core/pairing.go).
	MsgPairHello  = "pair_hello"
	MsgPairReady  = "pair_ready"
	MsgPairSecret = "pair_secret"
	MsgPairReject = "pair_reject"
)

// Envelope is the JSON wire format (docs/protocol.md). MsgID is a UUIDv7
// used for dedup at the receiving end.
type Envelope struct {
	V       int             `json:"v"`
	Type    string          `json:"type"`
	MsgID   string          `json:"msg_id"`
	From    string          `json:"from"`
	To      string          `json:"to,omitempty"`
	TS      int64           `json:"ts"`
	Payload json.RawMessage `json:"payload,omitempty"`
	// BinaryPayload carries the raw body of a binary data frame — the
	// CapBinaryData wire form that lifts a payload's bulk bytes out of the
	// JSON. It is populated by the read path only and never marshals: a
	// re-marshal of the envelope (UDP route, outbox parking) reproduces the
	// JSON form, which is why binary frames are only used on direct conns.
	BinaryPayload []byte `json:"-"`
}

// NewEnvelope builds an envelope. msgID must be non-empty for idempotency.
//
// A payload that carries process output gets a chance to shrink first
// (wireClamper). The frame limit is this package's own constraint, so honouring
// it belongs here rather than in every caller: a sender is free to write a frame
// larger than readLimit, and the cost lands on the receiver, which closes the
// connection instead of delivering the message. Clamping at the point every
// message is built means a completed task cannot lose its result — and take the
// peer link with it — because its log was long.
func NewEnvelope(typ, from, msgID string, payload any) (Envelope, error) {
	// The id is the receiver's dedup key (see the Envelope doc): a message
	// sent without one arrives unreplayable-proof — the same frame delivered
	// twice executes its handler twice. Failing here, at construction, turns
	// a forgotten id into a visible error instead of silent idempotency loss.
	if msgID == "" {
		return Envelope{}, fmt.Errorf("message id required for %s", typ)
	}
	var raw json.RawMessage
	if payload != nil {
		if c, ok := payload.(wireClamper); ok {
			payload = c.clampForWire()
		}
		b, err := marshalPayload(payload)
		if err != nil {
			return Envelope{}, fmt.Errorf("marshal payload: %w", err)
		}
		raw = b
	}
	return Envelope{
		V: 1, Type: typ, MsgID: msgID, From: from, Payload: raw,
		TS: nowUnix(),
	}, nil
}

// wireClamper is a payload that knows how to bound its own oversized fields.
// clampForWire returns a clamped copy (payloads travel by value), so the
// caller's own struct is never mutated behind its back.
type wireClamper interface {
	clampForWire() any
}

// PayloadInto decodes the envelope payload into v.
func (e *Envelope) PayloadInto(v any) error {
	if len(e.Payload) == 0 {
		return nil
	}
	// The bulk carriers take the codec's single-pass decoder: their data
	// member is a megabyte of base64 whose stock decode is the receive side's
	// dominant cost (see payloads_codec.go). Type and target must agree, or a
	// caller naming the wrong struct for its message still gets the stock
	// decoder's answer.
	switch p := v.(type) {
	case *ArtifactChunkPayload:
		if e.Type == MsgArtifactChunk {
			if err := p.unmarshalWire(e.Payload); err != nil {
				return fmt.Errorf("decode %s payload: %w", e.Type, err)
			}
			return nil
		}
	case *ArtifactPushPayload:
		if e.Type == MsgArtifactPush {
			if err := p.unmarshalWire(e.Payload); err != nil {
				return fmt.Errorf("decode %s payload: %w", e.Type, err)
			}
			return nil
		}
	}
	if err := json.Unmarshal(e.Payload, v); err != nil {
		return fmt.Errorf("decode %s payload: %w", e.Type, err)
	}
	return nil
}

// nowUnix is a variable so tests can stub time.
var nowUnix = func() int64 { return unixNow() }
