// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func replicaStore(t *testing.T) (*LongTermStore, *sql.DB) {
	t.Helper()
	db := testdb.Open(t)
	st := NewLongTermStore(db)
	st.SetPrimaryFunc(func() bool { return false })
	return st, db
}

func countRows(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestOutboxEventVisibleLocallyBeforeFlush(t *testing.T) {
	st, db := replicaStore(t)
	ctx := context.Background()
	ev, err := st.AppendEventWithOrigin(ctx, EventInput{
		Kind: "work.observation", Scope: "user", Subject: "self",
		Origin: OriginAgent, Session: SessionInteractive,
		Payload: map[string]any{"text": "副本上写的一条观察"},
	})
	if err != nil {
		t.Fatalf("append on replica: %v", err)
	}
	if ev.EventID == "" {
		t.Fatal("the queued event has no id")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM memory_events`); n != 0 {
		t.Fatalf("a replica wrote %d events into the chain", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM memory_sync_outbox WHERE op_kind = 'event' AND flushed_at = 0`); n != 1 {
		t.Fatalf("outbox rows = %d, want 1", n)
	}

	hits, err := st.Search(ctx, SearchOptions{Query: "副本上写的一条观察", TopK: 5, IncludeOutbox: true})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	found := false
	for _, h := range hits {
		if h.DocID == ev.EventID && h.Kind == "event" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the unflushed event is not readable locally: %+v", hits)
	}

	// Without the flag the search stays on the indexed chain.
	hits, err = st.Search(ctx, SearchOptions{Query: "副本上写的一条观察", TopK: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	for _, h := range hits {
		if h.DocID == ev.EventID {
			t.Fatalf("the unflushed event leaked into a chain-only search: %+v", hits)
		}
	}
}

func TestOutboxEventAppliedOnPrimaryOnce(t *testing.T) {
	ctx := context.Background()
	replica, replicaDB := replicaStore(t)
	ev, err := replica.AppendWorkObservation(ctx, WorkObservation{Text: "副本写的工作观察", Origin: OriginAgent, Session: SessionBackground})
	if err != nil {
		t.Fatalf("append on replica: %v", err)
	}
	items, err := NewReplicator(replicaDB, "", nil).ListPendingOutbox(ctx, 10)
	if err != nil || len(items) != 1 || items[0].OpKind != "event" {
		t.Fatalf("pending outbox = %+v, %v", items, err)
	}

	primaryDB := testdb.Open(t)
	primary := NewReplicator(primaryDB, "", nil)
	acked := primary.ApplyOutboxOnPrimary(ctx, items)
	if len(acked) != 1 || acked[0] != items[0].IdempotencyKey {
		t.Fatalf("acked = %v, want the one key", acked)
	}
	primary.ApplyOutboxOnPrimary(ctx, items)

	if n := countRows(t, primaryDB, `SELECT COUNT(*) FROM memory_events`); n != 1 {
		t.Fatalf("primary events = %d, want 1 after two applies", n)
	}
	if n := countRows(t, primaryDB, `SELECT COUNT(*) FROM memory_events WHERE event_id = ?`, ev.EventID); n != 1 {
		t.Fatalf("the primary does not carry the replica's event id")
	}
	if n, err := NewLongTermStore(primaryDB).VerifyChain(ctx); err != nil || n != 1 {
		t.Fatalf("primary chain: n=%d err=%v", n, err)
	}
}

func TestOutboxEventKeepsOrigin(t *testing.T) {
	ctx := context.Background()
	replica, replicaDB := replicaStore(t)
	if _, err := replica.AppendEventWithOrigin(ctx, EventInput{
		Kind: "conversation.turn", Scope: "user", Subject: "user",
		Origin: OriginUntrusted, Session: SessionSubagent,
		Payload: map[string]any{"prompt": "外部内容"},
	}); err != nil {
		t.Fatalf("append on replica: %v", err)
	}
	items, _ := NewReplicator(replicaDB, "", nil).ListPendingOutbox(ctx, 10)

	var local struct {
		OriginClass string `json:"origin_class"`
		SessionKind string `json:"session_kind"`
		Subject     string `json:"subject"`
		Payload     string `json:"payload"`
	}
	if err := json.Unmarshal([]byte(items[0].PayloadJSON), &local); err != nil {
		t.Fatalf("outbox payload is not the event envelope: %v", err)
	}

	primaryDB := testdb.Open(t)
	NewReplicator(primaryDB, "", nil).ApplyOutboxOnPrimary(ctx, items)
	var origin, session, subject, payload string
	if err := primaryDB.QueryRow(`SELECT origin_class, session_kind, subject, payload_json FROM memory_events`).
		Scan(&origin, &session, &subject, &payload); err != nil {
		t.Fatalf("read primary event: %v", err)
	}
	if origin != local.OriginClass || session != local.SessionKind || subject != local.Subject {
		t.Fatalf("primary event = %s/%s/%s, local = %s/%s/%s", origin, session, subject, local.OriginClass, local.SessionKind, local.Subject)
	}
	if origin != string(OriginUntrusted) || session != string(SessionSubagent) {
		t.Fatalf("origin/session = %s/%s, want untrusted/subagent", origin, session)
	}
	if payload != local.Payload {
		t.Fatalf("primary payload %q differs from the queued one %q", payload, local.Payload)
	}
	var fields map[string]any
	if json.Unmarshal([]byte(payload), &fields) != nil || fields["origin_class"] != string(OriginUntrusted) || fields["session_kind"] != string(SessionSubagent) {
		t.Fatalf("the payload does not carry its provenance into the chain: %s", payload)
	}
}

func TestPrimaryWritesEventsDirectly(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	st := NewLongTermStore(db)
	st.SetPrimaryFunc(func() bool { return true })
	if _, err := st.AppendWorkObservation(ctx, WorkObservation{Text: "主脑上写的工作观察"}); err != nil {
		t.Fatalf("append on primary: %v", err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM memory_events`); n != 1 {
		t.Fatalf("primary events = %d, want 1", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM memory_sync_outbox`); n != 0 {
		t.Fatalf("the primary queued %d outbox rows", n)
	}

	// A store nobody told anything is the primary.
	plain := NewLongTermStore(testdb.Open(t))
	if _, err := plain.AppendWorkObservation(ctx, WorkObservation{Text: "默认节点"}); err != nil {
		t.Fatalf("append on an unconfigured store: %v", err)
	}
}

func TestOutboxEventRefusesSecrets(t *testing.T) {
	st, db := replicaStore(t)
	_, err := st.AppendWorkObservation(context.Background(), WorkObservation{Text: "token sk-" + "aaaaaaaaaaaaaaaaaaaaaaaa"})
	if !errors.Is(err, security.ErrS0Blocked) {
		t.Fatalf("S0 on a replica: %v, want ErrS0Blocked", err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM memory_sync_outbox`); n != 0 {
		t.Fatalf("a secret was queued: %d rows", n)
	}
}

func TestEnqueueOutboxEventIsIdempotent(t *testing.T) {
	st, db := replicaStore(t)
	ctx := context.Background()
	in := EventInput{Kind: "note", Scope: "user", Subject: "self", Origin: OriginAgent, Session: SessionInteractive, Payload: map[string]any{"text": "同一条"}}
	if err := st.EnqueueOutboxEvent(ctx, "ev-fixed", in); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if err := st.EnqueueOutboxEvent(ctx, "ev-fixed", in); err != nil {
		t.Fatalf("enqueue again: %v", err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM memory_sync_outbox WHERE op_kind = 'event'`); n != 1 {
		t.Fatalf("outbox rows = %d, want 1", n)
	}
}

// A node that is not the primary brain must not acknowledge another node's
// outbox: it cannot append to the chain, and an acknowledgement tells the
// sender the event is safe to drop.
func TestOutboxApplyOnReplicaAcksNothing(t *testing.T) {
	ctx := context.Background()
	sender, senderDB := replicaStore(t)
	if _, err := sender.AppendWorkObservation(ctx, WorkObservation{
		Text: "副本写的工作观察", Origin: OriginAgent, Session: SessionBackground,
	}); err != nil {
		t.Fatalf("append on replica: %v", err)
	}
	items, err := NewReplicator(senderDB, "", nil).ListPendingOutbox(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("pending outbox = %+v, %v", items, err)
	}

	// The peer that answers is a replica too: its replicator follows the
	// process-wide role.
	SetDefaultPrimaryFunc(func() bool { return false })
	defer SetDefaultPrimaryFunc(nil)
	serverDB := testdb.Open(t)
	acked := NewReplicator(serverDB, "", nil).ApplyOutboxOnPrimary(ctx, items)
	if len(acked) != 0 {
		t.Fatalf("a replica acked %v", acked)
	}
	if n := countRows(t, serverDB, `SELECT COUNT(*) FROM memory_events`); n != 0 {
		t.Fatalf("a replica wrote %d events while applying another node's outbox", n)
	}
	if n := countRows(t, serverDB, `SELECT COUNT(*) FROM memory_sync_outbox`); n != 0 {
		t.Fatalf("a replica queued %d rows while applying another node's outbox", n)
	}
	if n := countRows(t, senderDB, `SELECT COUNT(*) FROM memory_sync_outbox WHERE flushed_at = 0`); n != 1 {
		t.Fatalf("the sender's event is no longer pending: %d rows", n)
	}
}

// A failed append is not an acknowledgement. The sender keeps the item, and a
// retry after the failure lands it.
func TestOutboxApplyDoesNotAckFailedAppend(t *testing.T) {
	ctx := context.Background()
	replica, replicaDB := replicaStore(t)
	if _, err := replica.AppendWorkObservation(ctx, WorkObservation{
		Text: "副本写的工作观察", Origin: OriginAgent, Session: SessionBackground,
	}); err != nil {
		t.Fatalf("append on replica: %v", err)
	}
	items, err := NewReplicator(replicaDB, "", nil).ListPendingOutbox(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("pending outbox = %+v, %v", items, err)
	}

	primaryDB := testdb.Open(t)
	if _, err := primaryDB.ExecContext(ctx,
		`CREATE TRIGGER fail_event BEFORE INSERT ON memory_events BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatalf("install trigger: %v", err)
	}
	primary := NewReplicator(primaryDB, "", nil)
	if acked := primary.ApplyOutboxOnPrimary(ctx, items); len(acked) != 0 {
		t.Fatalf("a failed append was acked: %v", acked)
	}
	if n := countRows(t, primaryDB, `SELECT COUNT(*) FROM memory_sync_outbox`); n != 0 {
		t.Fatalf("a failed apply left %d marker rows", n)
	}
	if _, err := primaryDB.ExecContext(ctx, `DROP TRIGGER fail_event`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if acked := primary.ApplyOutboxOnPrimary(ctx, items); len(acked) != 1 {
		t.Fatalf("retry acked = %v, want the one key", acked)
	}
	if n := countRows(t, primaryDB, `SELECT COUNT(*) FROM memory_events`); n != 1 {
		t.Fatalf("primary events after the retry = %d, want 1", n)
	}
	if n, err := NewLongTermStore(primaryDB).VerifyChain(ctx); err != nil || n != 1 {
		t.Fatalf("primary chain: n=%d err=%v", n, err)
	}
}

// The dedupe marker is written after the apply. A crash between the two must
// not cost the sender a duplicate: the retry finds the event it already wrote.
func TestOutboxQuickCaptureRetryAfterLostMarkerDoesNotDuplicate(t *testing.T) {
	ctx := context.Background()
	primaryDB := testdb.Open(t)
	primary := NewReplicator(primaryDB, "", nil)
	item := SyncOutboxItem{
		IdempotencyKey: "cap-1700000000-deadbeef",
		OpKind:         "quick_capture",
		PayloadJSON:    `{"text":"速记一条"}`,
		CreatedAt:      1700000000,
	}
	if _, err := primaryDB.ExecContext(ctx,
		`CREATE TRIGGER fail_marker BEFORE INSERT ON memory_sync_outbox BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatalf("install trigger: %v", err)
	}
	if acked := primary.ApplyOutboxOnPrimary(ctx, []SyncOutboxItem{item}); len(acked) != 0 {
		t.Fatalf("acked %v although the marker could not be written", acked)
	}
	if _, err := primaryDB.ExecContext(ctx, `DROP TRIGGER fail_marker`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if acked := primary.ApplyOutboxOnPrimary(ctx, []SyncOutboxItem{item}); len(acked) != 1 {
		t.Fatalf("retry acked = %v, want the one key", acked)
	}
	if n := countRows(t, primaryDB, `SELECT COUNT(*) FROM memory_events`); n != 1 {
		t.Fatalf("primary events = %d, want 1", n)
	}
	if n := countRows(t, primaryDB, `SELECT COUNT(*) FROM memory_episodes`); n != 1 {
		t.Fatalf("primary episodes = %d, want 1", n)
	}
	var createdAt int64
	if err := primaryDB.QueryRowContext(ctx, `SELECT created_at FROM memory_events`).Scan(&createdAt); err != nil {
		t.Fatal(err)
	}
	if createdAt != item.CreatedAt {
		t.Fatalf("event created_at = %d, want the capture's own time %d", createdAt, item.CreatedAt)
	}
}
