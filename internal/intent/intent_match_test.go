// SPDX-License-Identifier: AGPL-3.0-or-later

package intent

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// conceptEmbedder maps a few related words onto one dimension so a paraphrase
// is retrievable without any literal overlap.
type conceptEmbedder struct {
	dims     int
	concepts map[string]int
}

func (e conceptEmbedder) ModelTag() string { return "intent-test-embedder" }

func (e conceptEmbedder) EmbedInt8(_ context.Context, text string) ([]byte, error) {
	acc := make([]float64, e.dims)
	for _, tok := range conceptTokens(text) {
		if d, ok := e.concepts[tok]; ok {
			acc[d] += 1
		}
	}
	return memory.QuantizeFloat64ToInt8(acc), nil
}

// conceptTokens splits Latin/number runs into lowercased words and Han runs
// into adjacent bigrams, so unspaced Chinese text maps onto concept entries.
func conceptTokens(text string) []string {
	var out []string
	var han []rune
	var word strings.Builder
	flushHan := func() {
		switch len(han) {
		case 0:
		case 1:
			out = append(out, string(han))
		default:
			for i := 0; i+1 < len(han); i++ {
				out = append(out, string(han[i:i+2]))
			}
		}
		han = han[:0]
	}
	flushWord := func() {
		if word.Len() > 0 {
			out = append(out, strings.ToLower(word.String()))
			word.Reset()
		}
	}
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			flushWord()
			han = append(han, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			word.WriteRune(r)
		default:
			flushWord()
			flushHan()
		}
	}
	flushWord()
	flushHan()
	return out
}

func TestIntentMatchHybridFindsParaphrase(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	lt := memory.NewLongTermStore(db).WithEmbedder(conceptEmbedder{
		dims: 8,
		concepts: map[string]int{
			"比赛": 0, "赛区": 0, "竞赛": 0, "机器人": 0,
			"报名": 1,
		},
	})
	st := NewStore(db)

	it, err := st.Create(ctx, Intent{
		Kind:                KindCampaign,
		Horizon:             "year",
		Title:               "全国机器人竞赛",
		NorthStarMD:         "提前完成赛区红头文件核验",
		OpportunityPatterns: []string{"比赛"},
		Status:              StatusActive,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// The substring matcher cannot see a paraphrase.
	old, err := st.MatchOpportunity(ctx, "赛区报名开始了")
	if err != nil {
		t.Fatalf("MatchOpportunity: %v", err)
	}
	if len(old) != 0 {
		t.Fatalf("substring matcher unexpectedly matched: %+v", old)
	}

	hits, scores, err := st.MatchOpportunityHybrid(ctx, lt, "赛区报名开始了", time.Now())
	if err != nil {
		t.Fatalf("MatchOpportunityHybrid: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != it.ID {
		t.Fatalf("hybrid match = %+v, want the campaign %s", hits, it.ID)
	}
	if scores[0] < 0.25 {
		t.Errorf("score = %v, want a confident match", scores[0])
	}
}

func TestIntentMatchHybridIgnoresUnrelated(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	lt := memory.NewLongTermStore(db).WithEmbedder(conceptEmbedder{
		dims:     8,
		concepts: map[string]int{"比赛": 0, "赛区": 0, "竞赛": 0, "机器人": 0, "报名": 1},
	})
	st := NewStore(db)
	if _, err := st.Create(ctx, Intent{
		Kind: KindCampaign, Horizon: "year", Title: "全国机器人竞赛",
		OpportunityPatterns: []string{"比赛"}, Status: StatusActive,
	}); err != nil {
		t.Fatal(err)
	}
	hits, _, err := st.MatchOpportunityHybrid(ctx, lt, "今天午饭吃什么", time.Now())
	if err != nil {
		t.Fatalf("MatchOpportunityHybrid: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("unrelated text matched: %+v", hits)
	}
}

func TestIntentMatchHybridSkipsArchived(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	lt := memory.NewLongTermStore(db).WithEmbedder(conceptEmbedder{
		dims:     8,
		concepts: map[string]int{"比赛": 0, "赛区": 0, "竞赛": 0, "机器人": 0, "报名": 1},
	})
	st := NewStore(db)
	it, err := st.Create(ctx, Intent{
		Kind: KindCampaign, Horizon: "year", Title: "全国机器人竞赛",
		OpportunityPatterns: []string{"比赛"}, Status: StatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateStatus(ctx, it.ID, StatusArchived); err != nil {
		t.Fatal(err)
	}
	hits, _, err := st.MatchOpportunityHybrid(ctx, lt, "赛区报名开始了", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("an archived intent was awakened: %+v", hits)
	}
}
