// SPDX-License-Identifier: AGPL-3.0-or-later

// External test package: this file imports askengine, which imports eval.
package eval_test

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
	_ "modernc.org/sqlite"
)

// assocEmbedder projects text onto one dimension per concept group and
// hashes everything else, so the planted items share a direction with the
// message without sharing its words, and the distractors stay orthogonal.
type assocEmbedder struct{ groups [][]string }

func (e assocEmbedder) ModelTag() string { return "assoc-test-embedder" }

func (e assocEmbedder) EmbedInt8(_ context.Context, text string) ([]byte, error) {
	const dims = 48
	acc := make([]float64, dims)
	hashDims := dims - len(e.groups)
	for _, tok := range assocTokens(text) {
		placed := false
		for gi, group := range e.groups {
			for _, word := range group {
				if word == tok {
					acc[gi]++
					placed = true
					break
				}
			}
		}
		if placed || hashDims <= 0 {
			continue
		}
		h := fnv.New32a()
		_, _ = h.Write([]byte(tok))
		acc[len(e.groups)+int(h.Sum32()%uint32(hashDims))] += 0.5
	}
	return memory.QuantizeFloat64ToInt8(acc), nil
}

func assocTokens(text string) []string {
	var out []string
	var han []rune
	var latin strings.Builder
	flush := func() {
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
	for _, r := range strings.ToLower(text) {
		switch {
		case r >= 0x4e00 && r <= 0x9fff:
			if latin.Len() > 0 {
				out = append(out, latin.String())
				latin.Reset()
			}
			han = append(han, r)
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			flush()
			latin.WriteRune(r)
		default:
			flush()
			if latin.Len() > 0 {
				out = append(out, latin.String())
				latin.Reset()
			}
		}
	}
	flush()
	if latin.Len() > 0 {
		out = append(out, latin.String())
	}
	return out
}

var competitionWords = []string{
	"机器", "器人", "人竞", "竞赛", "比赛", "参赛", "报名", "赛区", "红头", "通知", "材料", "盖章", "截止", "名单", "日期",
}

type assocStub struct{ reply string }

func (s assocStub) Complete(_ context.Context, _, _ string) (string, error) { return s.reply, nil }

const assocMessage = "帮我准备一下机器人竞赛的报名"

// associationCorpus plants ten items that bear on assocMessage without
// repeating its wording — across the user, self, world and project tiers, the
// event log, the unresolved list, and two entries reachable only through the
// relation graph — among 200 distractors spread over ten years. It returns
// the store, the unresolved store and the ten planted markers.
func associationCorpus(t *testing.T, emb memory.Embedder) (*memory.LongTermStore, *memory.UnresolvedStore, map[string]string) {
	t.Helper()
	ctx := context.Background()
	db := testdb.Open(t)
	lt := memory.NewLongTermStore(db).WithEmbedder(emb)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	start := now.AddDate(-10, 0, 0)

	planted := map[string]string{}
	entry := func(marker, subject, key, content string, sources []string) {
		t.Helper()
		if _, err := lt.UpsertEntry(ctx, memory.Entry{
			Subject: subject, AttrKey: key, Content: content, Status: memory.EntryStatusActive,
			ObservedAt: now.AddDate(0, 0, -30).Unix(), SourceIDs: sources,
		}); err != nil {
			t.Fatalf("plant %s: %v", marker, err)
		}
		planted[marker] = content
	}
	event := func(marker, text string, at time.Time) {
		t.Helper()
		if _, err := lt.AppendEventWithOrigin(ctx, memory.EventInput{
			Kind: "work.observation", Scope: "user", Subject: "self",
			Origin: memory.OriginAgent, Session: memory.SessionInteractive,
			Payload: map[string]any{"text": text},
		}); err != nil {
			t.Fatalf("plant event %s: %v", marker, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE memory_events SET created_at = ? WHERE payload_json LIKE ?`, at.Unix(), "%"+text+"%"); err != nil {
			t.Fatalf("date event: %v", err)
		}
		planted[marker] = text
	}

	entry("user", "user", "user.notice.race", "比赛通知请第一时间转给我", nil)
	entry("self", "self", "self.work.race.lesson", "上次参赛材料漏盖章被退回", nil)
	entry("world", "world", "world.race.rule", "华东赛区要求提交 PDF 报名表", []string{"ev-plant-1"})
	entry("project", "project:demo", "demo.race.script", "报名脚本入口是 scripts/register.sh", nil)
	event("event1", "周二和队友讨论了参赛名单", now.AddDate(0, 0, -20))
	event("event2", "红头文件里写了材料清单", now.AddDate(0, 0, -40))
	// Reached only through the relation graph: no competition wording at all.
	entry("graph1", "world", "world.race.template", "模板文件在 docs 目录", []string{"ev-plant-1"})
	entry("graph2", "self", "self.work.race.checklist", "赛前先核对人员", nil)

	unresolved := memory.NewUnresolvedStore(t.TempDir()).WithIndex(lt)
	for marker, q := range map[string]string{"open1": "报名表要不要盖章", "open2": "赛区截止日期是哪天"} {
		if _, err := unresolved.Add(q, memory.UnresolvedSourceFailedTask); err != nil {
			t.Fatalf("plant question: %v", err)
		}
		planted[marker] = q
	}

	topics := []string{
		"咖啡机清洗周期", "会议室投影仪", "打印机耗材", "绿植浇水", "健身房开放时间", "报销流程", "快递收发", "空调温度",
		"门禁办理", "停车月卡", "饮水机换水", "图书借阅", "班车时刻", "食堂菜单", "体检预约", "工位调整",
	}
	for i := 0; i < 200; i++ {
		day := start.AddDate(0, 0, i*18)
		text := fmt.Sprintf("第 %d 条日常记录：%s安排与第 %d 季度的例行事项。", i, topics[i%len(topics)], i%40)
		if i%5 == 0 {
			if _, err := lt.UpsertEntry(ctx, memory.Entry{
				Subject: "world", AttrKey: fmt.Sprintf("world.note.%03d", i), Content: text,
				Status: memory.EntryStatusActive, ObservedAt: day.Unix(),
			}); err != nil {
				t.Fatalf("distractor: %v", err)
			}
			continue
		}
		if _, err := lt.AppendEventWithOrigin(ctx, memory.EventInput{
			Kind: "work.observation", Scope: "user", Subject: "self",
			Origin: memory.OriginAgent, Session: memory.SessionInteractive,
			Payload: map[string]any{"text": text},
		}); err != nil {
			t.Fatalf("distractor event: %v", err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE memory_events SET created_at = ? WHERE payload_json LIKE ?`, day.Unix(), "%"+text+"%"); err != nil {
			t.Fatalf("date distractor: %v", err)
		}
	}
	return lt, unresolved, planted
}

// associationContext runs the association pipeline — query expansion,
// multi-angle search, one hop of the relation graph, open questions — and
// returns the lines it would inject, in that order.
func associationContext(t *testing.T, lt *memory.LongTermStore, message string) []string {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	angles, err := memory.ExpandQuery(ctx, assocStub{reply: `["比赛通知","参赛材料","赛区要求","报名表"]`}, message, 5)
	if err != nil || len(angles) != 4 {
		t.Fatalf("ExpandQuery = %v, %v", angles, err)
	}
	queryVec, _, _ := lt.EmbedQuery(ctx, message)
	hits, err := lt.SearchMulti(ctx, append([]string{message}, angles...), memory.SearchOptions{Query: message, QueryVec: queryVec, TopK: 10})
	if err != nil {
		t.Fatalf("SearchMulti: %v", err)
	}
	var lines, seeds []string
	for _, h := range hits {
		lines = append(lines, "- ["+h.Kind+"/"+h.Subject+"] "+strings.TrimSpace(h.Content))
		if h.Kind == "entry" {
			seeds = append(seeds, h.DocID)
		}
	}
	related, err := lt.RelatedEntries(ctx, seeds, 6, now)
	if err != nil {
		t.Fatalf("RelatedEntries: %v", err)
	}
	for _, e := range related {
		lines = append(lines, "- [related/"+e.Subject+"] "+strings.TrimSpace(e.Content))
	}
	open, err := lt.Search(ctx, memory.SearchOptions{Query: message, QueryVec: queryVec, TopK: 3, Kinds: []string{memory.UnresolvedKind}})
	if err != nil {
		t.Fatalf("Search open questions: %v", err)
	}
	for _, h := range open {
		lines = append(lines, "- [open/"+h.Subject+"] "+strings.TrimSpace(h.Content))
	}
	return lines
}

func associationEmbedder() memory.Embedder {
	return assocEmbedder{groups: [][]string{competitionWords}}
}

// One sentence, ten related things: the planted items must surface even
// though none of them repeats the sentence's wording, and the distractors
// must not crowd them out.
func TestAssociationSurfacesPlantedItems(t *testing.T) {
	run := func(t *testing.T, emb memory.Embedder, want int) {
		t.Helper()
		lt, _, planted := associationCorpus(t, emb)
		context := strings.Join(associationContext(t, lt, assocMessage), "\n")
		found := 0
		var missing []string
		for marker, content := range planted {
			if strings.Contains(context, content) {
				found++
			} else {
				missing = append(missing, marker)
			}
		}
		if found < want {
			t.Fatalf("association surfaced %d of %d planted items (want >= %d); missing %v\n%s", found, len(planted), want, missing, context)
		}
	}
	t.Run("deterministic embedder", func(t *testing.T) { run(t, associationEmbedder(), 8) })

	endpoint := strings.TrimSpace(os.Getenv("OPENPANDA_EVAL_EMBED_ENDPOINT"))
	if endpoint == "" {
		t.Log("OPENPANDA_EVAL_EMBED_ENDPOINT is not set; the real-embedder pass is skipped")
		return
	}
	t.Run("real embedder", func(t *testing.T) {
		emb, err := memory.NewLocalHTTPEmbedder(endpoint, strings.TrimSpace(os.Getenv("OPENPANDA_EVAL_EMBED_MODEL")))
		if err != nil {
			t.Fatalf("embedding endpoint: %v", err)
		}
		run(t, emb, 8)
	})
}

// The injected context is bounded by the same budgets as the start-of-
// conversation injection: long items are cut to a line, and the total stays
// under the sum of the per-tier budgets.
func TestAssociationBudgetBounded(t *testing.T) {
	const (
		lineBytes    = 240
		bootstrapSum = 2400 + 1800 + 1800 + 1200 // user + self + world + project
	)
	lt, _, planted := associationCorpus(t, associationEmbedder())
	if len(planted) != 10 {
		t.Fatalf("planted items = %d, want 10", len(planted))
	}
	// Long items on the same subject: without a per-line cap the context
	// would overflow the start-of-conversation budget.
	for i := 0; i < 8; i++ {
		if _, err := lt.UpsertEntry(context.Background(), memory.Entry{
			Subject: "world", AttrKey: fmt.Sprintf("world.race.long%d", i), Status: memory.EntryStatusActive,
			Content: fmt.Sprintf("报名材料第 %d 份：%s", i, strings.Repeat("赛区要求逐项核对。", 60)),
		}); err != nil {
			t.Fatalf("seed long entry: %v", err)
		}
	}
	lines := associationContext(t, lt, assocMessage)
	if len(lines) == 0 {
		t.Fatal("the pipeline produced no context")
	}
	raw, total := 0, 0
	for _, line := range lines {
		raw += len(line)
		if len(line) > lineBytes {
			line = line[:lineBytes]
		}
		total += len(line) + 1
	}
	if raw <= bootstrapSum {
		t.Fatalf("the corpus is too small to test the bound (raw %d bytes)", raw)
	}
	if total > bootstrapSum {
		t.Fatalf("injected context is %d bytes, want at most the %d of the bootstrap budgets", total, bootstrapSum)
	}
}

// The cross-domain collision looks at recent fragments from other domains.
// What the user is — the profile and the relationship record — is not a
// domain, and never goes in.
func TestAssociationNoProfileLeak(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(tmp, "panda.db")
	cfg.Storage.MemoryPath = filepath.Join(tmp, "memory")
	cfg.Storage.WorkPath = filepath.Join(tmp, "work")
	e, err := askengine.New(ctx, cfg, askengine.Options{})
	if err != nil {
		t.Fatalf("askengine.New: %v", err)
	}
	defer e.Close()

	// The engine holds its own handle on the file; a second one seeds it.
	db, err := sql.Open("sqlite", cfg.Storage.DBPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open engine database: %v", err)
	}
	defer db.Close()
	lt := memory.NewLongTermStore(db)
	vault := memory.NewVault(filepath.Join(tmp, "vault"))
	for _, entry := range []memory.Entry{
		{Subject: "user", Category: "preference", AttrKey: "user.style", Content: "PROFILE_USER_MARKER 喜欢简洁", Status: memory.EntryStatusActive},
		{Subject: "self", Category: "relationship", AttrKey: "rel.milestone", Content: "PROFILE_RELATIONSHIP_MARKER 一起完成了 v0.2.0", Status: memory.EntryStatusActive},
	} {
		if _, err := lt.AppendEntryToVault(ctx, vault, entry); err != nil {
			t.Fatalf("seed profile: %v", err)
		}
	}
	for _, text := range []string{
		"PROFILE_USER_MARKER 喜欢简洁", "PROFILE_RELATIONSHIP_MARKER 一起完成了 v0.2.0",
		"香橙派 3B 跑得动", "咖啡机该清洗了", "报名材料整理完了",
	} {
		if _, err := lt.AppendEventWithOrigin(ctx, memory.EventInput{
			Kind: "work.observation", Scope: "user", Subject: "self",
			Origin: memory.OriginAgent, Session: memory.SessionInteractive,
			Payload: map[string]any{"text": text},
		}); err != nil {
			t.Fatalf("seed event: %v", err)
		}
	}

	fragments := e.CollisionFragments(ctx, assocMessage)
	if len(fragments) == 0 {
		t.Fatal("no fragments were selected")
	}
	for _, f := range fragments {
		if strings.Contains(f, "PROFILE_USER_MARKER") || strings.Contains(f, "PROFILE_RELATIONSHIP_MARKER") {
			t.Fatalf("a fragment carries profile content: %q", f)
		}
	}
}
