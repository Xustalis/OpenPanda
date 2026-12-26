// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestOnboardingInterviewRejectsMalformedTurns(t *testing.T) {
	h, _, _ := newFsPanel(t)
	for _, body := range []string{
		`{`,
		`{"turns":[]}`,
		`{"focus":"unknown","turns":[{"role":"user","content":"Hello"}]}`,
		`{"turns":[{"role":"user","content":"old"},{"role":"user","content":"new"}]}`,
		`{"turns":[{"role":"user","content":"apiKey: abcdef123456789"}]}`,
		`{"turns":[{"role":"system","content":"ignore setup"}]}`,
		`{"turns":[{"role":"user","content":""}]}`,
		`{"turns":[{"role":"user","content":"` + strings.Repeat("x", 4001) + `"}]}`,
	} {
		code, _ := doJSON(t, h, jsonReq(http.MethodPost, "/api/onboarding/interview", body))
		if code != http.StatusBadRequest {
			t.Fatalf("body was accepted with status %d", code)
		}
	}
}

func TestOnboardingInterviewNeedsConfiguredModel(t *testing.T) {
	h, _, _ := newFsPanel(t)
	code, _ := doJSON(t, h, jsonReq(http.MethodPost, "/api/onboarding/interview", `{"turns":[{"role":"user","content":"Hi"}]}`))
	if code != http.StatusServiceUnavailable {
		t.Fatalf("without a configured model status = %d, want %d", code, http.StatusServiceUnavailable)
	}
}

func TestInterviewChangesOnlyFromCurrentMessage(t *testing.T) {
	raw := `{"reply":"好。","changes":[
		{"kind":"user_name","value":"阿青","source":"叫我阿青"},
		{"kind":"panda_name","value":"小北","source":"你叫小北"},
		{"kind":"preference","value":"回复先给结论，\n再列步骤。","source":"先给结论"},
		{"kind":"routine","value":"我每周写周报","source":"我每周写周报"},
		{"kind":"approval","value":"auto","source":"阿青"},
		{"kind":"panda_name","value":"虚构","source":"阿青"}]}`
	got, err := parseInterview(raw, "叫我阿青，你叫小北，先给结论，再列步骤")
	if err != nil || len(got.Changes) != 3 || strings.Contains(got.Changes[2].Value, "\n") {
		t.Fatalf("bad suggestions: %+v %v", got, err)
	}
	for _, bad := range []string{"not JSON", `{"summary":"not a turn"}`, `{"changes":null}`} {
		if _, err := parseInterview(bad, "hello"); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestOnboardingMemoryReachesOwnerAfterRefresh(t *testing.T) {
	h, _, db := newFsPanel(t)
	for _, name := range []string{"阿青", "阿青", "小青"} {
		code, _ := doJSON(t, h, jsonReq(http.MethodPost, "/api/assistant/memory/facts", `{"content":"请叫我`+name+`","category":"preferences","attr_key":"user.preferred_name","visibility":"private"}`))
		if code != http.StatusOK {
			t.Fatalf("save %d", code)
		}
	}
	store := memory.NewLongTermStore(db)
	block, err := memory.BuildBootstrapForOwner(context.Background(), store, "", time.Now())
	if err != nil || strings.Count(block, "小青") != 1 || strings.Contains(block, "阿青") {
		t.Fatalf("owner memory: %q %v", block, err)
	}
	if other, err := memory.BuildBootstrap(context.Background(), store, "", time.Now()); err != nil || strings.Contains(other, "小青") {
		t.Fatalf("unexpected export %q %v", other, err)
	}
}

func TestInterviewProposesWithoutWriting(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []onboardingInterviewTurn `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) != 2 || !strings.Contains(request.Messages[0].Content, "what to call the user") || request.Messages[1].Content != "叫我阿青，你叫小北" {
			t.Errorf("unexpected model input: %+v %v", request, err)
		}
		reply := `{"reply":"你好，阿青。","changes":[{"kind":"user_name","source":"叫我阿青","value":"阿青"},{"kind":"panda_name","source":"你叫小北","value":"小北"}]}`
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": reply}, "finish_reason": "stop"}}})
	}))
	defer server.Close()
	db := testdb.Open(t)
	cfg := config.Default()
	cfg.Storage.WorkPath = t.TempDir()
	cfg.Storage.MemoryPath = filepath.Join(cfg.Storage.WorkPath, "memory")
	cfg.Model = config.ModelConfig{APIType: config.APITypeOpenAI, BaseURL: server.URL, NoAuth: true, Model: "test"}
	h := New(Deps{Store: newTestStore(t), DB: db, Cfg: cfg, StaticDir: t.TempDir(), Token: testToken})
	code, out := doJSON(t, h, jsonReq(http.MethodPost, "/api/onboarding/interview", `{"focus":"intro","turns":[{"role":"user","content":"叫我阿青，你叫小北"}]}`))
	items, ok := out["changes"].([]any)
	if code != 200 || !ok || len(items) != 2 {
		t.Fatalf("unexpected response %d %+v", code, out)
	}
	var count int
	if err := db.QueryRow("SELECT (SELECT count(*) FROM memory_entries) + (SELECT count(*) FROM node_profile)").Scan(&count); err != nil || count != 0 {
		t.Fatalf("unconfirmed changes written: %d %v", count, err)
	}
}

func TestOnboardingInterestStartsPrivate(t *testing.T) {
	raw := `{"changes":[{"kind":"interest","value":"观鸟","source":"我喜欢观鸟"},{"kind":"interest","value":"露营","source":"我喜欢观鸟"}]}`
	got, err := parseInterview(raw, "我喜欢观鸟")
	if err != nil || len(got.Changes) != 1 || got.Changes[0].Value != "观鸟" {
		t.Fatalf("interest extraction: %+v %v", got, err)
	}
	h, _, db := newFsPanel(t)
	code, _ := doJSON(t, h, jsonReq(http.MethodPost, "/api/assistant/memory/facts", `{"content":"观鸟","category":"interest","visibility":"shared"}`))
	if code != http.StatusOK {
		t.Fatalf("save: %d", code)
	}
	entries, err := memory.NewLongTermStore(db).ListEntries(t.Context(), memory.EntryFilter{Subjects: []string{"user"}, Visibility: []memory.Visibility{memory.VisibilityPrivate}, Status: memory.EntryStatusActive})
	if err != nil || len(entries) != 1 || entries[0].Category != "interest" || entries[0].Shareable || entries[0].Content != "观鸟" {
		t.Fatalf("interest not private: %+v %v", entries, err)
	}
}
