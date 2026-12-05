// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/channel"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestChannelRoutesRegisteredWithoutPush(t *testing.T) {
	db := testdb.Open(t)
	cfg := config.Default()
	mux := New(Deps{
		Store: core.NewTaskStore(db, nil),
		DB:    db,
		Cfg:   cfg,
		Token: "test-tok",
		Push:  nil, // Regression guard: channels MUST work when Web Push is disabled!
	})

	req := httptest.NewRequest(http.MethodGet, "/api/channels", nil)
	req.Header.Set("Authorization", "Bearer test-tok")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/channels with Push=nil returned %d (body=%s), want 200", rec.Code, rec.Body.String())
	}

	req2 := httptest.NewRequest(http.MethodPost, "/api/channels/qq/connect", bytes.NewBufferString(`{"token":"102001:qq_sec_123"}`))
	req2.Header.Set("Authorization", "Bearer test-tok")
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("POST /api/channels/qq/connect returned %d (body=%s), want 200", rec2.Code, rec2.Body.String())
	}
	if !cfg.Channels.QQ.Enabled || cfg.Channels.QQ.AppID != "102001" || cfg.Channels.QQ.AppSecret != "qq_sec_123" {
		t.Fatalf("QQ quick connect did not split AppID:AppSecret: %+v", cfg.Channels.QQ)
	}
}

func TestChannelPanelEndpoints(t *testing.T) {
	db := testdb.Open(t)
	cfg := config.Default()
	cfg.Channels.Enabled = true
	cfg.Channels.Feishu = config.FeishuConfig{Enabled: true, AppID: "cli_1", AppSecret: "sec_1"}

	h := &handler{db: db, cfg: cfg}

	req := httptest.NewRequest(http.MethodPost, "/api/channels/pair", bytes.NewBufferString(`{"platform":"feishu"}`))
	rec := httptest.NewRecorder()
	h.createChannelPairCode(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/channels/pair = %d: %s", rec.Code, rec.Body.String())
	}
	var pc channel.PairingCode
	if err := json.Unmarshal(rec.Body.Bytes(), &pc); err != nil || len(pc.Code) != 6 {
		t.Fatalf("unexpected pairing code response: %+v err=%v", pc, err)
	}

	store := channel.NewStore(db)
	b, err := store.ConsumePairingCode(context.Background(), pc.Code, "feishu", "ou_1", "oc_1", "Owner")
	if err != nil {
		t.Fatalf("ConsumePairingCode: %v", err)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/channels", nil)
	rec2 := httptest.NewRecorder()
	h.getChannels(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /api/channels = %d", rec2.Code)
	}
	var listRes struct {
		Enabled   bool              `json:"enabled"`
		Platforms []string          `json:"platforms"`
		Bindings  []channel.Binding `json:"bindings"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &listRes); err != nil {
		t.Fatalf("decode GET /api/channels: %v", err)
	}
	if !listRes.Enabled || len(listRes.Platforms) != 1 || len(listRes.Bindings) != 1 {
		t.Fatalf("unexpected channel status: %+v", listRes)
	}

	req3 := httptest.NewRequest(http.MethodDelete, "/api/channels/bindings/"+b.BindingID, nil)
	req3.SetPathValue("id", b.BindingID)
	rec3 := httptest.NewRecorder()
	h.revokeChannelBinding(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("DELETE binding = %d: %s", rec3.Code, rec3.Body.String())
	}
	after, _ := store.ListBindings(context.Background())
	if len(after) != 0 {
		t.Fatalf("expected 0 bindings after revoke, got %d", len(after))
	}
}
