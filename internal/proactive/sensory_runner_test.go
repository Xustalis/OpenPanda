// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/intake"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/testdb"
	"github.com/Xustalis/OpenPanda/internal/work"
)

func TestAggregateSensorySignalsCombinesCrossSourceEvidence(t *testing.T) {
	now := time.Now().UTC()
	got := aggregateSensorySignals([]intake.SensorySignal{
		{ID: "cal-1", Source: "calendar_ics", URL: "https://example.org/project/1", Title: "Project deadline", Snippet: "Calendar says Friday", Hash: "a", ObservedAt: now},
		{ID: "mail-1", Source: "imap_readonly", URL: "https://example.org/project/1", Title: " project   deadline ", Snippet: "Mail says deliver by Friday", Hash: "b", Tainted: true, ObservedAt: now.Add(time.Minute)},
		{ID: "file-1", Source: "workspace_watch", Title: "different topic", Snippet: "separate evidence", Hash: "c"},
	})
	if len(got) != 2 {
		t.Fatalf("aggregated signals = %d, want 2", len(got))
	}
	if !strings.Contains(got[0].Snippet, "[source=calendar_ics]") || !strings.Contains(got[0].Snippet, "[source=imap_readonly]") {
		t.Fatalf("cross-source evidence was not retained: %+v", got[0])
	}
	if !got[0].Tainted {
		t.Fatal("aggregate must retain the taint of every source")
	}
}

func TestSeparateUnrelatedSensorySignals(t *testing.T) {
	got := aggregateSensorySignals([]intake.SensorySignal{
		{ID: "1", Title: "Weekly report", Source: "mail", Snippet: "A"},
		{ID: "2", Title: "Weekly report", Source: "mail", Snippet: "B"},
		{ID: "3", Title: "Weekly report", Source: "calendar", URL: "https://example.org/project/2"},
	})
	if len(got) != 3 {
		t.Fatalf("unrelated reports were merged: %+v", got)
	}
}

type stubSensoryCompleter struct{ calls int }

func (s *stubSensoryCompleter) Complete(_ context.Context, _, user string) (string, error) {
	s.calls++
	return "# 定制比赛冲刺方案\n1. 核心事实：已解析官方红头文件\n2. 行动清单：周五前完成报名表\n3. 线索来源：" + user[:40], nil
}

type stubSensoryBrowser struct{ fetched string }

func (b *stubSensoryBrowser) Name() string { return "ego" }
func (b *stubSensoryBrowser) Capabilities() work.BrowserCapabilities {
	return work.BrowserCapabilities{Name: "ego", TaskSpace: true}
}
func (b *stubSensoryBrowser) OpenTaskSpace(_ context.Context, opts work.TaskSpaceOptions) (work.TaskSpace, error) {
	return work.TaskSpace{ID: "sp-1", Driver: "ego", AllowedDomains: opts.AllowedDomains, ReadOnly: true}, nil
}
func (b *stubSensoryBrowser) NavigateAndSnapshot(_ context.Context, _, u string) (work.PageSnapshot, error) {
	b.fetched = u
	return work.PageSnapshot{URL: u, Title: "华东赛区红头文件官方页", Tree: "提交截止日期：2026-12-20"}, nil
}
func (b *stubSensoryBrowser) HandOff(_ context.Context, spaceID, reason string) (work.HandOffTicket, error) {
	return work.HandOffTicket{SpaceID: spaceID, Reason: reason}, nil
}
func (b *stubSensoryBrowser) CloseTaskSpace(_ context.Context, _ string) error { return nil }

func TestSensoryRunnerEndToEndBeyondXiaodouLoop(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	tmp := t.TempDir()
	watchDir := filepath.Join(tmp, "notes")
	specDir := filepath.Join(tmp, "speculative")
	calDir := filepath.Join(tmp, "calendars")
	_ = os.MkdirAll(watchDir, 0o700)
	_ = os.MkdirAll(calDir, 0o700)

	// 1. Seed a dormant long-horizon Campaign with opportunity patterns.
	camp, err := intent.NewStore(db).Create(ctx, intent.Intent{
		Kind:                intent.KindCampaign,
		Horizon:             "year",
		Title:               "2027全国机器人竞赛冲刺",
		NorthStarMD:         "拿到华东赛区红头文件并提前完成报名材料",
		DoneCriteria:        "提交完整技术方案与报名表",
		OpportunityPatterns: []string{"机器人竞赛", "红头文件"},
		Status:              intent.StatusDormant,
	})
	if err != nil {
		t.Fatalf("Create campaign: %v", err)
	}

	// 2. Drop a real local note referencing a URL AND a real local .ics calendar file.
	_ = os.WriteFile(filepath.Join(watchDir, "contest-update.md"),
		[]byte("# 华东赛区动态\n2027机器人竞赛红头文件已发布，见 https://contest.example.org/2027-notice 周五前提交报名表。"), 0o600)
	_ = os.WriteFile(filepath.Join(calDir, "work.ics"),
		[]byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:cal-1\r\nSUMMARY:赛区线上答疑会\r\nDTSTART:20261207T140000Z\r\nDTEND:20261207T150000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"), 0o600)

	// 3. Run SensoryRunner with LLM + BrowserDriver -> MUST fetch snapshot, call LLM, debit BucketWork, and create tailored PREP_DRAFT.md!
	comp := &stubSensoryCompleter{}
	brow := &stubSensoryBrowser{}
	runner := NewSensoryRunner(db, SensoryRunnerConfig{
		WatchDirs:        []string{watchDir},
		SpeculativeRoot:  specDir,
		CalendarDir:      calDir,
		ResolveCompleter: func() memory.PromptCompleter { return comp },
		Browser:          brow,
	})
	created, err := runner.RunOnce(ctx)
	if err != nil || created != 1 {
		t.Fatalf("RunOnce: created=%d err=%v", created, err)
	}
	if comp.calls != 1 || brow.fetched != "https://contest.example.org/2027-notice" {
		t.Fatalf("expected live browser fetch + LLM drafting, comp=%d fetched=%q", comp.calls, brow.fetched)
	}

	cards, err := NewLoopStore(db).ListPendingCards(ctx, 10)
	if err != nil || len(cards) != 1 {
		t.Fatalf("ListPendingCards: %+v err=%v", cards, err)
	}
	draftBytes, err := os.ReadFile(filepath.Join(cards[0].ArtifactPath, "PREP_DRAFT.md"))
	if err != nil || !strings.Contains(string(draftBytes), "定制比赛冲刺方案") {
		t.Fatalf("expected LLM-authored PREP_DRAFT.md, err=%v body=%q", err, string(draftBytes))
	}
	snapBytes, err := os.ReadFile(filepath.Join(cards[0].ArtifactPath, "SOURCE_SNAPSHOT.txt"))
	if err != nil || !strings.Contains(string(snapBytes), "提交截止日期：2026-12-20") {
		t.Fatalf("expected SOURCE_SNAPSHOT.txt from browser, err=%v body=%q", err, string(snapBytes))
	}
	for _, fname := range []string{"REPORT.docx", "PRINTABLE.html", "REPORT.md", "MANIFEST.json"} {
		if _, err := os.Stat(filepath.Join(cards[0].ArtifactPath, fname)); err != nil {
			t.Fatalf("expected real multi-format deliverable %s in speculative draft dir: %v", fname, err)
		}
	}

	// Verify BucketWork was debited.
	wSt, _ := NewBudgetManager(db).Status(ctx, BucketWork)
	if wSt.UsedTodayTokens == 0 {
		t.Fatal("expected BucketWork tokens debited after LLM speculative draft")
	}

	// Verify dormant campaign woke up to advancing, then NoveltyGate puts it back
	// to dormant after 2 consecutive zero-delta sweeps!
	items, _ := intent.NewStore(db).List(ctx, intent.StatusAdvancing, 10)
	if len(items) != 1 || items[0].ID != camp.ID {
		t.Fatalf("expected dormant campaign awakened to advancing, got %+v", items)
	}
	_, _ = runner.RunOnce(ctx) // idle sweep 1
	_, _ = runner.RunOnce(ctx) // idle sweep 2 -> NoveltyGate triggers dormancy!
	dormantList, _ := intent.NewStore(db).List(ctx, intent.StatusDormant, 10)
	if len(dormantList) != 1 || dormantList[0].ID != camp.ID {
		t.Fatalf("expected NoveltyGate to put stagnant campaign back to dormant after 2 idle sweeps, got %+v", dormantList)
	}

	// 4. Verify LoadLocalCalendarEvents feeds real events into BuildDailySchedule.
	calEvents := LoadLocalCalendarEvents(calDir)
	if len(calEvents) != 1 || calEvents[0].Summary != "赛区线上答疑会" {
		t.Fatalf("LoadLocalCalendarEvents: %+v", calEvents)
	}
	day := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	blocks := BuildDailySchedule(day, calEvents, DefaultEnergyRhythm(), []string{camp.Title})
	foundCal := false
	for _, b := range blocks {
		if b.Kind == "calendar" && b.Title == "赛区线上答疑会" {
			foundCal = true
		}
	}
	if !foundCal {
		t.Fatalf("expected real calendar block in daily schedule, got %+v", blocks)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSensoryRunnerPollsWebWatcherAndReadOnlyIMAP(t *testing.T) {
	db := testdb.Open(t)
	tmp := t.TempDir()
	specDir := filepath.Join(tmp, "speculative")
	ctx := context.Background()

	// Seed two active intents: one for web release notices, one for IMAP emails.
	itStore := intent.NewStore(db)
	if _, err := itStore.Create(ctx, intent.Intent{
		Kind:                intent.KindCampaign,
		Horizon:             "quarter",
		Title:               "关注 Go 1.27 安全发布",
		OpportunityPatterns: []string{"Go 1.27", "安全补丁"},
		Status:              intent.StatusActive,
	}); err != nil {
		t.Fatalf("create web intent: %v", err)
	}
	if _, err := itStore.Create(ctx, intent.Intent{
		Kind:                intent.KindCampaign,
		Horizon:             "month",
		Title:               "华东赛区组委会通知跟进",
		OpportunityPatterns: []string{"组委会", "复赛名单"},
		Status:              intent.StatusActive,
	}); err != nil {
		t.Fatalf("create imap intent: %v", err)
	}

	t.Setenv("TEST_IMAP_PASS", "app-password-only-in-env")
	mockHTTP := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("<html><body><h1>Go 1.27 安全补丁已发布</h1><p>请及时升级。</p></body></html>")),
				Header:     make(http.Header),
			}, nil
		}),
	}
	imapCalled := false
	runner := NewSensoryRunner(db, SensoryRunnerConfig{
		SpeculativeRoot: specDir,
		WatchURLs:       []WatchURLTarget{{URL: "https://go.dev/doc/devel/release", Label: "Go Releases"}},
		WebClient:       mockHTTP,
		IMAPAccounts:    []IMAPTarget{{Addr: "imap.example.com:993", Username: "owner@example.com", PasswordEnv: "TEST_IMAP_PASS"}},
		IMAPFetcher: func(_ context.Context, addr, user, pass string, max int) ([]intake.SensorySignal, error) {
			imapCalled = true
			if pass != "app-password-only-in-env" {
				t.Errorf("unexpected imap password: %q", pass)
			}
			return []intake.SensorySignal{{
				ID:         "mail-imap-1",
				Source:     "imap_readonly",
				Title:      "组委会复赛名单公示",
				Snippet:    "From: committee@contest.org | Subject: 组委会复赛名单公示",
				Hash:       "imap-hash-0001",
				Tainted:    true,
				ObservedAt: time.Now(),
			}}, nil
		},
	})

	created, err := runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !imapCalled {
		t.Fatalf("expected IMAPFetcher to be invoked")
	}
	if created != 2 {
		t.Fatalf("expected 2 proactive cards (1 WebWatcher + 1 read-only IMAP), got %d", created)
	}
	// Second sweep with unchanged content must produce 0 new cards (0-token dedup!).
	created2, err := runner.RunOnce(ctx)
	if err != nil || created2 != 0 {
		t.Fatalf("expected 0 duplicate cards on unchanged second sweep, got %d err=%v", created2, err)
	}
}

func TestSensoryRunnerDeliverablePackDynamicWatchPavingAndNarrative(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	tmp := t.TempDir()
	watchDir := filepath.Join(tmp, "notes")
	specDir := filepath.Join(tmp, "speculative")
	vaultDir := filepath.Join(tmp, "vault")
	_ = os.MkdirAll(watchDir, 0o700)
	vault := memory.NewVault(vaultDir)

	// 1. Seed a fact so living narrative has meaningful content to auto-refresh.
	lt := memory.NewLongTermStore(db)
	if _, err := lt.UpsertFact(ctx, memory.LongTermFact{
		Scope:          "personal",
		AttrKey:        "identity.role",
		Content:        "用户是一名长期深耕端侧智能体与机器人的全栈工程师",
		ProvenanceTier: "user_stated",
	}); err != nil {
		t.Fatalf("UpsertFact: %v", err)
	}

	// 2. Seed a Campaign that will be 10 days stale under the simulated clock.
	camp, err := intent.NewStore(db).Create(ctx, intent.Intent{
		Kind:          intent.KindCampaign,
		Horizon:       "year",
		Title:         "开源机械臂固件v2重构",
		NorthStarMD:   "完成零抖动实时控制闭环并开源发布",
		DoneCriteria:  "通过 1000 次连续抓取稳定性测试",
		KeyBottleneck: "PID 参数自动标定脚本尚未收尾",
		Status:        intent.StatusActive,
	})
	if err != nil {
		t.Fatalf("Create campaign: %v", err)
	}

	// 3. Drop an unmatched note to trigger emergent discovery + suggested_watch_url.
	_ = os.WriteFile(filepath.Join(watchDir, "new-idea.md"),
		[]byte("# 新想法\n计划报名 2026 国际纪录片影展，官网 https://oshw.example.org/cfp 正在征稿。"), 0o600)

	// Stub LLM: returns emergent JSON for ThoughtFrame and normal prose for paving/narrative.
	comp := stubThoughtFunc(func(sys, user string) string {
		if strings.Contains(sys, "Thought Frame") {
			return `{"action":"discover_concern","title":"2026国际开源硬件峰会投稿","horizon":"quarter","north_star":"提交演讲议题并通过评审","opportunity_patterns":["开源硬件峰会","征稿"],"suggested_watch_url":"https://oshw.example.org/cfp","confidence":0.91}`
		}
		if strings.Contains(sys, "path-paver") {
			return "# 15分钟破冰一步\n今天先给 PID 标定脚本补上一组固定随机种子的回放基准。"
		}
		return "用户是一名长期深耕端侧智能体与机器人的全栈工程师，目前正推进开源机械臂固件重构。"
	})

	baseTime := time.Now().Add(10 * 24 * time.Hour)
	runner := NewSensoryRunner(db, SensoryRunnerConfig{
		WatchDirs:        []string{watchDir},
		SpeculativeRoot:  specDir,
		Vault:            vault,
		ResolveCompleter: func() memory.PromptCompleter { return comp },
	})
	runner.now = func() time.Time { return baseTime }

	// SSRF guard checks on AddWatchURL.
	if runner.AddWatchURL("http://insecure.example.org", "bad") {
		t.Fatal("expected non-HTTPS watch URL rejected")
	}
	if runner.AddWatchURL("https://127.0.0.1/admin", "loopback") || runner.AddWatchURL("https://localhost/secret", "localhost") {
		t.Fatal("expected loopback/localhost watch URL rejected")
	}

	created, err := runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if created < 2 {
		t.Fatalf("expected >= 2 cards (emergent discovery + stagnant campaign pave), got %d", created)
	}

	// Verify suggested_watch_url from an untrusted signal is NOT auto-registered.
	watches := runner.ActiveWatchURLs()
	for _, w := range watches {
		if w.URL == "https://oshw.example.org/cfp" {
			t.Fatalf("untrusted suggested_watch_url must not be auto-registered, got %+v", watches)
		}
	}

	// Verify stagnant campaign pave card + real .docx deliverable pack on disk.
	cards, err := NewLoopStore(db).ListPendingCards(ctx, 10)
	if err != nil {
		t.Fatalf("ListPendingCards: %v", err)
	}
	var paveCard *ProactiveCard
	for i := range cards {
		if cards[i].Kind == "campaign_pave" && strings.Contains(cards[i].WhyJSON, camp.ID) {
			paveCard = &cards[i]
			break
		}
	}
	if paveCard == nil {
		t.Fatalf("expected campaign_pave card for stagnant campaign %s, got %+v", camp.ID, cards)
	}
	for _, fname := range []string{"PAVE_NEXT_STEP.md", "REPORT.docx", "PRINTABLE.html", "MANIFEST.json"} {
		if _, err := os.Stat(filepath.Join(paveCard.ArtifactPath, fname)); err != nil {
			t.Fatalf("expected deliverable file %s in %s: %v", fname, paveCard.ArtifactPath, err)
		}
	}

	// Verify background living narrative MEMORY.md was auto-refreshed.
	nar, err := vault.ReadNarrative()
	if err != nil || !strings.Contains(nar.Content, "机器人") || nar.UserEdited {
		t.Fatalf("expected auto-refreshed MEMORY.md narrative, err=%v nar=%+v", err, nar)
	}

	// Verify hand-edited MEMORY.md is strictly protected from background overwrite.
	if _, err := vault.WriteNarrativeCAS(nar.SHA256, "这是我亲手写的个人记忆，背景任务不得覆盖。", nar.SourceHash, "user", true); err != nil {
		t.Fatalf("WriteNarrativeCAS user edit: %v", err)
	}
	// Advance clock by 25h so periodic maintenance runs again; user prose must remain intact,
	// and stagnant campaign cooldown (14d) must prevent duplicate pave cards!
	runner.now = func() time.Time { return baseTime.Add(25 * time.Hour) }
	createdAgain, err := runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce second day: %v", err)
	}
	if createdAgain != 0 {
		t.Fatalf("expected 0 duplicate pave cards under 14-day cooldown, got %d", createdAgain)
	}
	narAfter, err := vault.ReadNarrative()
	if err != nil || !strings.Contains(narAfter.Content, "亲手写的个人记忆") || !narAfter.UserEdited {
		t.Fatalf("user-edited MEMORY.md was overwritten: %+v", narAfter)
	}
}

type stubThoughtFunc func(sys, user string) string

func (f stubThoughtFunc) Complete(_ context.Context, sys, user string) (string, error) {
	return f(sys, user), nil
}

func TestSensoryRunnerCrossProcessLeaseAndPrimaryGate(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	tmp := t.TempDir()
	watchDir := filepath.Join(tmp, "notes")
	specDir := filepath.Join(tmp, "speculative")
	_ = os.MkdirAll(watchDir, 0o700)

	if _, err := intent.NewStore(db).Create(ctx, intent.Intent{
		Kind:                intent.KindCampaign,
		Horizon:             "quarter",
		Title:               "测试跨进程租约",
		OpportunityPatterns: []string{"租约信号"},
		Status:              intent.StatusActive,
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(watchDir, "sig.md"), []byte("收到一条新的租约信号更新"), 0o600)

	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	// Non-primary replica must skip sweeps completely.
	replica := NewSensoryRunner(db, SensoryRunnerConfig{
		WatchDirs:        []string{watchDir},
		SpeculativeRoot:  specDir,
		Primary:          func() bool { return false },
		MinSweepInterval: 90 * time.Second,
	})
	replica.now = func() time.Time { return now }
	if created, err := replica.RunOnce(ctx); err != nil || created != 0 {
		t.Fatalf("replica should skip sweep: created=%d err=%v", created, err)
	}

	// Primary daemon runner runs once and holds the cooldown lease in partner_jobs.
	daemon := NewSensoryRunner(db, SensoryRunnerConfig{
		WatchDirs:        []string{watchDir},
		SpeculativeRoot:  specDir,
		Primary:          func() bool { return true },
		MinSweepInterval: 90 * time.Second,
	})
	daemon.now = func() time.Time { return now }
	if created, err := daemon.RunOnce(ctx); err != nil || created != 1 {
		t.Fatalf("daemon first sweep: created=%d err=%v", created, err)
	}

	// Sibling web runner sharing the same DB within MinSweepInterval must skip
	// rather than duplicate cards or model calls.
	web := NewSensoryRunner(db, SensoryRunnerConfig{
		WatchDirs:        []string{watchDir},
		SpeculativeRoot:  specDir,
		Primary:          func() bool { return true },
		MinSweepInterval: 90 * time.Second,
	})
	web.now = func() time.Time { return now.Add(30 * time.Second) }
	if created, err := web.RunOnce(ctx); err != nil || created != 0 {
		t.Fatalf("sibling web runner should be leased out within MinSweepInterval: created=%d err=%v", created, err)
	}

	// After MinSweepInterval elapses, the lease expires and a new sweep can run.
	_ = os.WriteFile(filepath.Join(watchDir, "sig2.md"), []byte("收到第二条租约信号更新"), 0o600)
	web.now = func() time.Time { return now.Add(95 * time.Second) }
	if created, err := web.RunOnce(ctx); err != nil || created < 1 {
		t.Fatalf("expected sweep after cooldown expires: created=%d err=%v", created, err)
	}
}

func TestTempoGateIsOffFailsClosedOnNil(t *testing.T) {
	if !tempoGateIsOff(nil) {
		t.Fatal("tempoGateIsOff(nil) must fail closed (return true)")
	}
}

func TestMergedDraftRechecksEverySource(t *testing.T) {
	ctx := t.Context()
	db := testdb.Open(t)
	r := NewSensoryRunner(db, SensoryRunnerConfig{})
	loop := NewLoopStore(db)
	policy := security.NewEgressPolicy(db, nil)
	signals := []intake.SensorySignal{
		{Source: "calendar_ics", Title: "Team report", URL: "https://example.org/report", Snippet: "meeting"},
		{Source: "imap_readonly", Title: "Team report", URL: "https://example.org/report", Snippet: "private mail"},
	}
	merged := r.aggregateAllowed(ctx, signals)
	if len(merged) != 1 || !signalAllowed(ctx, loop, merged[0]) {
		t.Fatal("expected an allowed combined signal")
	}
	if err := policy.SetTier(ctx, "imap_readonly", security.TierLocalOnly); err != nil {
		t.Fatal(err)
	}
	if signalAllowed(ctx, loop, merged[0]) {
		t.Fatal("changed source policy still allowed a merged draft")
	}
	separate := r.aggregateAllowed(ctx, signals)
	if len(separate) != 2 || strings.Contains(separate[0].Snippet, "private mail") {
		t.Fatal("local mail leaked into calendar evidence")
	}
}

func TestMissingSignalHashAndRestart(t *testing.T) {
	ctx, db := t.Context(), testdb.Open(t)
	if _, err := intent.NewStore(db).Create(ctx, intent.Intent{
		Kind: intent.KindCampaign, Horizon: "quarter", Title: "Orbit review", OpportunityPatterns: []string{"orbit"}, Status: intent.StatusActive,
	}); err != nil {
		t.Fatal(err)
	}
	sig := intake.SensorySignal{ID: "one", Source: "workspace_watch", Title: "orbit update", Snippet: "orbit review"}
	cfg := SensoryRunnerConfig{SpeculativeRoot: t.TempDir(), ExtraSource: func(_ context.Context, now time.Time) []intake.SensorySignal {
		sig.ObservedAt = now
		return []intake.SensorySignal{sig}
	}}
	for i, want := range []int{1, 0, 1} {
		if i == 2 {
			sig.DueAt = time.Now().Add(time.Hour).Unix()
		}
		if n, err := NewSensoryRunner(db, cfg).RunOnce(ctx); err != nil || n != want {
			t.Fatalf("sweep %d: created=%d want=%d err=%v", i, n, want, err)
		}
	}
}
