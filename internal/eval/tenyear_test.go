// SPDX-License-Identifier: AGPL-3.0-or-later

package eval

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// tenYearQuery is one benchmark question and the document that answers it.
type tenYearQuery struct {
	kind   string
	query  string
	target string
}

// runTenYearRetrieval builds a ten-year synthetic history around one embedder
// and returns top-5 recall over the needles, the accuracy of the time-aware
// questions, and the same recall for queries that match nothing (the baseline
// a retriever that returns anything would score). The harness is embedder
// agnostic, so the real-endpoint benchmark and the deterministic self-check
// run the same corpus.
//
// The long-term documents are curated entries: under the 180-day event
// half-life a ten-year-old event is eligible but cannot outrank a recent one,
// so long-horizon recall is the curated tier's job. The event log is the
// recent episodic layer around them.
func runTenYearRetrieval(t *testing.T, emb memory.Embedder) (recall, temporal, baseline float64) {
	t.Helper()
	db := testdb.Open(t)
	st := memory.NewLongTermStore(db).WithEmbedder(emb)
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	start := now.AddDate(-10, 0, 0)

	entry := func(key, text string, at time.Time) string {
		t.Helper()
		e, err := st.UpsertEntry(ctx, memory.Entry{
			Subject: "world", AttrKey: key, Content: text, Status: memory.EntryStatusActive, ObservedAt: at.Unix(),
		})
		if err != nil {
			t.Fatalf("seed entry %s: %v", key, err)
		}
		return e.EntryID
	}
	event := func(text string, at time.Time) {
		t.Helper()
		ev, err := st.AppendEventWithOrigin(ctx, memory.EventInput{
			Kind: "work.observation", Scope: "user", Subject: "self",
			Origin: memory.OriginAgent, Session: memory.SessionInteractive,
			Payload: map[string]any{"text": text},
		})
		if err != nil {
			t.Fatalf("append event: %v", err)
		}
		shiftEvent(t, db, ev.EventID, at)
	}

	// The haystack: ten years of weekly notes, curated and episodic.
	topics := []string{
		"机器人竞赛报名材料整理", "分布式系统共识与租约设计", "减脂饮食与晚间散步", "开源项目发布门禁",
		"朋友聚餐与周末徒步", "论文阅读与消融实验", "香橙派低功耗部署", "桌面效率工具快捷键",
		"数据库索引与查询优化", "团队周会纪要整理", "家庭网络与内网穿透", "读书笔记与写作练习",
	}
	for week := 0; week < 520; week++ {
		day := start.AddDate(0, 0, week*7)
		note := fmt.Sprintf("%s 周报：推进%s，记录第 %d 周的进展。", day.Format("2006-01-02"), topics[week%len(topics)], week)
		entry(fmt.Sprintf("week.%03d", week), note, day)
		if week >= 500 {
			event(note, day)
		}
	}

	var needles []tenYearQuery
	// Near-synonyms: the wording shares no keyword with the document.
	for i, n := range [][2]string{
		{"The home server runs Debian on ARM64", "家里的服务器用什么操作系统"},
		{"部署窗口固定在周六凌晨三点", "什么时候发版上线"},
		{"咖啡机每两周清洗一次", "多久给咖啡机做一次清洁"},
		{"论文截稿日期是三月十五日", "论文哪天截止提交"},
		{"PostgreSQL connection pool size is 20", "数据库连接池设多大"},
		{"Backup snapshots are kept for 90 days", "备份保留多长时间"},
		{"OrangePi 3B 边缘节点用 5V 电源", "香橙派节点怎么供电"},
		{"Preferred editor is Neovim with LSP", "平时用哪个代码编辑器"},
	} {
		needles = append(needles, tenYearQuery{
			kind: "synonym", query: n[1],
			target: entry(fmt.Sprintf("needle.synonym.%d", i), n[0], now.AddDate(-1, 0, 0)),
		})
	}
	// Superseded values: both the old and the current note stay in the index;
	// the current one must be the one found.
	for i, n := range [][3]string{
		{"2017年常住北京海淀区", "2025年已定居上海浦东张江", "现在住在哪个城市"},
		{"2018年主力语言是 Python", "2024年主力语言换成 Go", "现在主力编程语言是什么"},
		{"2019年部署在 Heroku", "2025年部署在自己的香橙派集群", "现在部署在哪里"},
		{"2020年用 8GB 内存的笔记本", "2025年换成 32GB 内存的工作站", "现在用的电脑配置"},
		{"2017年数据库是 MySQL 5.7", "2024年数据库升级到 PostgreSQL 16", "现在数据库用哪个"},
		{"2018年备份脚本每天跑一次", "2025年备份改成每小时一次", "现在备份频率"},
		{"2019年团队周会在周一上午", "2025年团队周会改到周四下午", "现在周会什么时候开"},
		{"2020年日志保留 7 天", "2025年日志保留 90 天", "现在日志保留多久"},
	} {
		entry(fmt.Sprintf("needle.superseded.%d.old", i), n[0], now.AddDate(-9, 0, 0))
		needles = append(needles, tenYearQuery{
			kind: "superseded", query: n[2],
			target: entry(fmt.Sprintf("needle.superseded.%d.cur", i), n[1], now.AddDate(0, 0, -7)),
		})
	}
	// Cross-lingual pairs: the document and the question are in different languages.
	for i, n := range [][2]string{
		{"The conference paper was accepted at ICRA", "论文被哪个会议接收了"},
		{"机器人竞赛报名截止到五月一日", "When is the robot competition registration due"},
		{"The edge node overheats under sustained load", "边缘节点持续负载下会怎样"},
		{"周末徒步去了泰山", "Where did I hike last weekend"},
		{"The release was signed with a hardware key", "发布包用什么签名的"},
		{"香橙派通过内网穿透暴露 SSH", "How is the OrangePi reachable from outside"},
		{"The memory index uses SQLite FTS5", "记忆索引用了什么引擎"},
		{"减脂期间晚餐只吃鸡胸肉和西兰花", "What did I eat for dinner while cutting"},
	} {
		needles = append(needles, tenYearQuery{
			kind: "crosslingual", query: n[1],
			target: entry(fmt.Sprintf("needle.crosslingual.%d", i), n[0], now.AddDate(0, 0, -30)),
		})
	}

	// Time-aware questions: a specific year, answered by one note of that year.
	var timed []tenYearQuery
	// One "完成了" note per year: the question asks what was completed that
	// year, and the notes of other years share the wording but not the year.
	phrases := []string{"完成了交叉编译优化", "完成了单主脑租约方案", "完成了记忆整合器上线", "完成了竞赛报名材料整理",
		"完成了安装器重写", "完成了混合检索引入", "完成了多节点捕获", "完成了桌面壳发布", "完成了评测套件补齐", "完成了调度器重构"}
	for i, phrase := range phrases {
		year := 2016 + i
		id := entry(fmt.Sprintf("needle.temporal.%d", year), fmt.Sprintf("%d年%s", year, phrase), time.Date(year, 6, 1, 9, 0, 0, 0, time.UTC))
		timed = append(timed, tenYearQuery{kind: "temporal", query: fmt.Sprintf("%d年完成了什么", year), target: id})
	}
	for i, phrase := range []string{"the single-brain lease was introduced", "the hybrid retrieval engine landed",
		"the memory consolidator replaced the dreamer", "the installer gained a Windows task", "the tray app shipped as a dmg", "the eval suite was added"} {
		year := 2020 + i
		id := entry(fmt.Sprintf("needle.temporal.en.%d", year), fmt.Sprintf("In %d %s", year, phrase), time.Date(year, 9, 1, 9, 0, 0, 0, time.UTC))
		timed = append(timed, tenYearQuery{kind: "temporal", query: fmt.Sprintf("what happened in %d", year), target: id})
	}

	// Decay is on: this is the ranking a real ten-year history gets.
	inTop5 := func(q tenYearQuery) bool {
		hits, err := st.Search(ctx, memory.SearchOptions{Query: q.query, TopK: 5, Now: now})
		if err != nil {
			t.Fatalf("Search %q: %v", q.query, err)
		}
		for _, h := range hits {
			if h.DocID == q.target {
				return true
			}
		}
		return false
	}
	found := 0
	for _, q := range needles {
		if inTop5(q) {
			found++
		}
	}
	timedFound := 0
	for _, q := range timed {
		if inTop5(q) {
			timedFound++
		}
	}
	unrelated := []string{
		"量子计算中的拓扑不变量", "how do coral reefs recover from bleaching", "宋代海上丝绸之路的贸易路线",
		"the aerodynamics of migrating geese", "发酵面团的酸度变化", "how to tune a cello bridge",
		"火山灰对航空发动机的影响", "the history of the metronome", "热带雨林里的菌根网络", "怎样给自行车轮圈做动平衡",
	}
	wrong := 0
	for i, query := range unrelated {
		hits, err := st.Search(ctx, memory.SearchOptions{Query: query, TopK: 5, Now: now})
		if err != nil {
			t.Fatalf("Search %q: %v", query, err)
		}
		want := needles[i%len(needles)].target
		for _, h := range hits {
			if h.DocID == want {
				wrong++
			}
		}
	}
	return float64(found) / float64(len(needles)),
		float64(timedFound) / float64(len(timed)),
		float64(wrong) / float64(len(unrelated))
}

// TestTenYearHarnessWithDeterministicEmbedder runs the ten-year corpus with
// the deterministic embedder. It asserts nothing about semantic quality —
// that needs the endpoint — only that the harness itself is sound: the
// time-aware questions, which share the year with their answer, are found.
func TestTenYearHarnessWithDeterministicEmbedder(t *testing.T) {
	recall, temporal, baseline := runTenYearRetrieval(t, evalEmbedder{
		tag: evalEmbedTag, dims: 32, groups: nil,
	})
	t.Logf("deterministic embedder: recall %.0f%%, temporal %.0f%%, baseline %.0f%%", recall*100, temporal*100, baseline*100)
	if temporal < 0.85 {
		t.Fatalf("temporal accuracy = %.0f%%, want >= 85%% even without semantics", temporal*100)
	}
	if baseline > 0.2 {
		t.Fatalf("unrelated queries score %.0f%%, want at most 20%%", baseline*100)
	}
}
