// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

func TestProactiveDiagnosticsRunnerHeartbeat(t *testing.T) {
	db := testdb.Open(t)
	store := sessions.NewStore(t.TempDir())
	cfg := config.Default()
	cfg.Models = []config.ModelConfig{{Name: "solo", Model: "solo-model"}}
	h := New(Deps{DB: db, Sessions: store, Cfg: cfg, Token: "test-token"})

	getActive := func() bool {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/assistant/proactive/diagnostics", nil)
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Delivery map[string]any `json:"delivery"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		active, _ := out.Delivery["runner_active"].(bool)
		return active
	}

	if getActive() {
		t.Fatal("no brain_lease row must report runner_active=false")
	}
	fresh := time.Now().Unix()
	if _, err := db.Exec(`INSERT INTO brain_lease(lease_id, owner_node, epoch, failover_mode, last_heartbeat_at, last_sync_seq, updated_at) VALUES('primary','self',1,'manual',?,0,?)`, fresh, fresh); err != nil {
		t.Fatalf("insert brain_lease: %v", err)
	}
	if !getActive() {
		t.Fatal("fresh brain_lease heartbeat must report runner_active=true")
	}
	stale := time.Now().Add(-20 * time.Minute).Unix()
	if _, err := db.Exec(`UPDATE brain_lease SET last_heartbeat_at=? WHERE lease_id='primary'`, stale); err != nil {
		t.Fatalf("update brain_lease: %v", err)
	}
	if getActive() {
		t.Fatal("stale brain_lease heartbeat must report runner_active=false")
	}
}
