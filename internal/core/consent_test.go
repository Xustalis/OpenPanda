// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/ledger"
)

func TestConsentGrantRequiresRecordedOriginKey(t *testing.T) {
	origin := newCore(t, "origin")
	relay := newCore(t, "relay")
	executor := newCore(t, "executor")
	p := bus.TaskDelegatePayload{
		TaskID: "consent-task", Chain: []string{"origin", "relay"}, Authorized: true,
	}
	origin.signConsentGrant(&p)

	// Knowing the relay authenticates the transport, not the origin's consent.
	relayPub, _, _ := relay.nodeKeyPair()
	executor.recordPeerPubKey(context.Background(), "relay", hex.EncodeToString(relayPub), "")
	if executor.consentGrantValid(p, "relay") {
		t.Fatal("a valid signature from an unknown origin was accepted")
	}
	forged := p
	forged.AuthPub, forged.AuthSig = "not-a-public-key", "not-a-signature"
	if executor.consentGrantValid(forged, "relay") {
		t.Fatal("unverifiable fields from an unknown origin were accepted")
	}

	// Once the origin's proven key is recorded, the same relayed grant works.
	originPub, _, _ := origin.nodeKeyPair()
	executor.recordPeerPubKey(context.Background(), "origin", hex.EncodeToString(originPub), "")
	if !executor.consentGrantValid(p, "relay") {
		t.Fatal("a grant signed by the recorded origin key was rejected")
	}
	if err := executor.db.Close(); err != nil {
		t.Fatal(err)
	}
	if executor.consentGrantValid(p, "relay") {
		t.Fatal("a failed origin-key lookup granted authorization")
	}
}

func TestDelegateConsentRequiresVerifiedOrigin(t *testing.T) {
	// A no-test invocation of this binary is a harmless native command on
	// every platform; shell builtins such as echo are not portable executables.
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		known      bool
		signed     bool
		relayed    bool
		lowRisk    bool
		authorized bool
	}{
		{name: "known signed direct", known: true, signed: true, authorized: true},
		{name: "known signed relay", known: true, signed: true, relayed: true, authorized: true},
		{name: "known unsigned direct", known: true},
		{name: "unknown unsigned direct"},
		{name: "unknown signed direct", signed: true},
		{name: "unknown signed relay", signed: true, relayed: true},
		{name: "legacy low risk", lowRisk: true},
		{name: "unknown origin low risk relay", signed: true, relayed: true, lowRisk: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			origin := newCore(t, "origin")
			tier := 2
			if tc.lowRisk {
				tier = 1
			}
			executor := newCoreWithNative(t, "executor", ledger.NativeAbility{
				ID: "sys:consent-check", Command: binary, Args: []string{"-test.run=^$"}, Tier: tier,
			})
			p := bus.TaskDelegatePayload{
				TaskID: "consent-task", AttemptID: "consent-attempt", Intent: "check consent",
				Requires: []string{"sys:consent-check"}, Chain: []string{"origin"}, Authorized: true,
			}
			sender := "origin"
			if tc.relayed {
				relay := newCore(t, "relay")
				pub, _, _ := relay.nodeKeyPair()
				executor.recordPeerPubKey(ctx, "relay", hex.EncodeToString(pub), "")
				p.Chain = append(p.Chain, "relay")
				sender = "relay"
			}
			if tc.signed {
				origin.signConsentGrant(&p)
			}
			if tc.known {
				pub, _, _ := origin.nodeKeyPair()
				executor.recordPeerPubKey(ctx, "origin", hex.EncodeToString(pub), "")
			}
			env, err := bus.NewEnvelope(bus.MsgTaskDelegate, sender, "consent-envelope", p)
			if err != nil {
				t.Fatal(err)
			}
			executor.handleDelegate(ctx, env)
			task, err := executor.store.Get(ctx, p.TaskID)
			if err != nil {
				t.Fatalf("delegate was not retained: %v", err)
			}
			if task.Authorized != tc.authorized {
				waitLocalTasksSettled(t, executor)
				t.Fatalf("authorized = %v, want %v", task.Authorized, tc.authorized)
			}
			wantState := StateReview
			if tc.authorized || tc.lowRisk {
				wantState = StateDone
			}
			if !tc.authorized && (task.AuthSig != "" || task.AuthPub != "" || task.AuthTs != 0) {
				t.Fatal("unverified consent was persisted for a later resume or relay")
			}
			// A real native invocation includes OS process startup and, under
			// -race, the child runtime's exit delay. Give it a bounded process
			// budget instead of the shorter in-process wire convergence budget.
			waitState(t, ctx, executor.store, p.TaskID, wantState, 15*time.Second)
		})
	}
}

func TestSignedAuthMaxHopsEnforcement(t *testing.T) {
	ctx := context.Background()
	origin := newCore(t, "origin-hops")
	relay := newCore(t, "relay-hops")
	originPub, _, _ := origin.nodeKeyPair()
	relay.recordPeerPubKey(ctx, origin.nodeID, hex.EncodeToString(originPub), "")

	p := bus.TaskDelegatePayload{
		TaskID:      "hops-task",
		Chain:       []string{origin.nodeID},
		Authorized:  true,
		AuthHops:    2,
		AuthMaxHops: 2,
	}
	origin.signConsentGrant(&p)
	if !relay.consentGrantValid(p, origin.nodeID) {
		t.Fatal("valid signed AuthMaxHops grant rejected")
	}
	// Relay rewrites AuthHops 2 -> 0 to attempt unlimited hops: must fail.
	zeroHops := p
	zeroHops.AuthHops = 0
	if relay.consentGrantValid(zeroHops, origin.nodeID) {
		t.Fatal("relay bypassed hop limit by rewriting AuthHops to 0")
	}
	// Relay tampers with AuthMaxHops: ConsentDigest mismatch must fail.
	tamperedMax := p
	tamperedMax.AuthMaxHops = 99
	if relay.consentGrantValid(tamperedMax, origin.nodeID) {
		t.Fatal("relay tampered with signed AuthMaxHops")
	}
	// Relay strips AuthMaxHops to 0 (leaving AuthHopsSig): must fail.
	strippedMax := p
	strippedMax.AuthMaxHops = 0
	if relay.consentGrantValid(strippedMax, origin.nodeID) {
		t.Fatal("relay stripped signed AuthMaxHops")
	}
	// Relay strips AuthHopsSig while keeping/raising AuthMaxHops: must fail.
	strippedSig := p
	strippedSig.AuthHopsSig = ""
	strippedSig.AuthMaxHops = 99
	if relay.consentGrantValid(strippedSig, origin.nodeID) {
		t.Fatal("relay bypassed hop cap by stripping AuthHopsSig")
	}
	// Mixed-version v0.1.7 relay drops both unknown fields (AuthMaxHops and AuthHopsSig):
	// v1 ConsentDigest stays byte-identical and AuthSig still verifies cleanly.
	v017View := p
	v017View.AuthMaxHops = 0
	v017View.AuthHopsSig = ""
	if !relay.consentGrantValid(v017View, origin.nodeID) {
		t.Fatal("v0.1.7-compatible payload without AuthMaxHops/AuthHopsSig was rejected")
	}
	// Relay inflates AuthHops above AuthMaxHops: handleDelegate clamps it.
	inflated := p
	inflated.AuthHops = 10
	if !relay.consentGrantValid(inflated, origin.nodeID) {
		t.Fatal("grant with unchanged AuthMaxHops unexpectedly failed Verify")
	}
	// Also verify handleDelegate clamps AuthHops to AuthMaxHops and drops 0.
	env, err := bus.NewEnvelope(bus.MsgTaskDelegate, origin.nodeID, "hops-env-zero", zeroHops)
	if err != nil {
		t.Fatal(err)
	}
	relay.handleDelegate(ctx, env)
	if row, err := relay.store.Get(ctx, zeroHops.TaskID); err == nil && row.Authorized {
		t.Fatal("handleDelegate adopted Authorized when AuthHops=0 and AuthMaxHops>0")
	}
}

func TestMixedVersionContextDataConsentDigest(t *testing.T) {
	ctx := context.Background()
	origin := newCore(t, "origin-ctx")
	executor := newCore(t, "exec-ctx")
	originPub, originPriv, _ := origin.nodeKeyPair()
	executor.recordPeerPubKey(ctx, origin.nodeID, hex.EncodeToString(originPub), "")

	// A v0.1.7 origin can send 1.7 MiB ContextData (<= 2 MiB) signed directly.
	data := make([]byte, 1700<<10)
	for i := range data {
		data[i] = byte(i)
	}
	p := bus.TaskDelegatePayload{
		TaskID:       "v017-ctx-task",
		Chain:        []string{origin.nodeID},
		Authorized:   true,
		ContextLevel: "full",
		ContextData:  data,
		AuthTs:       time.Now().Unix(),
		AuthPub:      hex.EncodeToString(originPub),
	}
	p.AuthSig = bus.SignAuthorization(originPriv, p.TaskID, true, p.AuthTs, p.ConsentDigest())
	if !executor.consentGrantValid(p, origin.nodeID) {
		t.Fatal("v0.1.7 1.7 MiB ContextData consent grant failed verification")
	}

	// Outbound v0.2.0 signConsentGrant clamps >1.5 MiB ContextData before signing
	// so the signature matches what clampForWire puts on the wire.
	p2 := bus.TaskDelegatePayload{
		TaskID:       "v020-ctx-task",
		Chain:        []string{origin.nodeID},
		Authorized:   true,
		ContextLevel: "full",
		ContextData:  data,
	}
	origin.signConsentGrant(&p2)
	if len(p2.ContextData) != 0 || p2.ContextLevel != "pointer" {
		t.Fatalf("expected signConsentGrant to clamp oversized ContextData, got len=%d level=%q", len(p2.ContextData), p2.ContextLevel)
	}
	if !executor.consentGrantValid(p2, origin.nodeID) {
		t.Fatal("clamped v0.2.0 consent grant failed verification")
	}
}
