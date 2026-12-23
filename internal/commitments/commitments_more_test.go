// SPDX-License-Identifier: AGPL-3.0-or-later

package commitments

import (
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/sessions"
)

func TestSourcesFromSessionsOnlyUserTurns(t *testing.T) {
	store := sessions.NewStore(t.TempDir())
	sess, err := store.Create("对话")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	if _, err := store.AppendTurns(sess.ID,
		sessions.Turn{Role: "user", Text: "我答应周五前把周报发给张教授", TS: now.Unix()},
		sessions.Turn{Role: "assistant", Text: "好的，我会帮你整理并按时发送", TS: now.Unix()},
	); err != nil {
		t.Fatal(err)
	}
	srcs := SourcesFromSessions(store, now, 10)
	if len(srcs) != 1 {
		t.Fatalf("sources=%d, want 1", len(srcs))
	}
	if strings.Contains(srcs[0].Text, "我会帮你") {
		t.Fatalf("assistant turn leaked into source: %q", srcs[0].Text)
	}
	if !strings.Contains(srcs[0].Text, "我答应周五前") {
		t.Fatalf("user turn missing: %q", srcs[0].Text)
	}
}

func TestExtractCommitmentsChatPronounDirections(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	opts := ExtractOptions{Now: now, Hostile: true}

	// In chat, "请你周五前回复" is the user asking the assistant: the user owes.
	got := ExtractCommitments("请你周五前回复确认。", opts)
	if len(got) != 1 || got[0].Direction != defense.DirectionIOwe {
		t.Fatalf("chat 请你: %+v, want i_owe", got)
	}
	// A third-party promise stays they_owe even in chat.
	got = ExtractCommitments("王老师答应周五前把审稿意见发给我。", opts)
	if len(got) != 1 || got[0].Direction != defense.DirectionTheyOwe {
		t.Fatalf("chat third party: %+v, want they_owe", got)
	}
	// An assistant-style sentence quoted by the user is not a commitment.
	got = ExtractCommitments("好的，我会帮你整理邮件。", opts)
	if len(got) != 0 {
		t.Fatalf("assistant promise should be skipped in chat: %+v", got)
	}
	// Mail keeps the original 你=other-party reading.
	mail := ExtractCommitments("请你在周五前回复确认。", ExtractOptions{Now: now})
	if len(mail) != 1 || mail[0].Direction != defense.DirectionTheyOwe {
		t.Fatalf("mail 请你: %+v, want they_owe", mail)
	}
}

func TestDraftTextRealNewlineAndTranslator(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	c := defense.Commitment{Counterparty: "alice", Summary: "提交报告", DueAt: now.Add(2 * time.Hour).Unix(), Status: defense.CommitmentStatusOverdue}

	fallback := draftText(c, now, nil)
	if strings.Contains(fallback, `\n`) {
		// legacy literal backslash+n must not appear
		t.Fatalf("fallback draft still contains literal backslash-n: %q", fallback)
	}
	if !strings.HasSuffix(fallback, "\n") {
		t.Fatalf("fallback draft lacks a real trailing newline: %q", fallback)
	}
	if !strings.Contains(fallback, "提交报告") || !strings.Contains(fallback, "alice") {
		t.Fatalf("fallback draft lost fields: %q", fallback)
	}

	var seenKey string
	translated := draftText(c, now, func(key string, pairs ...string) string {
		seenKey = key
		return key + "|" + strings.Join(pairs, ",")
	})
	if seenKey != "commitments.followup.overdueLine" {
		t.Fatalf("translator key=%q, want commitments.followup.overdueLine", seenKey)
	}
	if !strings.HasSuffix(translated, "\n") {
		t.Fatalf("translated draft lacks trailing newline: %q", translated)
	}
	if strings.Contains(translated, `\n`) {
		t.Fatalf("translated draft contains literal backslash-n: %q", translated)
	}

	waiting := c
	waiting.Status = defense.CommitmentStatusWaitingOther
	seenKey = ""
	_ = draftText(waiting, now, func(key string, pairs ...string) string {
		seenKey = key
		return key
	})
	if seenKey != "commitments.followup.waitingLine" {
		t.Fatalf("waiting key=%q, want commitments.followup.waitingLine", seenKey)
	}
}
