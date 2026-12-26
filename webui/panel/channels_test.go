// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestChannelPairRejectsConsoleDeviceAndUnknownPlatforms(t *testing.T) {
	db := newTestDB(t)
	h := &handler{db: db}
	for _, plat := range []string{"console-device", "unknown", "CONSOLE-DEVICE"} {
		req := httptest.NewRequest(http.MethodPost, "/api/channels/pair", strings.NewReader(`{"platform":"`+plat+`"}`))
		rec := httptest.NewRecorder()
		h.createChannelPairCode(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("platform %q got %d, want 400 (body %s)", plat, rec.Code, rec.Body.String())
		}
	}
	for _, plat := range []string{"", "feishu", "telegram", "weixin", "wecom", "qq", "dingtalk"} {
		req := httptest.NewRequest(http.MethodPost, "/api/channels/pair", strings.NewReader(`{"platform":"`+plat+`"}`))
		rec := httptest.NewRecorder()
		h.createChannelPairCode(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("valid platform %q got %d, want 200 (body %s)", plat, rec.Code, rec.Body.String())
		}
	}
}

func TestPanelChannelSinkUsesCanonicalTaskFSM(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	ts := core.NewTaskStore(db, nil)
	h := &handler{db: db, store: ts}
	sink := &panelChannelSink{h: h}

	mkTask := func(state string, disp core.ApprovalDisposition) string {
		tk, err := ts.Create(ctx, "", "", "do work", "node-a", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE tasks SET state=?, approval_disposition=?, session_id=? WHERE task_id=?`, state, string(disp), "sess-im", tk.TaskID); err != nil {
			t.Fatal(err)
		}
		return tk.TaskID
	}

	// Approve accept_work -> done (not queued).
	tAccept := mkTask(core.StateReview, core.ApprovalAcceptWork)
	if _, err := sink.ResolveApproval(ctx, tAccept, "approve", ""); err != nil {
		t.Fatalf("approve accept_work: %v", err)
	}
	if got, _ := ts.Get(ctx, tAccept); got.State != core.StateDone {
		t.Fatalf("approved accept_work state=%q, want %q", got.State, core.StateDone)
	}

	// Reject -> failed (not bogus 'rejected').
	tReject := mkTask(core.StateReview, core.ApprovalResumeExecution)
	if _, err := sink.ResolveApproval(ctx, tReject, "reject", ""); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if got, _ := ts.Get(ctx, tReject); got.State != core.StateFailed {
		t.Fatalf("rejected state=%q, want %q", got.State, core.StateFailed)
	}

	// needs_changed_input must be refused.
	tBad := mkTask(core.StateReview, core.ApprovalNeedsChangedInput)
	if _, err := sink.ResolveApproval(ctx, tBad, "approve", ""); err == nil {
		t.Fatal("expected error approving ApprovalNeedsChangedInput")
	}

	// CancelSession transitions active tasks to StateCancelled (double l).
	tQueued := mkTask(core.StateQueued, "")
	tRunning := mkTask(core.StateRunning, "")
	if _, err := sink.CancelSession(ctx, "sess-im"); err != nil {
		t.Fatalf("CancelSession: %v", err)
	}
	for _, id := range []string{tQueued, tRunning} {
		if got, _ := ts.Get(ctx, id); got.State != core.StateCancelled {
			t.Fatalf("cancelled task %s state=%q, want %q", id, got.State, core.StateCancelled)
		}
	}
}
