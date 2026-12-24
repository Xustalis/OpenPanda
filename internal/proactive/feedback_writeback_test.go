// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type cardOutcomeEvent struct {
	kind, subject, session, origin string
	payload                        map[string]any
}

func cardOutcomeEvents(t *testing.T, db *sql.DB) []cardOutcomeEvent {
	t.Helper()
	rows, err := db.Query(`SELECT kind, subject, session_kind, origin_class, payload_json FROM memory_events WHERE kind = 'work.card_outcome' ORDER BY seq`)
	if err != nil {
		t.Fatalf("read card outcomes: %v", err)
	}
	defer rows.Close()
	var out []cardOutcomeEvent
	for rows.Next() {
		var ev cardOutcomeEvent
		var payload string
		if err := rows.Scan(&ev.kind, &ev.subject, &ev.session, &ev.origin, &payload); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if err := json.Unmarshal([]byte(payload), &ev.payload); err != nil {
			t.Fatalf("payload is not JSON: %v", err)
		}
		out = append(out, ev)
	}
	return out
}

func TestCardOutcomeWritesSelfObservation(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	loop := NewLoopStore(db)
	card, err := loop.CreateCard(ctx, ProactiveCard{
		Kind: "speculative_draft", Title: "已为「机器人竞赛」预制准备草稿", Summary: "隔离区已生成 PREP_DRAFT.md",
	})
	if err != nil {
		t.Fatalf("create card: %v", err)
	}
	if err := loop.ResolveCard(ctx, card.CardID, "accepted"); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	events := cardOutcomeEvents(t, db)
	if len(events) != 1 {
		t.Fatalf("card outcome events = %d, want 1", len(events))
	}
	ev := events[0]
	if ev.subject != "self" || ev.session != string(memory.SessionBackground) || ev.origin != string(memory.OriginAgent) {
		t.Fatalf("event = %+v, want a self observation from a background agent session", ev)
	}
	if ev.payload["user_acted"] != true || ev.payload["outcome"] != "accepted" || ev.payload["card_id"] != card.CardID {
		t.Fatalf("payload = %+v, want user_acted=true for the accepted card", ev.payload)
	}
	text, _ := ev.payload["text"].(string)
	if text == "" {
		t.Fatalf("payload has no experience text: %+v", ev.payload)
	}

	// A dismissed card is a decision too, but not one that validates the work.
	dismissed, err := loop.CreateCard(ctx, ProactiveCard{Kind: "speculative_draft", Title: "另一张草稿"})
	if err != nil {
		t.Fatalf("create card: %v", err)
	}
	if err := loop.ResolveCard(ctx, dismissed.CardID, "dismissed"); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	events = cardOutcomeEvents(t, db)
	if len(events) != 2 || events[1].payload["user_acted"] != false || events[1].payload["outcome"] != "dismissed" {
		t.Fatalf("dismissed card events = %+v, want user_acted=false", events)
	}
}

func TestDraftEditWritesEditedOutcome(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	loop := NewLoopStore(db)
	card, err := loop.CreateCard(ctx, ProactiveCard{Kind: "speculative_draft", Title: "准备草稿", Summary: "原始摘要"})
	if err != nil {
		t.Fatalf("create card: %v", err)
	}
	original := "这是模型起草的原文，列出了三个要点。"
	edited := "我改成了完全不同的写法：先给结论，再列两条依据，其余删掉。"
	out, err := loop.RecordDraftEditFeedback(ctx, card.CardID, original, edited)
	if err != nil || out.Classification == "adopted_verbatim" {
		t.Fatalf("edit feedback = %+v, %v; want a real edit", out, err)
	}
	events := cardOutcomeEvents(t, db)
	if len(events) != 1 || events[0].payload["outcome"] != "edited" || events[0].payload["user_acted"] != true {
		t.Fatalf("edited card events = %+v, want one edited outcome with user_acted=true", events)
	}
}

func TestRecordCardOutcomeRejectsUnknownOutcome(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	loop := NewLoopStore(db)
	card, err := loop.CreateCard(ctx, ProactiveCard{Kind: "speculative_draft", Title: "草稿"})
	if err != nil {
		t.Fatalf("create card: %v", err)
	}
	if err := loop.RecordCardOutcome(ctx, memory.NewLongTermStore(db), card.CardID, "maybe"); err == nil {
		t.Fatal("an unknown outcome was accepted")
	}
	if err := loop.RecordCardOutcome(ctx, memory.NewLongTermStore(db), "card-missing", "accepted"); err == nil {
		t.Fatal("an unknown card was accepted")
	}
	if len(cardOutcomeEvents(t, db)) != 0 {
		t.Fatal("a rejected outcome still wrote an event")
	}
}
