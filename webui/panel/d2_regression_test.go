// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestChannelMutateConcurrentSafeAndLocalized(t *testing.T) {
	db := testdb.Open(t)
	cfg := config.Default()
	cfg.UI.Locale = "en"
	h := &handler{db: db, cfg: cfg, cfgMu: &sync.RWMutex{}}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = h.mutateChannels(func(ch *config.ChannelsConfig) {
			ch.Enabled = true
			ch.Weixin = config.WeixinConfig{Enabled: true, BotToken: "wx-tok", BotID: "wx-1"}
		})
	}()
	go func() {
		defer wg.Done()
		_ = h.mutateChannels(func(ch *config.ChannelsConfig) {
			ch.Enabled = true
			ch.Feishu = config.FeishuConfig{Enabled: true, AppID: "fs-1", AppSecret: "fs-sec"}
		})
	}()
	wg.Wait()

	h.readCfg(func(c *config.Config) {
		if !c.Channels.Weixin.Enabled || !c.Channels.Feishu.Enabled {
			t.Fatalf("concurrent mutateChannels lost an update: weixin=%v feishu=%v",
				c.Channels.Weixin.Enabled, c.Channels.Feishu.Enabled)
		}
	})

	req := httptest.NewRequest(http.MethodPost, "/api/channels/qq/connect", bytes.NewBufferString(`{"token":"badformat"}`))
	rec := httptest.NewRecorder()
	h.connectQQQuick(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "AppID:AppSecret") || strings.Contains(rec.Body.String(), "请按") {
		t.Fatalf("en connectQQQuick = %d %s", rec.Code, rec.Body.String())
	}

	cfg.UI.Locale = "zh-CN"
	reqZh := httptest.NewRequest(http.MethodPost, "/api/channels/qq/connect", bytes.NewBufferString(`{"token":"badformat"}`))
	recZh := httptest.NewRecorder()
	h.connectQQQuick(recZh, reqZh)
	if recZh.Code != http.StatusBadRequest || !strings.Contains(recZh.Body.String(), "请按") {
		t.Fatalf("zh-CN connectQQQuick = %d %s", recZh.Code, recZh.Body.String())
	}

	cfg.UI.Locale = ""
	reqJa := httptest.NewRequest(http.MethodPost, "/api/channels/qq/connect", bytes.NewBufferString(`{"token":"badformat"}`))
	reqJa.Header.Set("Accept-Language", "ja-JP,ja;q=0.9")
	recJa := httptest.NewRecorder()
	h.connectQQQuick(recJa, reqJa)
	if recJa.Code != http.StatusBadRequest || !strings.Contains(recJa.Body.String(), "貼り付けて") {
		t.Fatalf("ja Accept-Language connectQQQuick = %d %s", recJa.Code, recJa.Body.String())
	}
}

type trackingBody struct {
	io.Reader
	readCalls int
	closed    bool
}

func (b *trackingBody) Read(p []byte) (int, error) {
	b.readCalls++
	return b.Reader.Read(p)
}

func (b *trackingBody) Close() error {
	b.closed = true
	return nil
}

func TestPanelOversizedBrainBodyNotConsumedAndTrimOriginScheme(t *testing.T) {
	if got := trimOriginScheme("https://127.0.0.1:9443"); got != "127.0.0.1:9443" {
		t.Fatalf("trimOriginScheme(https) = %q", got)
	}
	if got := trimOriginScheme("http://127.0.0.1:8080"); got != "127.0.0.1:8080" {
		t.Fatalf("trimOriginScheme(http) = %q", got)
	}
	if !visibleTraceTypes[core.EvUserMsg] || !visibleTraceTypes[core.EvUserMsgConsumed] {
		t.Fatalf("visibleTraceTypes missing core user message constants")
	}

	mw := authMiddlewareWithBrain("valid-tok", func() string { return "shared-secret" }, core.NewBrainHTTPAuthVerifier(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	tb := &trackingBody{Reader: bytes.NewReader([]byte("x"))}
	req := httptest.NewRequest(http.MethodPost, "/api/assistant/brain/sync", tb)
	req.ContentLength = maxAPIBodyBytes + 10
	req.Header.Set(core.BrainAuthHeader, "deadbeef")
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if tb.readCalls != 0 || tb.closed {
		t.Fatalf("oversized brain request body was mutated: readCalls=%d closed=%v", tb.readCalls, tb.closed)
	}
}

func TestAssistantResolveCardSkipsSyntheticDecisionWeightsAndMemoryRoot(t *testing.T) {
	db := testdb.Open(t)
	memDir := filepath.Join(t.TempDir(), "custom-memory")
	cfg := config.Default()
	cfg.Storage.MemoryPath = memDir
	h := &handler{db: db, cfg: cfg, cfgMu: &sync.RWMutex{}}

	if got := h.memoryRoot(); got != memDir {
		t.Fatalf("memoryRoot() = %q, want %q", got, memDir)
	}
	loop := proactive.NewLoopStore(db)
	if _, err := loop.CreateCard(context.Background(), proactive.ProactiveCard{
		CardID:  "card-no-synth",
		Kind:    "prep",
		Title:   "Prep meeting",
		Summary: "Review notes",
	}); err != nil {
		t.Fatalf("CreateCard: %v", err)
	}
	var before int
	if err := db.QueryRow(`SELECT COALESCE(SUM(samples), 0) FROM decision_weights`).Scan(&before); err != nil {
		t.Fatalf("count decision_weights before: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/assistant/cards/card-no-synth/accept", nil)
	req.SetPathValue("id", "card-no-synth")
	rec := httptest.NewRecorder()
	h.assistantResolveCard("accepted")(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve card = %d %s", rec.Code, rec.Body.String())
	}
	var after int
	if err := db.QueryRow(`SELECT COALESCE(SUM(samples), 0) FROM decision_weights`).Scan(&after); err != nil {
		t.Fatalf("count decision_weights after: %v", err)
	}
	if after != before {
		t.Fatalf("decision_weights samples changed on card accept: before=%d after=%d", before, after)
	}
}

func TestIsConfinedUnderNonExistentAndSymlink(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if !isConfinedUnder(filepath.Join(root, "future", "draft.md"), root) {
		t.Fatalf("expected non-existent child under root to be confined")
	}
	if isConfinedUnder(filepath.Join(root, "..", "outside", "draft.md"), root) {
		t.Fatalf("expected traversal path to be rejected")
	}
	if isConfinedUnder(filepath.Join(root, "x"), filepath.Join(base, "missing-root")) {
		t.Fatalf("expected missing root to fail closed")
	}
	link := filepath.Join(root, "escape-link")
	if err := os.Symlink(outside, link); err == nil {
		if isConfinedUnder(filepath.Join(link, "newfile.md"), root) {
			t.Fatalf("expected non-existent path through escaping symlink to be rejected")
		}
	}
}

func TestMemoryGraphAndGetMemoryProjectCuratedEntriesExcludingPrivate(t *testing.T) {
	db := testdb.Open(t)
	cfg := config.Default()
	cfg.Storage.MemoryPath = t.TempDir()
	cfg.Storage.ProjectsPath = t.TempDir()
	h := &handler{db: db, cfg: cfg, cfgMu: &sync.RWMutex{}}
	lt := memory.NewLongTermStore(db)
	ctx := context.Background()

	seed := []memory.Entry{
		{Subject: "user", Category: "preference", AttrKey: "tea", Content: "Prefers oolong tea", Visibility: memory.VisibilityPersonalCircle, ProjectKeys: []string{"alpha"}},
		{Subject: "self", Category: "belief", AttrKey: "style", Content: "Keep answers concise", Visibility: memory.VisibilityPersonalCircle, ProjectKeys: []string{"alpha"}},
		{Subject: "world", Category: "fact", AttrKey: "city", Content: "Office is in Zurich", Visibility: memory.VisibilityShared},
		{Subject: "project:alpha", Category: "project", AttrKey: "lang", Content: "Alpha uses Go 1.24", Visibility: memory.VisibilityShared},
		{Subject: "user", Category: "secret", AttrKey: "diary", Content: "Private health note", Visibility: memory.VisibilityPrivate},
	}
	for _, e := range seed {
		if _, err := lt.UpsertEntry(ctx, e); err != nil {
			t.Fatalf("UpsertEntry(%s): %v", e.AttrKey, err)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/memory/graph?co=1", nil)
	rec := httptest.NewRecorder()
	h.getMemoryGraph(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/memory/graph = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "Private health note") {
		t.Fatalf("private entry leaked into memory graph: %s", body)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	ids := graphNodeIDs(t, out)
	for _, want := range []string{"core:user", "core:self", "core:world", "project:alpha"} {
		if !ids[want] {
			t.Errorf("missing graph surface node %q (got %+v)", want, ids)
		}
	}
	var hasRef, hasCo bool
	for _, raw := range out["edges"].([]any) {
		e := raw.(map[string]any)
		if e["kind"] == "reference" && e["to"] == "project:alpha" {
			hasRef = true
		}
		if e["kind"] == "co" {
			hasCo = true
		}
	}
	if !hasRef {
		t.Errorf("expected reference edge to project:alpha, got edges=%v", out["edges"])
	}
	if !hasCo {
		t.Errorf("expected co edge for shared project cluster under ?co=1, got edges=%v", out["edges"])
	}
	etag1 := rec.Header().Get("ETag")
	if _, err := lt.UpsertEntry(ctx, memory.Entry{Subject: "world", Category: "fact", AttrKey: "tz", Content: "Timezone CET", Visibility: memory.VisibilityShared}); err != nil {
		t.Fatal(err)
	}
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/api/memory/graph?co=1", nil)
	req2.Header.Set("If-None-Match", etag1)
	h.getMemoryGraph(rec2, req2)
	if rec2.Code != http.StatusOK || rec2.Header().Get("ETag") == etag1 {
		t.Fatalf("expected updated graph and ETag after curated entry insert, got status=%d etag1=%q etag2=%q", rec2.Code, etag1, rec2.Header().Get("ETag"))
	}

	memRec := httptest.NewRecorder()
	h.getMemory(memRec, httptest.NewRequest(http.MethodGet, "/api/memory", nil))
	if memRec.Code != http.StatusOK {
		t.Fatalf("GET /api/memory = %d %s", memRec.Code, memRec.Body.String())
	}
	if strings.Contains(memRec.Body.String(), "Private health note") {
		t.Fatalf("private entry leaked into /api/memory")
	}
	if !strings.Contains(memRec.Body.String(), "Prefers oolong tea") {
		t.Fatalf("curated entry missing from /api/memory: %s", memRec.Body.String())
	}
}

func TestPeerCircleMarksSelfAndLocalizesStatus(t *testing.T) {
	db := testdb.Open(t)
	cfg := config.Default()
	cfg.UI.Locale = "en"
	h := &handler{db: db, cfg: cfg, cfgMu: &sync.RWMutex{}}

	rec := httptest.NewRecorder()
	h.assistantGetPeerCircle(rec, httptest.NewRequest(http.MethodGet, "/api/assistant/peers/circle", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Peers []peerCardView `json:"peers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Peers) == 0 || !resp.Peers[0].IsSelf {
		t.Fatalf("expected local peer with is_self=true, got %+v", resp.Peers)
	}
	if resp.Peers[0].StatusLine != i18n.T(i18n.English, "partner.status.localOnline") {
		t.Fatalf("status_line = %q, want localized en", resp.Peers[0].StatusLine)
	}
}

func TestStatusEventOfAndLiteNoticeLocalized(t *testing.T) {
	evExec := statusEventOf(askengine.Progress{Kind: askengine.ProgressExec, Name: "codex", Model: "gpt-5", Round: 2, Budget: 4})
	if evExec["kind"] != "exec" || evExec["name"] != "codex" || evExec["model"] != "gpt-5" || evExec["round"] != 2 || evExec["budget"] != 4 {
		t.Fatalf("unexpected exec event: %+v", evExec)
	}
	evUsage := statusEventOf(askengine.Progress{Kind: askengine.ProgressUsage, InputTokens: 12, OutputTokens: 34, Estimated: true})
	if evUsage["input_tokens"] != int64(12) || evUsage["output_tokens"] != int64(34) || evUsage["estimated"] != true {
		t.Fatalf("unexpected usage event: %+v", evUsage)
	}
	evRetry := statusEventOf(askengine.Progress{Kind: askengine.ProgressRetry, Name: "m", Attempt: 2, MaxAttempt: 5, Delay: 2 * time.Second, Status: 429, Reason: "rate_limit"})
	if evRetry["attempt"] != 2 || evRetry["max"] != 5 || evRetry["delay_ms"] != int64(2000) || evRetry["http_status"] != 429 || evRetry["reason"] != "rate_limit" {
		t.Fatalf("unexpected retry event: %+v", evRetry)
	}
	if got := parseAcceptLanguage("ja-JP,ja;q=0.9,en;q=0.8"); got != i18n.Japanese {
		t.Fatalf("parseAcceptLanguage = %q, want ja", got)
	}
	enHTML := renderLiteNoticeHTML(i18n.English)
	zhHTML := renderLiteNoticeHTML(i18n.ChineseSimp)
	if !strings.Contains(enHTML, "lite build") || strings.Contains(enHTML, "精简版") {
		t.Fatalf("unexpected en lite notice: %s", enHTML)
	}
	if !strings.Contains(zhHTML, "精简版") {
		t.Fatalf("unexpected zh lite notice: %s", zhHTML)
	}
}
