// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"testing"
	"time"
)

func entryWithTriggers(t *testing.T, st *LongTermStore, key, content string, triggers ...string) Entry {
	t.Helper()
	e, err := st.UpsertEntry(context.Background(), Entry{
		Subject: "user", AttrKey: key, Content: content, Status: EntryStatusActive, Triggers: triggers,
	})
	if err != nil {
		t.Fatalf("upsert %s: %v", key, err)
	}
	return e
}

func TestTriggerInjectionThresholdAndCap(t *testing.T) {
	st := newSearchStore(t)
	ctx := context.Background()
	now := time.Now()

	strong := entryWithTriggers(t, st, "user.a", "STRONG_A", "gateway")
	strong2 := entryWithTriggers(t, st, "user.b", "STRONG_B", "gateway", "setup")
	strong3 := entryWithTriggers(t, st, "user.c", "STRONG_C", "gateway", "check")
	weak := entryWithTriggers(t, st, "user.d", "WEAK_D", "gateway", "unrelated", "words", "here")
	none := entryWithTriggers(t, st, "user.e", "NONE_E", "coffee")

	entries, err := st.MatchTriggers(ctx, "please check the gateway setup", nil, now)
	if err != nil {
		t.Fatalf("MatchTriggers: %v", err)
	}
	if len(entries) != triggerMaxPerTurn {
		t.Fatalf("injected %d entries, want the cap of %d: %+v", len(entries), triggerMaxPerTurn, entries)
	}
	ids := map[string]bool{}
	for _, e := range entries {
		ids[e.EntryID] = true
	}
	if ids[weak.EntryID] {
		t.Error("a weak match (one trigger word of four) crossed the threshold")
	}
	if ids[none.EntryID] {
		t.Error("an unrelated entry was injected")
	}
	if !ids[strong.EntryID] && !ids[strong2.EntryID] && !ids[strong3.EntryID] {
		t.Fatalf("none of the strong matches was injected: %+v", entries)
	}
}

func TestTriggerInjectionSkipsSuperseded(t *testing.T) {
	st := newSearchStore(t)
	ctx := context.Background()
	old := entryWithTriggers(t, st, "user.style.language", "OLD_DIRECTIVE", "language")
	fresh := entryWithTriggers(t, st, "user.style.language", "NEW_DIRECTIVE", "language")

	entries, err := st.MatchTriggers(ctx, "what language should you use", nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].EntryID != fresh.EntryID {
		t.Fatalf("entries = %+v, want only the active one (old=%s)", entries, old.EntryID)
	}
}

func TestTriggerMatchingHandlesCJKAndLatin(t *testing.T) {
	st := newSearchStore(t)
	ctx := context.Background()

	cjk := entryWithTriggers(t, st, "user.contest", "CONTEST_REMINDER", "比赛")
	latin := entryWithTriggers(t, st, "user.gateway", "GATEWAY_RULE", "gateway")
	plural := entryWithTriggers(t, st, "user.gateways", "GATEWAYS_RULE", "gateway")

	entries, err := st.MatchTriggers(ctx, "今天比赛报名开始了吗", nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].EntryID != cjk.EntryID {
		t.Fatalf("CJK trigger did not match inside a sentence: %+v", entries)
	}

	entries, err = st.MatchTriggers(ctx, "gateway setup", nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.EntryID == latin.EntryID {
			found = true
		}
	}
	if !found {
		t.Fatalf("Latin whole-word trigger did not match: %+v", entries)
	}

	entries, err = st.MatchTriggers(ctx, "the gateways are down", nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.EntryID == latin.EntryID || e.EntryID == plural.EntryID {
			t.Fatalf("a plural must not match a whole-word trigger: %+v", entries)
		}
	}
}

func TestTriggerVectorMatch(t *testing.T) {
	st := newSearchStore(t)
	ctx := context.Background()
	// The trigger word and the message share a concept dimension, not a token.
	e := entryWithTriggers(t, st, "user.host", "HOST_RULE", "machine")
	queryVec, _, err := st.EmbedQuery(ctx, "gateway")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := st.MatchTriggers(ctx, "the gateway is unreachable", queryVec, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].EntryID != e.EntryID {
		t.Fatalf("vector trigger match failed: %+v", entries)
	}
}
