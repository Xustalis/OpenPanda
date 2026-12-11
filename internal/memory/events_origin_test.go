// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestAppendEventWithOriginIndexesEvent(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	ev, err := st.AppendEventWithOrigin(ctx, EventInput{
		Kind:    "work.observation",
		Scope:   "user",
		Subject: "self",
		Origin:  OriginAgent,
		Session: SessionBackground,
		Payload: map[string]any{"text": "修好了构建脚本"},
	})
	if err != nil {
		t.Fatalf("AppendEventWithOrigin: %v", err)
	}

	var origin, session, subject string
	if err := db.QueryRowContext(ctx,
		`SELECT origin_class, session_kind, subject FROM memory_events WHERE event_id = ?`, ev.EventID).
		Scan(&origin, &session, &subject); err != nil {
		t.Fatalf("read columns: %v", err)
	}
	if origin != "agent" || session != "background" || subject != "self" {
		t.Errorf("columns = %q/%q/%q", origin, session, subject)
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	if payload["origin_class"] != "agent" || payload["session_kind"] != "background" || payload["subject"] != "self" {
		t.Errorf("payload does not carry provenance: %v", payload)
	}

	var kind string
	if err := db.QueryRowContext(ctx, `SELECT kind FROM memory_fts WHERE doc_id = ?`, ev.EventID).Scan(&kind); err != nil {
		t.Fatalf("event is not indexed in FTS: %v", err)
	}
	if kind != "event" {
		t.Errorf("fts kind = %q, want event", kind)
	}
}

func TestVerifyChainAcceptsLegacyAndOriginEvents(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	for _, payload := range []string{`{"text":"first"}`, `{"text":"second"}`} {
		if _, err := st.AppendEvent(ctx, "note", "user", "user_direct", payload); err != nil {
			t.Fatalf("legacy append: %v", err)
		}
	}
	if _, err := st.AppendEventWithOrigin(ctx, EventInput{
		Kind: "conversation.turn", Scope: "user", Subject: "user",
		Origin: OriginOwner, Session: SessionInteractive,
		Payload: map[string]any{"prompt": "你好"},
	}); err != nil {
		t.Fatalf("origin append: %v", err)
	}
	n, err := st.VerifyChain(ctx)
	if err != nil {
		t.Fatalf("VerifyChain: %v", err)
	}
	if n != 3 {
		t.Fatalf("verified %d events, want 3", n)
	}
}

func TestSearchHybridFindsEventContent(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	ev, err := st.AppendEventWithOrigin(ctx, EventInput{
		Kind: "conversation.turn", Scope: "user", Subject: "user",
		Origin: OriginOwner, Session: SessionInteractive,
		Payload: map[string]any{"prompt": "香橙派上跑基准的延迟是多少"},
	})
	if err != nil {
		t.Fatalf("append: %v", err)
	}

	hits, err := st.SearchHybrid(ctx, "香橙派 基准", nil, 5)
	if err != nil {
		t.Fatalf("SearchHybrid: %v", err)
	}
	found := false
	for _, h := range hits {
		if h.DocID == ev.EventID {
			found = true
			if !strings.Contains(h.Content, "香橙派") {
				t.Errorf("hit content = %q", h.Content)
			}
		}
	}
	if !found {
		t.Fatalf("event %s not in hits: %+v", ev.EventID, hits)
	}
}
