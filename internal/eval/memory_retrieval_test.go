// SPDX-License-Identifier: AGPL-3.0-or-later

package eval

import (
	"context"
	"database/sql"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

const evalEmbedTag = "eval-synonym-v1"

func newEvalStore(t *testing.T, groups [][]string) (*memory.LongTermStore, *sql.DB) {
	t.Helper()
	db := testdb.Open(t)
	return memory.NewLongTermStore(db).WithEmbedder(evalEmbedder{
		tag: evalEmbedTag, dims: len(groups) + 32, groups: groups,
	}), db
}

// shiftEvent moves an event's write time, the way a ten-year history would
// have recorded it. The sweep and the search read the column, not the clock.
func shiftEvent(t *testing.T, db *sql.DB, eventID string, at time.Time) {
	t.Helper()
	if _, err := db.Exec(`UPDATE memory_events SET created_at = ? WHERE event_id = ?`, at.Unix(), eventID); err != nil {
		t.Fatalf("shift event %s: %v", eventID, err)
	}
}

func seedWorldEntry(t *testing.T, st *memory.LongTermStore, key, content string, importance int) memory.Entry {
	t.Helper()
	e, err := st.UpsertEntry(context.Background(), memory.Entry{
		Subject: "world", AttrKey: key, Content: content, Status: memory.EntryStatusActive, Importance: importance,
	})
	if err != nil {
		t.Fatalf("seed entry %s: %v", key, err)
	}
	return e
}

func hitByID(hits []memory.SearchHit, id string) (memory.SearchHit, bool) {
	for _, h := range hits {
		if h.DocID == id {
			return h, true
		}
	}
	return memory.SearchHit{}, false
}

// TestRetrievalMergesSemanticAndLexicalSignals pins the merge: relevance is
// 0.7 x semantic + 0.3 x normalized keyword, the keyword part never exceeds 1,
// and a document that both signals point at outranks one only one of them does.
func TestRetrievalMergesSemanticAndLexicalSignals(t *testing.T) {
	st, _ := newEvalStore(t, [][]string{
		{"deploy", "release"},
		{"deadline", "due"},
		{"k1", "k2", "k3"},
	})
	ctx := context.Background()
	semanticOnly := seedWorldEntry(t, st, "k1", "release schedule", 0)
	keywordOnly := seedWorldEntry(t, st, "k2", "date plan", 0)
	both := seedWorldEntry(t, st, "k3", "release date", 0)

	hits, err := st.Search(ctx, memory.SearchOptions{Query: "deploy due date", TopK: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	for _, h := range hits {
		want := 0.7*h.Sem + 0.3*h.KW
		if math.Abs(h.Rel-want) > 1e-9 {
			t.Errorf("%s: rel = %v, want 0.7*%v + 0.3*%v = %v", h.DocID, h.Rel, h.Sem, h.KW, want)
		}
		if h.KW < 0 || h.KW > 1 {
			t.Errorf("%s: keyword component = %v, want within [0,1]", h.DocID, h.KW)
		}
	}
	sem, okSem := hitByID(hits, semanticOnly.EntryID)
	kw, okKW := hitByID(hits, keywordOnly.EntryID)
	bothHit, okBoth := hitByID(hits, both.EntryID)
	if !okSem || !okKW || !okBoth {
		t.Fatalf("hits = %+v, want all three documents", hits)
	}
	if sem.KW != 0 || sem.Sem < 0.3 {
		t.Errorf("semantic-only hit = sem %v kw %v, want kw 0 and a real semantic score", sem.Sem, sem.KW)
	}
	if kw.KW == 0 || kw.Sem >= sem.Sem {
		t.Errorf("keyword-only hit = sem %v kw %v, want a keyword score and the weaker semantic one", kw.Sem, kw.KW)
	}
	if bothHit.Sem <= sem.Sem || bothHit.KW == 0 {
		t.Errorf("both-signals hit = sem %v kw %v", bothHit.Sem, bothHit.KW)
	}
	if hits[0].DocID != both.EntryID {
		t.Fatalf("top hit = %s, want the document both signals point at (%s)", hits[0].DocID, both.EntryID)
	}
}

// TestRetrievalAppliesTieredDecay pins the per-tier decay: an old event ranks
// below a recent one with the same relevance, the threshold acts before decay
// so the old one is still eligible, and a curated entry does not decay.
func TestRetrievalAppliesTieredDecay(t *testing.T) {
	st, db := newEvalStore(t, [][]string{{"gateway"}, {"k1"}})
	ctx := context.Background()
	now := time.Now()
	const text = "gateway timeout on the deploy host"

	recent, err := st.AppendEventWithOrigin(ctx, memory.EventInput{
		Kind: "work.observation", Scope: "user", Subject: "self",
		Origin: memory.OriginAgent, Session: memory.SessionInteractive,
		Payload: map[string]any{"text": text},
	})
	if err != nil {
		t.Fatalf("append recent: %v", err)
	}
	old, err := st.AppendEventWithOrigin(ctx, memory.EventInput{
		Kind: "work.observation", Scope: "user", Subject: "self",
		Origin: memory.OriginAgent, Session: memory.SessionInteractive,
		Payload: map[string]any{"text": text},
	})
	if err != nil {
		t.Fatalf("append old: %v", err)
	}
	shiftEvent(t, db, recent.EventID, now.AddDate(0, 0, -1))
	shiftEvent(t, db, old.EventID, now.AddDate(0, 0, -2000))
	entry := seedWorldEntry(t, st, "k1", text, 0)

	hits, err := st.Search(ctx, memory.SearchOptions{Query: "gateway timeout", TopK: 5, Now: now})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	recentHit, okRecent := hitByID(hits, recent.EventID)
	oldHit, okOld := hitByID(hits, old.EventID)
	entryHit, okEntry := hitByID(hits, entry.EntryID)
	if !okRecent || !okOld || !okEntry {
		t.Fatalf("hits = %+v, want both events and the entry", hits)
	}
	if math.Abs(recentHit.Rel-oldHit.Rel) > 1e-9 {
		t.Fatalf("relevance differs before decay: recent %v old %v", recentHit.Rel, oldHit.Rel)
	}
	if recentHit.Score <= oldHit.Score {
		t.Fatalf("recent event score %v is not above the 2000-day-old one %v", recentHit.Score, oldHit.Score)
	}
	if oldHit.Rel < 0.25 {
		t.Fatalf("the threshold acted on the decayed score: rel = %v", oldHit.Rel)
	}
	if math.Abs(entryHit.Score-entryHit.Rel) > 1e-9 {
		t.Fatalf("curated entry decayed: score %v rel %v", entryHit.Score, entryHit.Rel)
	}
	if entryHit.Score <= oldHit.Score {
		t.Fatalf("curated entry %v does not outrank the decayed event %v", entryHit.Score, oldHit.Score)
	}
}

// TestRetrievalWeightsImportance pins the importance multiplier: two entries
// with the same relevance rank by importance, so an old but important entry
// is not lost to a trivial one.
func TestRetrievalWeightsImportance(t *testing.T) {
	st, _ := newEvalStore(t, [][]string{{"deploy", "runbook"}, {"k1", "k2"}})
	high := seedWorldEntry(t, st, "k1", "deploy runbook", 9)
	seedWorldEntry(t, st, "k2", "deploy runbook", 1)

	hits, err := st.Search(context.Background(), memory.SearchOptions{Query: "deploy runbook", TopK: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("hits = %+v, want both entries", hits)
	}
	if math.Abs(hits[0].Rel-hits[1].Rel) > 1e-9 {
		t.Fatalf("relevance differs: %v vs %v", hits[0].Rel, hits[1].Rel)
	}
	if hits[0].DocID != high.EntryID {
		t.Fatalf("top hit = %s, want the importance-9 entry %s", hits[0].DocID, high.EntryID)
	}
	if ratio := hits[0].Score / hits[1].Score; math.Abs(ratio-9) > 1e-6 {
		t.Fatalf("score ratio = %v, want 9", ratio)
	}
}

// TestRetrievalDiversifiesWithMMR pins the diversity pass: two documents that
// are identical in content and vector, and a third that is equally relevant
// but less similar to them, fill the top two as one duplicate plus the third —
// and the scores the hits carry are still their own.
func TestRetrievalDiversifiesWithMMR(t *testing.T) {
	st, _ := newEvalStore(t, [][]string{{"deploy"}, {"due"}, {"k1", "k2"}, {"z9"}})
	dupA := seedWorldEntry(t, st, "k1", "deploy due", 0)
	dupB := seedWorldEntry(t, st, "k2", "deploy due", 0)
	distinct := seedWorldEntry(t, st, "z9", "deploy due", 0)

	hits, err := st.Search(context.Background(), memory.SearchOptions{Query: "deploy due", TopK: 2})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("hits = %+v, want 2", hits)
	}
	duplicates := 0
	for _, h := range hits {
		if h.DocID == dupA.EntryID || h.DocID == dupB.EntryID {
			duplicates++
		}
	}
	if duplicates != 1 {
		t.Fatalf("top two carry %d duplicates: %+v", duplicates, hits)
	}
	if _, ok := hitByID(hits, distinct.EntryID); !ok {
		t.Fatalf("the distinct document is missing from the top two: %+v", hits)
	}
}

// TestRetrievalFiltersForeignModelTag pins the vector-consistency rule: a
// vector stored under another model tag is never compared, so a model switch
// cannot silently mix embeddings. Re-tagging brings the document back.
func TestRetrievalFiltersForeignModelTag(t *testing.T) {
	st, _ := newEvalStore(t, [][]string{{"deploy", "release"}, {"deadline", "due", "schedule"}})
	ctx := context.Background()

	mine, err := st.AppendEventWithOrigin(ctx, memory.EventInput{
		Kind: "work.observation", Scope: "user", Subject: "self",
		Origin: memory.OriginAgent, Session: memory.SessionInteractive,
		Payload: map[string]any{"text": "release schedule"},
	})
	if err != nil {
		t.Fatalf("append mine: %v", err)
	}
	foreign, err := st.AppendEventWithOrigin(ctx, memory.EventInput{
		Kind: "work.observation", Scope: "user", Subject: "self",
		Origin: memory.OriginAgent, Session: memory.SessionInteractive,
		Payload: map[string]any{"text": "release timeline"},
	})
	if err != nil {
		t.Fatalf("append foreign: %v", err)
	}
	vec, _, err := st.EmbedQuery(ctx, "release timeline")
	if err != nil || len(vec) == 0 {
		t.Fatalf("embed: %v", err)
	}
	if err := st.StoreVector(ctx, foreign.EventID, "some-other-model", vec); err != nil {
		t.Fatalf("store foreign vector: %v", err)
	}

	hits, err := st.Search(ctx, memory.SearchOptions{Query: "deploy due", TopK: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if _, ok := hitByID(hits, mine.EventID); !ok {
		t.Fatalf("same-tag vector was not recalled: %+v", hits)
	}
	if _, ok := hitByID(hits, foreign.EventID); ok {
		t.Fatalf("a vector under another model tag was compared: %+v", hits)
	}

	if err := st.StoreVector(ctx, foreign.EventID, evalEmbedTag, vec); err != nil {
		t.Fatalf("re-tag vector: %v", err)
	}
	hits, err = st.Search(ctx, memory.SearchOptions{Query: "deploy due", TopK: 5})
	if err != nil {
		t.Fatalf("Search after re-tag: %v", err)
	}
	if _, ok := hitByID(hits, foreign.EventID); !ok {
		t.Fatalf("re-tagged vector is still not recalled: %+v", hits)
	}
}

// TestFallbackEmbedderDegradedRecall states what the n-gram fallback is good
// for and what it is not: near-miss spellings are recalled at a lower bar than
// a real model needs, and a synonym that shares no characters is not recalled
// at all. The fallback's model tag says so.
func TestFallbackEmbedderDegradedRecall(t *testing.T) {
	fallback := memory.NewLocalSemanticEmbedder()
	st := memory.NewLongTermStore(testdb.Open(t)).WithEmbedder(fallback)
	ctx := context.Background()
	if tag := fallback.ModelTag(); !strings.HasPrefix(tag, "local-ngram-int8") {
		t.Fatalf("fallback model tag = %q, want the local n-gram tag", tag)
	}

	docs := []string{
		"The home server runs Debian on ARM64",
		"Deployment window is Saturday at 03:00",
		"PostgreSQL connection pool size is 20",
		"Release checklist requires a signed tag",
		"OrangePi 3B edge node uses a 5V power supply",
		"Conference paper deadline is March 15",
		"Backup snapshots are kept for 90 days",
		"Preferred editor is Neovim with LSP",
	}
	ids := make([]string, len(docs))
	for i, content := range docs {
		ids[i] = seedWorldEntry(t, st, "doc."+string(rune('a'+i)), content, 0).EntryID
	}
	// One-character typos: the fallback's stated strength.
	typos := []string{
		"The home server runs Debain on ARM64",
		"Deployment window is Saturday at 03:01",
		"PostgreSQL connection pool size is 21",
		"Release checklist requires a signed tags",
		"OrangePi 3B edge node uses a 5V power suply",
		"Conference paper deadline is March 16",
		"Backup snapshots are kept for 91 days",
		"Preferred editor is Neovim with LDP",
	}
	hits := 0
	for i, query := range typos {
		got, err := st.Search(ctx, memory.SearchOptions{Query: query, TopK: 1})
		if err != nil {
			t.Fatalf("Search %q: %v", query, err)
		}
		if len(got) == 1 && got[0].DocID == ids[i] {
			hits++
		}
	}
	if rate := float64(hits) / float64(len(typos)); rate < 0.6 {
		t.Fatalf("fallback near-miss recall = %.0f%%, want at least the degraded bar of 60%%", rate*100)
	}

	// A synonym with no shared characters is beyond the fallback.
	got, err := st.Search(ctx, memory.SearchOptions{Query: "家里的服务器用什么操作系统", TopK: 3})
	if err != nil {
		t.Fatalf("Search synonym: %v", err)
	}
	if _, ok := hitByID(got, ids[0]); ok {
		t.Fatalf("the n-gram fallback recalled a cross-lingual synonym: %+v", got)
	}
}

// TestNoHardMatchParaphrase is the "no keyword table" gate: the same facts and
// intents are retrieved with the original wording and with a paraphrase that
// shares no keyword with it, and both return the same documents.
func TestNoHardMatchParaphrase(t *testing.T) {
	st, _ := newEvalStore(t, [][]string{
		{"debian", "system", "os", "系统", "服务", "务器", "器跑", "跑什", "什么", "家用", "家里", "server", "home", "runs", "run"},
		{"部署", "布窗", "窗口", "发版", "发布", "布时", "时间", "周几", "周几", "安排", "deploy", "window", "schedule"},
		{"咖啡", "啡机", "咖啡机", "coffee", "machine", "清洗", "洗周", "周期", "clean", "cycle"},
		{"论文", "文截", "截稿", "稿日", "日期", "deadline", "paper", "due", "三月", "月十", "十五", "march"},
	})
	ctx := context.Background()

	cases := []struct {
		key        string
		content    string
		original   string
		paraphrase string
	}{
		{"k1", "The home server runs Debian", "家里的服务器跑什么系统", "what system does the home server run"},
		{"k2", "部署窗口定在周六凌晨", "什么时候发版", "deploy window schedule"},
		{"k3", "咖啡机清洗周期是两周", "咖啡机多久清洗一次", "coffee machine clean cycle"},
		{"k4", "论文截稿日期是三月十五日", "论文哪天截止", "paper deadline due March"},
	}
	for _, tc := range cases {
		seedWorldEntry(t, st, tc.key, tc.content, 0)
	}
	for _, tc := range cases {
		var tops [2]string
		for i, query := range []string{tc.original, tc.paraphrase} {
			hits, err := st.Search(ctx, memory.SearchOptions{Query: query, TopK: 3})
			if err != nil {
				t.Fatalf("Search %q: %v", query, err)
			}
			if len(hits) == 0 {
				t.Fatalf("query %q recalled nothing", query)
			}
			tops[i] = hits[0].DocID
		}
		if tops[0] != tops[1] {
			t.Errorf("%q: original wording found %s, paraphrase found %s", tc.content, tops[0], tops[1])
		}
	}

	// Intents wake the same way.
	db := testdb.Open(t)
	lt := memory.NewLongTermStore(db).WithEmbedder(evalEmbedder{
		tag: evalEmbedTag, dims: 36, groups: [][]string{
			{"比赛", "赛区", "竞赛", "机器", "器人", "机器", "人竞", "赛红", "红头", "头文", "文件", "通知", "知文", "比赛", "报名"},
		},
	})
	ist := intent.NewStore(db)
	campaign, err := ist.Create(ctx, intent.Intent{
		Kind: intent.KindCampaign, Horizon: "year", Title: "全国机器人竞赛",
		NorthStarMD: "提前完成赛区红头文件核验", OpportunityPatterns: []string{"比赛"}, Status: intent.StatusActive,
	})
	if err != nil {
		t.Fatalf("Create intent: %v", err)
	}
	original, _, err := ist.MatchOpportunityHybrid(ctx, lt, "帮我看看机器人竞赛红头文件", time.Now())
	if err != nil {
		t.Fatalf("MatchOpportunityHybrid: %v", err)
	}
	paraphrase, _, err := ist.MatchOpportunityHybrid(ctx, lt, "看一下那个比赛报名的通知文件", time.Now())
	if err != nil {
		t.Fatalf("MatchOpportunityHybrid paraphrase: %v", err)
	}
	if len(original) != 1 || original[0].ID != campaign.ID {
		t.Fatalf("original wording woke %+v, want the campaign", original)
	}
	if len(paraphrase) != 1 || paraphrase[0].ID != campaign.ID {
		t.Fatalf("paraphrase woke %+v, want the campaign", paraphrase)
	}
	unrelated, _, err := ist.MatchOpportunityHybrid(ctx, lt, "今天午饭吃什么", time.Now())
	if err != nil {
		t.Fatalf("MatchOpportunityHybrid unrelated: %v", err)
	}
	if len(unrelated) != 0 {
		t.Fatalf("unrelated text woke %+v", unrelated)
	}
}

// TestTenYearRetrievalWithRealEmbedder is the semantic-quality benchmark. It
// needs a loopback embedding endpoint (OPENPANDA_EVAL_EMBED_ENDPOINT) and
// skips without one: CI runs the algorithm gates above with a deterministic
// embedder instead. The corpus covers near-synonyms, superseded values and
// cross-lingual pairs across ten years; a perfect score means the benchmark
// is not discriminative and fails.
func TestTenYearRetrievalWithRealEmbedder(t *testing.T) {
	endpoint := strings.TrimSpace(os.Getenv("OPENPANDA_EVAL_EMBED_ENDPOINT"))
	if endpoint == "" {
		t.Skip("OPENPANDA_EVAL_EMBED_ENDPOINT is not set")
	}
	model := strings.TrimSpace(os.Getenv("OPENPANDA_EVAL_EMBED_MODEL"))
	emb, err := memory.NewLocalHTTPEmbedder(endpoint, model)
	if err != nil {
		t.Fatalf("embedding endpoint: %v", err)
	}
	recall, temporal, baseline := runTenYearRetrieval(t, emb)
	t.Logf("10-year retrieval with %s: top-5 recall %.0f%%, temporal %.0f%%, unrelated-query baseline %.0f%%",
		emb.ModelTag(), recall*100, temporal*100, baseline*100)
	if recall < 0.90 {
		t.Fatalf("top-5 recall = %.0f%%, want >= 90%%", recall*100)
	}
	if temporal < 0.85 {
		t.Fatalf("temporal accuracy = %.0f%%, want >= 85%%", temporal*100)
	}
	if recall >= 1.0 {
		t.Fatal("a perfect recall means the benchmark cannot tell a good retriever from a perfect one")
	}
	if baseline >= recall {
		t.Fatalf("unrelated queries score %.0f%%, which is not below the %.0f%% of the real ones", baseline*100, recall*100)
	}
}
