// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestIncrementalReplicationAndIndexRebuild(t *testing.T) {
	ctx := context.Background()
	primaryDB := testdb.Open(t)
	replicaDB := testdb.Open(t)
	primaryVault := filepath.Join(t.TempDir(), "vault-primary")
	replicaVault := filepath.Join(t.TempDir(), "vault-replica")

	pStore := NewLongTermStore(primaryDB)
	for _, msg := range []string{
		`{"text":"Prefer zero-CGO Go architecture"}`,
		`{"text":"OrangePi 3B runs as always-on home brain"}`,
		`{"text":"Weekly review every Sunday evening"}`,
	} {
		if _, err := pStore.AppendEvent(ctx, "quick_capture", "user", "user_direct", msg); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
	}

	// Add one S2 fact (should be vectorized on replica) and one S1 PII fact (must NOT enter memory_vectors).
	s2Fact, err := pStore.UpsertFact(ctx, LongTermFact{
		Scope:             "user",
		AttrKey:           "preference.runtime",
		Content:           "Always keep SQLite pure Go zero-CGO for ARM64 edge deployment",
		Confidence:        0.95,
		ProvenanceTier:    "user_direct",
		ShareableToAgents: true,
	})
	if err != nil {
		t.Fatalf("UpsertFact S2: %v", err)
	}
	s1Fact, err := pStore.UpsertFact(ctx, LongTermFact{
		Scope:          "user",
		AttrKey:        "personal.contact",
		Content:        "Reach me at alice.private@example.com or 13800138000",
		Confidence:     0.95,
		ProvenanceTier: "user_direct",
	})
	if err != nil {
		t.Fatalf("UpsertFact S1: %v", err)
	}

	// Add an episode and Vault files (plus an S0 secret file that MUST NEVER leave primary).
	vPrimary := NewVault(primaryVault)
	if _, err := vPrimary.WriteProfileCAS("USER.md", "", "# USER\n\nRuns OpenPanda across home server and laptop.\n"); err != nil {
		t.Fatalf("WriteProfileCAS: %v", err)
	}
	if _, err := vPrimary.WriteNarrativeCAS("", "用户注重本地隐私与跨网段长期记忆一致性。", "src1", "user", true); err != nil {
		t.Fatalf("WriteNarrativeCAS: %v", err)
	}
	epFile := filepath.Join(primaryVault, "episodes", "daily", "2026-12-10.md")
	if err := os.WriteFile(epFile, []byte("# 2026-12-10\nCompleted cross-subnet design.\n"), 0o600); err != nil {
		t.Fatalf("write epFile: %v", err)
	}
	// S0 secret note MUST be skipped during Vault replication.
	secretFile := filepath.Join(primaryVault, "projects", "leaked.md")
	if err := os.WriteFile(secretFile, []byte("aws key AKIAIOSFODNN7EXAMPLE\n"), 0o600); err != nil {
		t.Fatalf("write secretFile: %v", err)
	}
	if _, err := pStore.RecordEpisode(ctx, Episode{
		Granularity: "daily",
		PeriodKey:   "2026-12-10",
		VaultPath:   epFile,
		Summary:     "Completed cross-subnet memory and Open Vault sync engine",
	}); err != nil {
		t.Fatalf("RecordEpisode: %v", err)
	}

	// Pre-populate starter scaffold on replica (simulating fresh node boot).
	if err := NewVault(replicaVault).EnsureScaffold(); err != nil {
		t.Fatalf("replica EnsureScaffold: %v", err)
	}

	pRep := NewReplicator(primaryDB, primaryVault, nil)
	rRep := NewReplicator(replicaDB, replicaVault, nil)
	primaryLease := SyncLeaseInfo{OwnerNode: "home-server", Epoch: 1, FailoverMode: "manual", LastHeartbeatAt: time.Now().Unix()}

	// Pull with tight page limit (MaxEvents=2) to exercise multi-page convergence.
	vaultCursor, afterFact, afterEp := "", "", ""
	var lastRes SyncApplyResult
	for page := 0; page < 5; page++ {
		req, err := rRep.BuildPullRequest(ctx, "http:primary", SyncLeaseInfo{OwnerNode: "laptop"}, vaultCursor)
		if err != nil {
			t.Fatalf("BuildPullRequest: %v", err)
		}
		req.MaxEvents = 2
		req.AfterFactID = afterFact
		req.AfterEpisodeID = afterEp

		bundle, err := pRep.ServePull(ctx, primaryLease, req, true)
		if err != nil {
			t.Fatalf("ServePull page %d: %v", page, err)
		}
		res, err := rRep.ApplyPush(ctx, "http:primary", "home-server", "http", SyncLeaseInfo{OwnerNode: "laptop"}, bundle)
		if err != nil {
			t.Fatalf("ApplyPush page %d: %v", page, err)
		}
		lastRes = res
		if !res.HasMore {
			break
		}
		vaultCursor = res.NextVaultCursor
		afterFact = res.NextFactID
		afterEp = res.NextEpisodeID
	}

	if lastRes.Lag != 0 || lastRes.LocalHeadSeq != 3 {
		t.Fatalf("expected zero lag at seq 3, got lag=%d seq=%d", lastRes.Lag, lastRes.LocalHeadSeq)
	}
	if len(lastRes.VaultConflicts) != 0 {
		t.Fatalf("expected starter scaffold fast-forward without false conflicts, got %v", lastRes.VaultConflicts)
	}

	// Verify HMAC hash chain passes cleanly on replica.
	rStore := NewLongTermStore(replicaDB)
	verified, err := rStore.VerifyChain(ctx)
	if err != nil || verified != 3 {
		t.Fatalf("replica VerifyChain failed: count=%d err=%v", verified, err)
	}

	// Verify hybrid search works on locally rebuilt FTS5/vector indices.
	hits, err := rStore.SearchHybrid(ctx, "ARM64 edge zero-CGO", nil, 5)
	if err != nil || len(hits) == 0 {
		t.Fatalf("replica SearchHybrid returned no hits: %v", err)
	}

	// Verify S2 fact HAS vector row, while S1 PII fact NEVER enters memory_vectors.
	var s2Vec, s1Vec int
	_ = replicaDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_vectors WHERE doc_id = ?`, s2Fact.FactID).Scan(&s2Vec)
	_ = replicaDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_vectors WHERE doc_id = ?`, s1Fact.FactID).Scan(&s1Vec)
	if s2Vec != 1 {
		t.Fatalf("expected S2 fact vectorized on replica, got %d", s2Vec)
	}
	if s1Vec != 0 {
		t.Fatalf("privacy violation: S1 PII fact entered replica memory_vectors (count=%d)", s1Vec)
	}

	// Verify Vault files replicated cleanly and S0 secret file was NEVER replicated.
	userDoc, err := NewVault(replicaVault).ReadProfile("USER.md")
	if err != nil || !strings.Contains(userDoc.Content, "home server and laptop") {
		t.Fatalf("replica USER.md mismatch: %v %q", err, userDoc.Content)
	}
	narrDoc, err := NewVault(replicaVault).ReadNarrative()
	if err != nil || !strings.Contains(narrDoc.Content, "跨网段长期记忆一致性") {
		t.Fatalf("replica MEMORY.md mismatch: %v %q", err, narrDoc.Content)
	}
	if _, err := os.Stat(filepath.Join(replicaVault, "projects", "leaked.md")); !os.IsNotExist(err) {
		t.Fatalf("S0 secret file must never be replicated to replica vault")
	}
}

func TestReplicationCascadedDeletionAndTombstones(t *testing.T) {
	ctx := context.Background()
	primaryDB := testdb.Open(t)
	replicaDB := testdb.Open(t)
	primaryVault := filepath.Join(t.TempDir(), "vault-p")
	replicaVault := filepath.Join(t.TempDir(), "vault-r")

	pStore := NewLongTermStore(primaryDB)
	ev1, _ := pStore.AppendEvent(ctx, "quick_capture", "user", "user_direct", `{"text":"keep this memory"}`)
	ev2, _ := pStore.AppendEvent(ctx, "quick_capture", "user", "user_direct", `{"text":"sensitive entry to forget"}`)
	fact, _ := pStore.UpsertFact(ctx, LongTermFact{
		Scope:   "user",
		AttrKey: "temp.note",
		Content: "temporary fact to forget cleanly",
	})

	_ = NewVault(primaryVault).EnsureScaffold()
	epPath := filepath.Join(primaryVault, "episodes", "daily", "2026-12-10.md")
	_ = os.WriteFile(epPath, []byte("# Daily\nsensitive entry to forget\n"), 0o600)
	_, _ = pStore.RecordEpisode(ctx, Episode{
		Granularity:    "daily",
		PeriodKey:      "2026-12-10",
		VaultPath:      epPath,
		Summary:        "sensitive entry to forget",
		SourceEventIDs: `["` + ev2.EventID + `"]`,
	})

	pRep := NewReplicator(primaryDB, primaryVault, nil)
	rRep := NewReplicator(replicaDB, replicaVault, nil)
	lease := SyncLeaseInfo{OwnerNode: "primary", Epoch: 1}

	syncOnce := func() SyncApplyResult {
		req, err := rRep.BuildPullRequest(ctx, "http:primary", SyncLeaseInfo{OwnerNode: "replica"}, "")
		if err != nil {
			t.Fatalf("BuildPullRequest: %v", err)
		}
		bundle, err := pRep.ServePull(ctx, lease, req, true)
		if err != nil {
			t.Fatalf("ServePull: %v", err)
		}
		res, err := rRep.ApplyPush(ctx, "http:primary", "primary", "http", SyncLeaseInfo{OwnerNode: "replica"}, bundle)
		if err != nil {
			t.Fatalf("ApplyPush: %v", err)
		}
		return res
	}

	// Initial sync brings ev1, ev2, fact, episode, and vault file to replica.
	syncOnce()
	replicaEpPath := filepath.Join(replicaVault, "episodes", "daily", "2026-12-10.md")
	if _, err := os.Stat(replicaEpPath); err != nil {
		t.Fatalf("expected episode vault file on replica before deletion: %v", err)
	}

	// Primary executes cascaded true deletion on ev2 and forgets the fact.
	if _, err := pStore.ForgetEventCascade(ctx, ev2.EventID, NewVault(primaryVault), nil); err != nil {
		t.Fatalf("ForgetEventCascade: %v", err)
	}
	if err := pStore.ForgetFact(ctx, fact.FactID); err != nil {
		t.Fatalf("ForgetFact: %v", err)
	}

	// Incremental sync propagates deletion receipt + tombstones to replica.
	res := syncOnce()
	if res.DeletionsApplied == 0 || res.TombstonesApplied == 0 {
		t.Fatalf("expected deletions & tombstones applied on replica, got del=%d tomb=%d", res.DeletionsApplied, res.TombstonesApplied)
	}

	var payload string
	var deletedAt int64
	if err := replicaDB.QueryRowContext(ctx, `SELECT payload_json, deleted_at FROM memory_events WHERE event_id = ?`, ev2.EventID).Scan(&payload, &deletedAt); err != nil {
		t.Fatalf("query forgotten event on replica: %v", err)
	}
	if payload != "" || deletedAt == 0 {
		t.Fatalf("replica did not cryptographically wipe forgotten event: payload=%q deleted_at=%d", payload, deletedAt)
	}
	if _, err := NewLongTermStore(replicaDB).VerifyChain(ctx); err != nil {
		t.Fatalf("replica chain broke after propagated deletion: %v", err)
	}
	var factCount int
	_ = replicaDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_facts WHERE fact_id = ?`, fact.FactID).Scan(&factCount)
	if factCount != 0 {
		t.Fatalf("forgotten fact still exists on replica")
	}
	if ev1.EventID == "" {
		t.Fatal("sanity check ev1")
	}
}

func TestVaultReplicationCASConflictPreservation(t *testing.T) {
	ctx := context.Background()
	primaryDB := testdb.Open(t)
	replicaDB := testdb.Open(t)
	primaryVault := filepath.Join(t.TempDir(), "vp")
	replicaVault := filepath.Join(t.TempDir(), "vr")

	vp := NewVault(primaryVault)
	vr := NewVault(replicaVault)
	_, _ = vp.WriteProfileCAS("USER.md", "", "# USER\nVersion 1 from primary.\n")

	pRep := NewReplicator(primaryDB, primaryVault, nil)
	rRep := NewReplicator(replicaDB, replicaVault, nil)
	lease := SyncLeaseInfo{OwnerNode: "primary", Epoch: 1}

	// First sync converges both sides to Version 1.
	req1, _ := rRep.BuildPullRequest(ctx, "http:p", SyncLeaseInfo{OwnerNode: "replica"}, "")
	b1, _ := pRep.ServePull(ctx, lease, req1, true)
	if _, err := rRep.ApplyPush(ctx, "http:p", "primary", "http", SyncLeaseInfo{OwnerNode: "replica"}, b1); err != nil {
		t.Fatalf("initial ApplyPush: %v", err)
	}

	// Concurrent edits: human edits USER.md locally on replica AND primary edits USER.md.
	if _, err := vr.WriteProfileCAS("USER.md", "", "# USER\nMy hand-written local Obsidian edit.\n"); err != nil {
		t.Fatalf("replica local edit: %v", err)
	}
	if _, err := vp.WriteProfileCAS("USER.md", "", "# USER\nVersion 2 from primary.\n"); err != nil {
		t.Fatalf("primary edit: %v", err)
	}

	req2, _ := rRep.BuildPullRequest(ctx, "http:p", SyncLeaseInfo{OwnerNode: "replica"}, "")
	b2, _ := pRep.ServePull(ctx, lease, req2, true)
	res2, err := rRep.ApplyPush(ctx, "http:p", "primary", "http", SyncLeaseInfo{OwnerNode: "replica"}, b2)
	if err != nil {
		t.Fatalf("conflict ApplyPush: %v", err)
	}
	if len(res2.VaultConflicts) != 1 || res2.VaultConflicts[0] != "profile/USER.md" {
		t.Fatalf("expected conflict on profile/USER.md, got %v", res2.VaultConflicts)
	}

	// Human's local file must remain completely untouched.
	afterLocal, err := vr.ReadProfile("USER.md")
	if err != nil || !strings.Contains(afterLocal.Content, "My hand-written local Obsidian edit") {
		t.Fatalf("local human edit was overwritten: %q", afterLocal.Content)
	}
	// Conflict sibling must exist with the incoming primary version.
	matches, _ := filepath.Glob(filepath.Join(replicaVault, "profile", "USER.conflict-sync-*.md"))
	if len(matches) != 1 {
		t.Fatalf("expected 1 conflict-sync sibling file, found %v", matches)
	}
}

func TestSplitBrainOrphanQuarantineWithoutAutoMerge(t *testing.T) {
	ctx := context.Background()
	nodeADB := testdb.Open(t)
	nodeBDB := testdb.Open(t)

	storeA := NewLongTermStore(nodeADB)
	_, _ = storeA.AppendEvent(ctx, "quick_capture", "user", "user_direct", `{"text":"common event 1"}`)
	_, _ = storeA.AppendEvent(ctx, "quick_capture", "user", "user_direct", `{"text":"common event 2"}`)

	repA := NewReplicator(nodeADB, "", nil)
	repB := NewReplicator(nodeBDB, "", nil)

	// Sync B to match A at epoch=1, seq=2.
	reqInit, _ := repB.BuildPullRequest(ctx, "http:A", SyncLeaseInfo{OwnerNode: "node-b"}, "")
	bInit, _ := repA.ServePull(ctx, SyncLeaseInfo{OwnerNode: "node-a", Epoch: 1}, reqInit, true)
	if _, err := repB.ApplyPush(ctx, "http:A", "node-a", "http", SyncLeaseInfo{OwnerNode: "node-b"}, bInit); err != nil {
		t.Fatalf("sync B init: %v", err)
	}

	// Partition!
	// Node B is promoted to epoch=2 and records authoritative seq 3 and 4.
	storeB := NewLongTermStore(nodeBDB)
	_, _ = storeB.AppendEvent(ctx, "quick_capture", "user", "user_direct", `{"text":"authoritative epoch 2 event 3"}`)
	_, _ = storeB.AppendEvent(ctx, "quick_capture", "user", "user_direct", `{"text":"authoritative epoch 2 event 4"}`)

	// Meanwhile stale Node A (epoch=1) writes a divergent seq 3 AND an external commitment.
	_, _ = storeA.AppendEvent(ctx, "quick_capture", "user", "user_direct", `{"text":"stale epoch 1 divergent event 3"}`)
	now := time.Now().Unix()
	_, _ = nodeADB.ExecContext(ctx,
		`INSERT INTO commitment_ledger(commitment_id, counterparty, summary, action_class, grant_id, status, due_at, epoch, created_at, updated_at)
		 VALUES('c-stale-1', 'client@example.com', 'sent stale reply', 'message.send', 'g1', 'confirmed', 0, 1, ?, ?)`,
		now, now,
	)

	// Stale Node A reconnects and pulls from higher-epoch Node B (epoch=2).
	reqHeal, _ := repA.BuildPullRequest(ctx, "http:B", SyncLeaseInfo{OwnerNode: "node-a", Epoch: 1}, "")
	bHeal, err := repB.ServePull(ctx, SyncLeaseInfo{OwnerNode: "node-b", Epoch: 2}, reqHeal, true)
	if err != nil {
		t.Fatalf("ServePull on fork: %v", err)
	}
	if !bHeal.ForkDetected || bHeal.CommonAncestorSeq != 2 {
		t.Fatalf("expected ForkDetected=true CommonAncestorSeq=2, got fork=%v ancestor=%d", bHeal.ForkDetected, bHeal.CommonAncestorSeq)
	}

	resHeal, err := repA.ApplyPush(ctx, "http:B", "node-b", "http", SyncLeaseInfo{OwnerNode: "node-a", Epoch: 1}, bHeal)
	if err != nil {
		t.Fatalf("ApplyPush on fork: %v", err)
	}
	if !resHeal.OrphanArchived || resHeal.OrphanID == "" {
		t.Fatalf("expected lower-epoch divergent segment quarantined as orphan")
	}
	if resHeal.Lag != 0 || resHeal.LocalHeadSeq != 4 {
		t.Fatalf("expected Node A converged to B's seq 4 with lag 0, got seq=%d lag=%d", resHeal.LocalHeadSeq, resHeal.Lag)
	}
	if _, err := storeA.VerifyChain(ctx); err != nil {
		t.Fatalf("Node A hash chain must be valid after orphan quarantine & replay: %v", err)
	}

	// Verify orphan record and draft split-brain commitment review row exist.
	var orphanCount, draftReviewCount int
	_ = nodeADB.QueryRowContext(ctx, `SELECT COUNT(*) FROM brain_orphan_segments WHERE orphan_id = ?`, resHeal.OrphanID).Scan(&orphanCount)
	_ = nodeADB.QueryRowContext(ctx, `SELECT COUNT(*) FROM commitment_ledger WHERE counterparty = 'split_brain_audit' AND status = 'draft'`).Scan(&draftReviewCount)
	if orphanCount != 1 || draftReviewCount != 1 {
		t.Fatalf("expected 1 orphan audit row and 1 draft commitment review row, got orphan=%d draft=%d", orphanCount, draftReviewCount)
	}
}

func TestReplicaOutboxOfflineFlushIdempotent(t *testing.T) {
	ctx := context.Background()
	primaryDB := testdb.Open(t)
	replicaDB := testdb.Open(t)

	pRep := NewReplicator(primaryDB, "", nil)
	rRep := NewReplicator(replicaDB, "", nil)

	if err := rRep.EnqueueOutboxCapture(ctx, "idem-1", "Idea captured offline on laptop"); err != nil {
		t.Fatalf("EnqueueOutboxCapture 1: %v", err)
	}
	if err := rRep.EnqueueOutboxCapture(ctx, "idem-2", "Second offline thought"); err != nil {
		t.Fatalf("EnqueueOutboxCapture 2: %v", err)
	}
	if rRep.PendingOutboxCount(ctx) != 2 {
		t.Fatalf("expected 2 pending outbox items")
	}

	// Build pull request once and replay it twice against primary to prove idempotency.
	req, _ := rRep.BuildPullRequest(ctx, "http:p", SyncLeaseInfo{OwnerNode: "laptop"}, "")
	lease := SyncLeaseInfo{OwnerNode: "home-server", Epoch: 1}
	_, _ = pRep.ServePull(ctx, lease, req, true)
	bundle, err := pRep.ServePull(ctx, lease, req, true)
	if err != nil {
		t.Fatalf("ServePull retry: %v", err)
	}
	if bundle.PrimaryHeadSeq != 2 {
		t.Fatalf("expected exactly 2 primary events despite retry (no duplicates), got %d", bundle.PrimaryHeadSeq)
	}

	res, err := rRep.ApplyPush(ctx, "http:p", "home-server", "http", SyncLeaseInfo{OwnerNode: "laptop"}, bundle)
	if err != nil {
		t.Fatalf("ApplyPush: %v", err)
	}
	if len(res.AckedOutboxKeys) != 2 || rRep.PendingOutboxCount(ctx) != 0 {
		t.Fatalf("expected outbox flushed cleanly, acked=%v remaining=%d", res.AckedOutboxKeys, rRep.PendingOutboxCount(ctx))
	}
	if res.LocalHeadSeq != 2 || res.Lag != 0 {
		t.Fatalf("expected replica converged to seq 2, got seq=%d lag=%d", res.LocalHeadSeq, res.Lag)
	}
}

func TestReplicationPaginatesSameTimestampDeletionsAndIntents(t *testing.T) {
	ctx := context.Background()
	primaryDB := testdb.Open(t)
	replicaDB := testdb.Open(t)
	pVault := filepath.Join(t.TempDir(), "vp")
	rVault := filepath.Join(t.TempDir(), "vr")
	const sameTS = int64(1700000500)

	// Seed 205 deletion receipts and 205 intents sharing the exact same timestamp.
	for i := 0; i < 205; i++ {
		rid := fmt.Sprintf("rcpt-%03d", i)
		evID := fmt.Sprintf("ev-del-%03d", i)
		if _, err := primaryDB.ExecContext(ctx,
			`INSERT INTO memory_deletion_receipts(receipt_id, event_id, deleted_facts, deleted_episodes, deleted_vectors, rebuilt_periods, deleted_vault_files, created_at)
			 VALUES(?, ?, 0, 0, 0, '[]', '[]', ?)`, rid, evID, sameTS); err != nil {
			t.Fatal(err)
		}
		iid := fmt.Sprintf("int-%03d", i)
		if _, err := primaryDB.ExecContext(ctx,
			`INSERT INTO intents(intent_id, kind, origin, horizon, title, north_star_md, done_criteria, owner, current_phase, key_bottleneck, opportunity_patterns, domain_safety, salience, stagnation_days, next_review_at, status, linked_goal_id, created_at, updated_at)
			 VALUES(?, 'concern', 'user', 'month', 'Track goal', '', '', 'user', '', '', '[]', 'safe', 0.5, 0, 0, 'active', '', ?, ?)`, iid, sameTS, sameTS); err != nil {
			t.Fatal(err)
		}
	}

	pRep := NewReplicator(primaryDB, pVault, nil)
	rRep := NewReplicator(replicaDB, rVault, nil)
	lease := SyncLeaseInfo{OwnerNode: "primary", Epoch: 1}

	vaultCur, afterFact, afterEp, afterDel, afterTKind, afterTID := "", "", "", "", "", ""
	var stateCur *SyncStateCursors
	converged := false
	for page := 0; page < 5; page++ {
		req, err := rRep.BuildPullRequest(ctx, "http:p", SyncLeaseInfo{OwnerNode: "replica"}, vaultCur)
		if err != nil {
			t.Fatal(err)
		}
		req.AfterFactID = afterFact
		req.AfterEpisodeID = afterEp
		req.AfterDeletionID = afterDel
		req.AfterTombstoneKind = afterTKind
		req.AfterTombstoneID = afterTID
		req.StateCursors = stateCur

		bundle, err := pRep.ServePull(ctx, lease, req, false)
		if err != nil {
			t.Fatalf("ServePull page %d: %v", page, err)
		}
		res, err := rRep.ApplyPush(ctx, "http:p", "primary", "http", SyncLeaseInfo{OwnerNode: "replica"}, bundle)
		if err != nil {
			t.Fatalf("ApplyPush page %d: %v", page, err)
		}
		if !res.HasMore {
			converged = true
			break
		}
		vaultCur = res.NextVaultCursor
		afterFact = res.NextFactID
		afterEp = res.NextEpisodeID
		afterDel = res.NextDeletionID
		afterTKind = res.NextTombstoneKind
		afterTID = res.NextTombstoneID
		stateCur = res.NextStateCursors
	}
	if !converged {
		t.Fatal("same-timestamp deletion/intent pagination failed to converge")
	}
	var gotDel, gotInt int
	_ = replicaDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_deletion_receipts`).Scan(&gotDel)
	_ = replicaDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM intents`).Scan(&gotInt)
	if gotDel != 205 || gotInt != 205 {
		t.Fatalf("expected 205 receipts and 205 intents on replica, got %d and %d", gotDel, gotInt)
	}
}
