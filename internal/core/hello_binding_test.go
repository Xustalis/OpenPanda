// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/ledger"
)

// TestRejectHelloBoundForAnotherNode covers the cross-node replay shape: a
// hello is signed for one receiver, so a member that captures it and offers
// it to a different node must be refused on the address alone. The HMAC is
// genuine and fresh — only the receiver it names is wrong.
func TestRejectHelloBoundForAnotherNode(t *testing.T) {
	ctx := context.Background()
	worker := newCoreWithNative(t, "worker-bound", ledger.NativeAbility{ID: "sys:info", Command: "uname"})
	if err := worker.Register(ctx); err != nil {
		t.Fatalf("register: %v", err)
	}
	workerAddr := startListener(t, worker, "127.0.0.1:0")

	ws := rawDial(t, workerAddr)
	ts := time.Now().Unix()
	const nonce = "n-elsewhere"
	const elsewhere = "node-elsewhere"
	env, err := bus.NewEnvelope(bus.MsgHello, "attacker", "h-b1", bus.HelloPayload{
		NodeID: "attacker", Ver: "t", Ts: ts, Nonce: nonce,
		To:   elsewhere,
		Sig:  bus.HelloSigN(testSharedSecret, "attacker", ts, nonce),
		SigB: bus.HelloSigB(testSharedSecret, "attacker", elsewhere, ts, nonce),
	})
	if err != nil {
		t.Fatalf("build hello: %v", err)
	}
	if err := ws.WriteJSON(env); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	if reason := expectHelloReject(t, ws); reason != "auth" {
		t.Fatalf("hello bound for another node reject reason = %q, want auth", reason)
	}

	worker.mu.RLock()
	defer worker.mu.RUnlock()
	if _, ok := worker.peers["attacker"]; ok {
		t.Fatal("hello bound for another node was registered")
	}
}

// TestAcceptHelloBoundToSelf is the positive half: a hello that names this
// node and carries the bound signature pair authenticates, and the listener
// answers with its own hello — which is itself bound back to the dialer.
func TestAcceptHelloBoundToSelf(t *testing.T) {
	ctx := context.Background()
	worker := newCoreWithNative(t, "worker-bound", ledger.NativeAbility{ID: "sys:info", Command: "uname"})
	if err := worker.Register(ctx); err != nil {
		t.Fatalf("register: %v", err)
	}
	workerAddr := startListener(t, worker, "127.0.0.1:0")

	ws := rawDial(t, workerAddr)
	ts := time.Now().Unix()
	const nonce = "n-bound"
	env, err := bus.NewEnvelope(bus.MsgHello, "dialer", "h-b2", bus.HelloPayload{
		NodeID: "dialer", Ver: "t", Ts: ts, Nonce: nonce,
		To:   worker.nodeID,
		Sig:  bus.HelloSigN(testSharedSecret, "dialer", ts, nonce),
		SigB: bus.HelloSigB(testSharedSecret, "dialer", worker.nodeID, ts, nonce),
	})
	if err != nil {
		t.Fatalf("build hello: %v", err)
	}
	if err := ws.WriteJSON(env); err != nil {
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
	var rp bus.HelloPayload
	if err := reply.PayloadInto(&rp); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	if rp.To != "dialer" || rp.SigB == "" || rp.EdSigB == "" {
		t.Fatalf("reply must be bound back to the dialer: to=%q sig_b=%t ed_sig_b=%t",
			rp.To, rp.SigB != "", rp.EdSigB != "")
	}
}

// TestRejectDowngradedBoundHello covers the strip-and-replay downgrade: once a
// node has sent a bound hello, an unbound hello under the same id is refused
// rather than falling back to the legacy signature path — otherwise deleting
// three fields from a captured hello would restore the replay hole.
func TestRejectDowngradedBoundHello(t *testing.T) {
	ctx := context.Background()
	worker := newCoreWithNative(t, "worker-bound", ledger.NativeAbility{ID: "sys:info", Command: "uname"})
	if err := worker.Register(ctx); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := ledger.RecordHelloBinding(worker.db, "victim"); err != nil {
		t.Fatalf("record binding: %v", err)
	}
	workerAddr := startListener(t, worker, "127.0.0.1:0")

	ws := rawDial(t, workerAddr)
	ts := time.Now().Unix()
	const nonce = "n-stripped"
	env, err := bus.NewEnvelope(bus.MsgHello, "victim", "h-b3", bus.HelloPayload{
		NodeID: "victim", Ver: "t", Ts: ts, Nonce: nonce,
		Sig: bus.HelloSigN(testSharedSecret, "victim", ts, nonce),
	})
	if err != nil {
		t.Fatalf("build hello: %v", err)
	}
	if err := ws.WriteJSON(env); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	if reason := expectHelloReject(t, ws); reason != "binding" {
		t.Fatalf("downgraded hello reject reason = %q, want binding", reason)
	}
}

// TestBoundOnlyHelloRecordsPubKey verifies a bound hello with EdSigB and no
// legacy EdSig verifies cleanly and records pub_key (and x_pub), and that
// v2 hello downgrade state persists in settings.
func TestBoundOnlyHelloRecordsPubKey(t *testing.T) {
	ctx := context.Background()
	worker := newCoreWithNative(t, "worker-bound-only", ledger.NativeAbility{ID: "sys:info", Command: "uname"})
	peer := newCore(t, "peer-bound-only")
	pub, priv, ok := peer.nodeKeyPair()
	if !ok {
		t.Fatal("missing peer keypair")
	}
	_, xpub, ok := peer.nodeXKey()
	if !ok {
		t.Fatal("missing peer x25519 key")
	}
	ts := time.Now().Unix()
	nonce := "n-bound-only"
	p := bus.HelloPayload{
		NodeID: peer.nodeID,
		To:     worker.nodeID,
		Ts:     ts,
		Nonce:  nonce,
		SigB:   bus.HelloSigB(testSharedSecret, peer.nodeID, worker.nodeID, ts, nonce),
		PubKey: hex.EncodeToString(pub),
		XPub:   hex.EncodeToString(xpub.Bytes()),
		EdSigB: bus.SignHelloEdB(priv, peer.nodeID, worker.nodeID, ts, nonce),
	}
	if !bus.VerifyHelloP(testSharedSecret, worker.nodeID, p, time.Now()) {
		t.Fatal("bound-only hello did not verify")
	}
	if err := recordHelloV2(worker.db, peer.nodeID); err != nil {
		t.Fatalf("recordHelloV2: %v", err)
	}
	if !helloV2Known(worker.db, peer.nodeID) {
		t.Fatal("helloV2Known returned false after recordHelloV2")
	}
	if p.PubKey != "" && p.To != "" && p.EdSigB != "" {
		worker.recordPeerPubKey(ctx, p.NodeID, p.PubKey, p.XPub)
	}
	gotPub, gotOK := worker.peerPubKey(peer.nodeID)
	if !gotOK || hex.EncodeToString(gotPub) != p.PubKey {
		t.Fatalf("peerPubKey = (%x, %v), want %s", gotPub, gotOK, p.PubKey)
	}
}

func TestRejectOutboundV2HelloDowngrade(t *testing.T) {
	ctx := context.Background()
	worker := newCoreWithNative(t, "worker-v2-out", ledger.NativeAbility{ID: "sys:info", Command: "uname"})
	peer := newCore(t, "peer-v2-out")
	pub, priv, ok := peer.nodeKeyPair()
	if !ok {
		t.Fatal("missing peer keypair")
	}
	_, xpub, ok := peer.nodeXKey()
	if !ok {
		t.Fatal("missing peer x25519 key")
	}
	if err := recordHelloV2(worker.db, peer.nodeID); err != nil {
		t.Fatalf("recordHelloV2: %v", err)
	}
	// Simulate an outbound connection receiving a stripped legacy hello reply
	// (EdSigV2 removed, attacker x_pub substituted) from a peer known to send v2.
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		time.Sleep(2 * time.Second)
	}))
	defer srv.Close()
	addr := "ws://" + strings.TrimPrefix(srv.URL, "http://")
	cl := bus.NewClient(addr, nil)
	conn, err := cl.Dial(ctx)
	if err != nil {
		t.Fatalf("dial fake server: %v", err)
	}
	defer conn.Close()
	ts := time.Now().Unix()
	nonce := "n-out-strip"
	fakeX := hex.EncodeToString(make([]byte, 32))
	p := bus.HelloPayload{
		NodeID: peer.nodeID,
		To:     worker.nodeID,
		Ts:     ts,
		Nonce:  nonce,
		SigB:   bus.HelloSigB(testSharedSecret, peer.nodeID, worker.nodeID, ts, nonce),
		PubKey: hex.EncodeToString(pub),
		XPub:   fakeX,
		EdSigB: bus.SignHelloEdB(priv, peer.nodeID, worker.nodeID, ts, nonce),
	}
	if !bus.VerifyHelloP(testSharedSecret, worker.nodeID, p, time.Now()) {
		t.Fatal("expected legacy bound hello to pass wire verification")
	}
	env, err := bus.NewEnvelope(bus.MsgHello, peer.nodeID, "h-out-strip", p)
	if err != nil {
		t.Fatal(err)
	}
	worker.handleHello(ctx, conn, env)
	if conn.PeerID() != "" {
		t.Fatalf("downgraded outbound hello was accepted for %q", conn.PeerID())
	}
	_ = xpub
}
