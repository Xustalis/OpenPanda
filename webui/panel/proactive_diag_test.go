// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestProactiveReachNowDeliversTestTurn(t *testing.T) {
	db := testdb.Open(t)
	store := sessions.NewStore(t.TempDir())
	cfg := config.Default()
	cfg.Models = []config.ModelConfig{{Name: "solo", Model: "solo-model"}}
	h := New(Deps{DB: db, Sessions: store, Cfg: cfg, Token: "test-token"})

	oldNotify := notifyOSAsync
	notified := 0
	notifyOSAsync = func(_, _ string) { notified++ }
	defer func() { notifyOSAsync = oldNotify }()

	req := httptest.NewRequest(http.MethodPost, "/api/assistant/proactive/reach-now", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK        bool   `json:"ok"`
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || !out.OK || out.SessionID == "" {
		t.Fatalf("unexpected response: %s", rec.Body.String())
	}
	if notified != 1 {
		t.Fatalf("expected 1 OS notification, got %d", notified)
	}
	sess, err := store.Get(out.SessionID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if sess.UnreadCount != 1 || len(sess.Turns) != 1 {
		t.Fatalf("expected one unread proactive turn, got unread=%d turns=%d", sess.UnreadCount, len(sess.Turns))
	}
	if !strings.HasPrefix(sess.Turns[0].IdempotencyKey, "proactive:test:") {
		t.Fatalf("turn key = %q", sess.Turns[0].IdempotencyKey)
	}
}

func TestProactiveReachNowRespectsPause(t *testing.T) {
	db := testdb.Open(t)
	store := sessions.NewStore(t.TempDir())
	cfg := config.Default()
	h := New(Deps{DB: db, Sessions: store, Cfg: cfg, Token: "test-token"})
	if err := proactive.NewLoopStore(db).SetGlobalPaused(t.Context(), true); err != nil {
		t.Fatalf("pause: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/assistant/proactive/reach-now", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("paused reach-now status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestProactiveDiagnosticsEndpoint(t *testing.T) {
	db := testdb.Open(t)
	store := sessions.NewStore(t.TempDir())
	cfg := config.Default()
	cfg.Models = []config.ModelConfig{{Name: "solo", Model: "solo-model"}}
	cfg.Assistant.Autonomy.Tempo = config.TempoLight
	h := New(Deps{DB: db, Sessions: store, Cfg: cfg, Token: "test-token"})

	req := httptest.NewRequest(http.MethodGet, "/api/assistant/proactive/diagnostics", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK          bool           `json:"ok"`
		Diagnostics map[string]any `json:"diagnostics"`
		Delivery    map[string]any `json:"delivery"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || !out.OK {
		t.Fatalf("bad response: %s", rec.Body.String())
	}
	if out.Diagnostics["tempo"] != "light" {
		t.Fatalf("tempo = %v, want light", out.Diagnostics["tempo"])
	}
	if _, ok := out.Delivery["os_notify"]; !ok {
		t.Fatalf("delivery missing os_notify: %v", out.Delivery)
	}
}
