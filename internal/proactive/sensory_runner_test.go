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
	"github.com/Xustalis/OpenPanda/internal/testdb"
	"github.com/Xustalis/OpenPanda/internal/work"
)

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
