// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/ledger"
)

// rawDial opens a raw WebSocket to addr's control endpoint, so a test can send
// hand-crafted envelopes (including forged ones) that the typed client cannot.
func rawDial(t *testing.T, addr string) *websocket.Conn {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/ws", nil)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { ws.Close() })
	return ws
}

// startListener boots one core's WebSocket server and waits for it to
// accept. It is the same contract as startListen (which the rest of the
// package uses) — kept as a thin alias so the auth tests read in one piece.
func startListener(t *testing.T, c *Core, addr string) string {
	t.Helper()
	return startListen(t, context.Background(), c, addr)
}

// isTimeout reports whether err is a read-deadline (no frame) error rather than
// a real close.
func isTimeout(err error) bool {
	var netErr interface{ Timeout() bool }
	return errors.As(err, &netErr) && netErr.Timeout()
}

// expectHelloReject reads the one frame a rejecting listener owes a failed
// hello: a hello_reject carrying the fixed reason code, after which the
// connection closes. It returns the reason for the test to pin.
func expectHelloReject(t *testing.T, ws *websocket.Conn) string {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	var env bus.Envelope
	if err := ws.ReadJSON(&env); err != nil {
		t.Fatalf("read hello_reject: %v", err)
	}
	if env.Type != bus.MsgHelloReject {
		t.Fatalf("expected hello_reject, got %q", env.Type)
	}
	var p bus.HelloRejectPayload
	if err := env.PayloadInto(&p); err != nil {
		t.Fatalf("decode hello_reject: %v", err)
	}
	return p.Reason
}

// taskEventsContain reports whether any task_events data_json for taskID
// contains substr.
func taskEventsContain(c *Core, ctx context.Context, taskID, substr string) bool {
	evs, err := c.store.Events(ctx, taskID)
	if err != nil {
		return false
	}
	for _, e := range evs {
		if strings.Contains(e.DataJSON, substr) {
			return true
		}
	}
	return false
}

// TestRejectBadHelloSig verifies a hello carrying a bad HMAC is rejected: the
// peer is not registered, no hello reply is sent, and the one frame the
// listener owes the dialer is a hello_reject naming the reason (docs/protocol.md /
// P0-1) — without it the dialer saw "connected" then EOF and kept redialing.
func TestRejectBadHelloSig(t *testing.T) {
	ctx := context.Background()
	worker := newCoreWithNative(t, "worker", ledger.NativeAbility{ID: "sys:info", Command: "uname"})
	if err := worker.Register(ctx); err != nil {
		t.Fatalf("register: %v", err)
	}
	workerAddr := startListener(t, worker, "127.0.0.1:0")

	ws := rawDial(t, workerAddr)
	ts := time.Now().Unix()
	env, _ := bus.NewEnvelope(bus.MsgHello, "attacker", "h-1", bus.HelloPayload{
		NodeID: "attacker", Ver: "t", Ts: ts, Nonce: "n-wrong",
		Sig: bus.HelloSigN("wrong-secret", "attacker", ts, "n-wrong"),
	})
	if err := ws.WriteJSON(env); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	if reason := expectHelloReject(t, ws); reason != "auth" {
		t.Fatalf("hello_reject reason = %q, want auth", reason)
	}

	worker.mu.RLock()
	defer worker.mu.RUnlock()
	if _, ok := worker.peers["attacker"]; ok {
		t.Fatalf("attacker was registered despite a bad signature")
	}
}

// TestRejectEd25519OnlyHello proves a hello carrying a self-minted Ed25519
// identity but no valid shared-secret HMAC must not authenticate. Ed25519
// proves control of a self-asserted key — identity inside the mesh — while
// the HMAC is the mesh-membership proof. Before the fix, the Ed25519 branch
// alone passed VerifyHelloP: anyone who could reach the listener could mint a
// keypair, claim any node id, register as a peer, and delegate tasks — which
// is unauthenticated remote code execution on the node.
func TestRejectEd25519OnlyHello(t *testing.T) {
	ctx := context.Background()
	worker := newCoreWithNative(t, "worker", ledger.NativeAbility{ID: "sys:info", Command: "uname"})
	if err := worker.Register(ctx); err != nil {
		t.Fatalf("register: %v", err)
	}
	workerAddr := startListener(t, worker, "127.0.0.1:0")

	pub, priv, err := bus.GenerateNodeKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	ts := time.Now().Unix()
	const nonce = "attacker-nonce"
	mkHello := func(sig string) bus.Envelope {
		env, err := bus.NewEnvelope(bus.MsgHello, "attacker", "h-1", bus.HelloPayload{
			NodeID: "attacker", Ver: "t", Ts: ts, Nonce: nonce,
			PubKey: hex.EncodeToString(pub),
			EdSig:  bus.SignHelloEd(priv, "attacker", ts, nonce),
			Sig:    sig,
		})
		if err != nil {
			t.Fatalf("build hello: %v", err)
		}
		return env
	}

	// Shape 1: no HMAC at all — the Ed25519 pair alone must not admit. The
	// verdict frame is hello_reject(auth), never a hello reply.
	ws1 := rawDial(t, workerAddr)
	if err := ws1.WriteJSON(mkHello("")); err != nil {
		t.Fatalf("write ed25519-only hello: %v", err)
	}
	if reason := expectHelloReject(t, ws1); reason != "auth" {
		t.Fatalf("ed25519-only hello reject reason = %q, want auth", reason)
	}

	// Shape 2: Ed25519 pair plus a wrong-secret HMAC — same verdict.
	ws2 := rawDial(t, workerAddr)
	if err := ws2.WriteJSON(mkHello(bus.HelloSigN("wrong-secret", "attacker", ts, nonce))); err != nil {
		t.Fatalf("write ed25519+wrong-hmac hello: %v", err)
	}
	if reason := expectHelloReject(t, ws2); reason != "auth" {
		t.Fatalf("ed25519+wrong-hmac hello reject reason = %q, want auth", reason)
	}

	worker.mu.RLock()
	defer worker.mu.RUnlock()
	if _, ok := worker.peers["attacker"]; ok {
		t.Fatalf("attacker was registered without knowing the shared secret")
	}
}

// TestRejectEd25519OnlyHello shows the fix's negative case; the positive case
// (a correct secret plus a valid Ed25519 pair still authenticates) is covered
// by every startPair-based test, which signs both layers.

// TestRejectHelloClaimingSelfID: a peer must not claim this node's own node
// id — the registry would then route "to self" traffic onto a foreign conn.
func TestRejectHelloClaimingSelfID(t *testing.T) {
	ctx := context.Background()
	worker := newCoreWithNative(t, "worker-self", ledger.NativeAbility{ID: "sys:info", Command: "uname"})
	if err := worker.Register(ctx); err != nil {
		t.Fatalf("register: %v", err)
	}
	workerAddr := startListener(t, worker, "127.0.0.1:0")

	ws := rawDial(t, workerAddr)
	ts := time.Now().Unix()
	env, _ := bus.NewEnvelope(bus.MsgHello, "worker-self", "h-1", bus.HelloPayload{
		NodeID: "worker-self", Ver: "t", Ts: ts, Nonce: "n-self",
		Sig: bus.HelloSigN(testSharedSecret, "worker-self", ts, "n-self"),
	})
	if err := ws.WriteJSON(env); err != nil {
		t.Fatalf("write self-claiming hello: %v", err)
	}
	if reason := expectHelloReject(t, ws); reason != "identity" {
		t.Fatalf("self-claiming hello reject reason = %q, want identity", reason)
	}
	worker.mu.RLock()
	defer worker.mu.RUnlock()
	if _, ok := worker.peers["worker-self"]; ok {
		t.Fatalf("a peer was registered under our own node id")
	}
}

// TestRejectReplayedHello verifies the M24 single-use rule: a captured hello —
// one with a still-valid signature inside MaxHelloAge — must not authenticate a
// second connection. Two replay shapes are exercised: the verbatim frame, and
// the same signed payload under a fresh msg_id. The second is the important
// one: msg_id is not covered by the hello HMAC, so a dedup key that included
// it would let a replay dodge detection by rewriting an unsigned field.
func TestRejectReplayedHello(t *testing.T) {
	worker := newCoreWithNative(t, "worker", ledger.NativeAbility{ID: "sys:info", Command: "uname"})
	if err := worker.Register(context.Background()); err != nil {
		t.Fatalf("register: %v", err)
	}
	workerAddr := startListener(t, worker, "127.0.0.1:0")

	// One timestamp per test run: the three presentations must share it (that
	// is what makes the later ones replays), and it must still be inside
	// MaxHelloAge when this run executes. A package-level timestamp taken at
	// process start is not — under -race the core package runs longer than the
	// five-minute window, so a later iteration signs a hello that is already
	// stale and gets rejected on its first, legitimate presentation.
	ts := time.Now().Unix()
	mkHello := func(msgID string) bus.Envelope {
		env, err := bus.NewEnvelope(bus.MsgHello, "attacker", msgID, bus.HelloPayload{
			NodeID: "attacker", Ver: "t", Ts: ts, Nonce: "n-replay",
			Sig: bus.HelloSigN(testSharedSecret, "attacker", ts, "n-replay"),
		})
		if err != nil {
			t.Fatalf("build hello: %v", err)
		}
		return env
	}

	// First presentation: the signature is valid and unused, so it authenticates
	// and earns a hello reply.
	ws1 := rawDial(t, workerAddr)
	if err := ws1.WriteJSON(mkHello("h-1")); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	_ = ws1.SetReadDeadline(time.Now().Add(2 * time.Second))
	var reply bus.Envelope
	if err := ws1.ReadJSON(&reply); err != nil {
		t.Fatalf("read hello reply: %v", err)
	}
	if reply.Type != bus.MsgHello {
		t.Fatalf("expected hello reply, got %q", reply.Type)
	}

	// Replay verbatim on a second connection: same signature, same msg_id.
	ws2 := rawDial(t, workerAddr)
	if err := ws2.WriteJSON(mkHello("h-1")); err != nil {
		t.Fatalf("write verbatim replay: %v", err)
	}
	if reason := expectHelloReject(t, ws2); reason != "replay" {
		t.Fatalf("verbatim replay reject reason = %q, want replay", reason)
	}

	// Replay under a rewritten msg_id: the unsigned field must not matter.
	ws3 := rawDial(t, workerAddr)
	if err := ws3.WriteJSON(mkHello("h-2-different")); err != nil {
		t.Fatalf("write msgid-rewritten replay: %v", err)
	}
	if reason := expectHelloReject(t, ws3); reason != "replay" {
		t.Fatalf("msgid-rewritten replay reject reason = %q, want replay (dedup key must not include msg_id)", reason)
	}
}

// TestRejectSpoofedSender verifies that once a connection is authenticated as
// one node id, a message claiming a different sender is dropped and the
// connection is closed (identity binding; see docs/protocol.md).
func TestRejectSpoofedSender(t *testing.T) {
	ctx := context.Background()
	worker := newCoreWithNative(t, "worker", ledger.NativeAbility{ID: "sys:info", Command: "uname"})
	if err := worker.Register(ctx); err != nil {
		t.Fatalf("register: %v", err)
	}
	workerAddr := startListener(t, worker, "127.0.0.1:0")

	ws := rawDial(t, workerAddr)

	// Valid hello as "attacker".
	ts := time.Now().Unix()
	hello, _ := bus.NewEnvelope(bus.MsgHello, "attacker", "h-1", bus.HelloPayload{
		NodeID: "attacker", Ver: "t", Ts: ts, Nonce: "n-valid",
		Sig: bus.HelloSigN(testSharedSecret, "attacker", ts, "n-valid"),
	})
	if err := ws.WriteJSON(hello); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	var reply bus.Envelope
	if err := ws.ReadJSON(&reply); err != nil {
		t.Fatalf("read hello reply: %v", err)
	}
	if reply.Type != bus.MsgHello {
		t.Fatalf("expected hello reply, got %q", reply.Type)
	}

	// Spoof a different sender after authenticating as "attacker".
	spoof, _ := bus.NewEnvelope(bus.MsgTaskDelegate, "victim", "m-1", bus.TaskDelegatePayload{
		TaskID: "spoofed", Intent: "x", Requires: []string{"sys:info"}, Chain: []string{"victim"},
	})
	if err := ws.WriteJSON(spoof); err != nil {
		t.Fatalf("write spoofed delegate: %v", err)
	}

	// The worker must drop the connection (a non-timeout read error).
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := ws.ReadMessage(); err == nil || isTimeout(err) {
		t.Fatalf("expected connection closed after spoofed sender, got err=%v", err)
	}

	// The spoofed task must not have been created.
	if _, err := worker.store.Get(ctx, "spoofed"); err == nil {
		t.Fatalf("spoofed task was created")
	}
}

// TestDelegatedTier2CannotForgeAuthorization verifies a delegated task cannot
// escalate to tier-2 authorization: the wire payload no longer carries an
// authorized flag, so the worker reads it from the DB (default false) and denies
// the tier-2 command (docs/protocol.md). The denial parks the task in review
// — the same shape as the local refusal — rather than failing it, so the
// delegator's user can resolve it by approving the re-run.
func TestDelegatedTier2CannotForgeAuthorization(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	entry := newCore(t, "entry-t2")
	worker := newCoreWithNative(t, "worker-t2", ledger.NativeAbility{
		ID: "sys:tier2", Command: "echo", Args: []string{"hello"}, Tier: 2,
	})
	startPair(t, ctx, entry, worker)

	env, _ := bus.NewEnvelope(bus.MsgTaskDelegate, "entry-t2", "m1", bus.TaskDelegatePayload{
		TaskID: "tier2-forged", Intent: "run tier2", Requires: []string{"sys:tier2"},
		Chain: []string{"entry-t2"},
	})
	if err := entry.sendTo("worker-t2", env); err != nil {
		t.Fatalf("delegate: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		tk, err := worker.store.Get(ctx, "tier2-forged")
		if err == nil && tk.State == StateReview {
			if tk.Authorized {
				t.Fatalf("delegated task was authorized; the wire must not set authorized")
			}
			if !taskEventsContain(worker, ctx, "tier2-forged", "requires authorization") {
				t.Fatalf("expected tier-2 denial in task events")
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	tk, err := worker.store.Get(ctx, "tier2-forged")
	if err != nil {
		t.Fatalf("worker never created tier-2 task: %v", err)
	}
	evs, _ := worker.store.Events(ctx, "tier2-forged")
	t.Logf("worker task state=%s authorized=%v events=%d", tk.State, tk.Authorized, len(evs))
	for _, e := range evs {
		t.Logf("  event %s data=%s", e.Type, e.DataJSON)
	}
	t.Fatalf("worker did not park refused tier-2 delegated task within deadline")
}

// TestLocalTier2AuthorizedRuns is the positive contrast: a local task with
// explicit user authorization may run a tier-2 command, proving authorization is
// server-side state that only the local entry path can set.
func TestLocalTier2AuthorizedRuns(t *testing.T) {
	ctx := context.Background()
	c := newCoreWithNative(t, "local-t2", ledger.NativeAbility{
		ID: "sys:tier2", Command: "echo", Args: []string{"hello"}, Tier: 2,
	})
	task, result, err := c.SubmitLocal(ctx, TaskInput{
		Title: "tier2", Intent: "run tier2", Requires: []string{"sys:tier2"}, Authorized: true,
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if task.State != StateDone {
		t.Fatalf("local authorized tier-2 state = %s, want done", task.State)
	}
	if !result.OK {
		t.Fatalf("local authorized tier-2 run failed: %s", result.Stderr)
	}
}

// TestDelegateStampsRemoteProvenance pins the provenance contract: rows
// created from a delegate envelope are stamped remote at intake (the flag,
// not the peer-supplied chain, decides the restricted tool face), a chain
// claiming we authored the task is refused as a loop before a row exists,
// and the local submit path stays local.
func TestDelegateStampsRemoteProvenance(t *testing.T) {
	ctx := context.Background()
	c := newCore(t, "victim-node")

	// A member writes chain=[us, sender] — claiming we authored the task —
	// to dodge remote detection. The loop guard refuses it at intake.
	forge, err := bus.NewEnvelope(bus.MsgTaskDelegate, "attacker", "m-forge", bus.TaskDelegatePayload{
		TaskID: "forged-origin", Intent: "rm -rf ~", Requires: []string{"sys:info"},
		Chain: []string{"victim-node", "attacker"},
	})
	if err != nil {
		t.Fatalf("new envelope: %v", err)
	}
	c.handleDelegate(ctx, forge)
	if _, err := c.store.Get(ctx, "forged-origin"); err == nil {
		t.Fatalf("chain claiming self-authored task was stored")
	}

	// An honest remote chain still lands — stamped remote.
	env, err := bus.NewEnvelope(bus.MsgTaskDelegate, "origin-node", "m-honest", bus.TaskDelegatePayload{
		TaskID: "honest-remote", Intent: "summarize", Requires: []string{"sys:info"},
		Chain: []string{"origin-node"},
	})
	if err != nil {
		t.Fatalf("new envelope: %v", err)
	}
	c.handleDelegate(ctx, env)
	tk, err := c.store.Get(ctx, "honest-remote")
	if err != nil {
		t.Fatalf("get remote task: %v", err)
	}
	if !tk.Remote {
		t.Fatalf("wire-intake task not stamped remote")
	}
	// The admitted task is already executing asynchronously — let it settle
	// before returning so its workdir writes are done when TempDir cleans up.
	waitLocalTasksSettled(t, c)

	// Contrast: the local submit path stays local.
	lt, err := c.store.Create(ctx, "", "", "local task", c.nodeID, []string{c.nodeID})
	if err != nil {
		t.Fatalf("local create: %v", err)
	}
	if lt.Remote {
		t.Fatalf("locally submitted task stamped remote")
	}
}

// TestRejectKeylessHelloForKnownNode closes the trust-zone impersonation
// hole: every member holds the shared secret, so a keyless hello for a node
// id whose key is on record used to be admitted as that node and inherit its
// trust tier. Once an identity has a key, the hello must present it.
func TestRejectKeylessHelloForKnownNode(t *testing.T) {
	ctx := context.Background()
	worker := newCoreWithNative(t, "worker", ledger.NativeAbility{ID: "sys:info", Command: "uname"})
	if err := worker.Register(ctx); err != nil {
		t.Fatalf("register: %v", err)
	}
	pub, _, err := bus.GenerateNodeKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	if err := ledger.Register(worker.db, ledger.Card{Device: "victim"}, "victim", 1); err != nil {
		t.Fatalf("register victim row: %v", err)
	}
	if _, err := worker.db.Exec(`UPDATE employee_cache SET pub_key=? WHERE id=?`,
		hex.EncodeToString(pub), "victim"); err != nil {
		t.Fatalf("record victim key: %v", err)
	}
	workerAddr := startListener(t, worker, "127.0.0.1:0")

	ws := rawDial(t, workerAddr)
	ts := time.Now().Unix()
	const nonce = "attacker-nonce"
	env, err := bus.NewEnvelope(bus.MsgHello, "victim", "h-1", bus.HelloPayload{
		NodeID: "victim", Ver: "t", Ts: ts, Nonce: nonce,
		// Membership is real (the attacker is a mesh member), identity is
		// absent — exactly the shape the pin must refuse.
		Sig: bus.HelloSigN(testSharedSecret, "victim", ts, nonce),
	})
	if err != nil {
		t.Fatalf("build hello: %v", err)
	}
	if err := ws.WriteJSON(env); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	if reason := expectHelloReject(t, ws); reason != "identity" {
		t.Fatalf("keyless hello for a known id reject reason = %q, want identity", reason)
	}

	worker.mu.RLock()
	defer worker.mu.RUnlock()
	if _, ok := worker.peers["victim"]; ok {
		t.Fatal("keyless hello was registered as the known identity")
	}
}

// TestRejectChangedKeyHelloForKnownNode is the other half of the identity
// pin: a hello that presents a DIFFERENT but self-consistent Ed25519 key for
// an id already on record must be refused. The keyless test covers the
// omission shape; this covers the re-key-as-hijack shape, which is what an
// attacker holding the mesh secret would actually send.
func TestRejectChangedKeyHelloForKnownNode(t *testing.T) {
	ctx := context.Background()
	worker := newCoreWithNative(t, "worker-changed", ledger.NativeAbility{ID: "sys:info", Command: "uname"})
	if err := worker.Register(ctx); err != nil {
		t.Fatalf("register: %v", err)
	}
	// The legitimate key the operator's row pins.
	pinnedPub, _, err := bus.GenerateNodeKey()
	if err != nil {
		t.Fatalf("generate pinned key: %v", err)
	}
	if err := ledger.Register(worker.db, ledger.Card{Device: "victim"}, "victim", 1); err != nil {
		t.Fatalf("register victim row: %v", err)
	}
	if _, err := worker.db.Exec(`UPDATE employee_cache SET pub_key=? WHERE id=?`,
		hex.EncodeToString(pinnedPub), "victim"); err != nil {
		t.Fatalf("record victim key: %v", err)
	}
	workerAddr := startListener(t, worker, "127.0.0.1:0")

	// The attacker's own key, self-consistently signed for the victim id.
	attackerPub, attackerPriv, err := bus.GenerateNodeKey()
	if err != nil {
		t.Fatalf("generate attacker key: %v", err)
	}
	ws := rawDial(t, workerAddr)
	ts := time.Now().Unix()
	const nonce = "attacker-rekey"
	env, err := bus.NewEnvelope(bus.MsgHello, "victim", "h-rekey", bus.HelloPayload{
		NodeID: "victim", Ver: "t", Ts: ts, Nonce: nonce,
		PubKey: hex.EncodeToString(attackerPub),
		EdSig:  bus.SignHelloEd(attackerPriv, "victim", ts, nonce),
		Sig:    bus.HelloSigN(testSharedSecret, "victim", ts, nonce),
	})
	if err != nil {
		t.Fatalf("build hello: %v", err)
	}
	if err := ws.WriteJSON(env); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	if reason := expectHelloReject(t, ws); reason != "identity" {
		t.Fatalf("changed-key hello reject reason = %q, want identity", reason)
	}

	var stored string
	if err := worker.db.QueryRow(`SELECT pub_key FROM employee_cache WHERE id='victim'`).Scan(&stored); err != nil {
		t.Fatalf("read victim key: %v", err)
	}
	if stored != hex.EncodeToString(pinnedPub) {
		t.Fatalf("stored key was overwritten: %q", stored)
	}
	worker.mu.RLock()
	defer worker.mu.RUnlock()
	if _, ok := worker.peers["victim"]; ok {
		t.Fatal("changed-key hello was registered as the known identity")
	}
}
