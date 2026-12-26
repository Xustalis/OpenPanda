// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/testdb"
	"github.com/Xustalis/OpenPanda/internal/trust"
)

func TestSessionPartnerSeedsIcebreakerOnceWhenModelConfigured(t *testing.T) {
	db := testdb.Open(t)
	store := sessions.NewStore(t.TempDir())
	cfg := config.Default()
	cfg.Model.Model = "gpt-5.4"

	h := &handler{
		db:       db,
		sessions: store,
		cfg:      cfg,
	}

	req := httptest.NewRequest(http.MethodPost, "/api/sessions/partner", nil)
	rec := httptest.NewRecorder()
	h.sessionPartner(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var sess sessions.Session
	if err := json.Unmarshal(rec.Body.Bytes(), &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if sess.Kind != sessions.SessionKindPrimaryPartner {
		t.Fatalf("want kind=primary_partner, got %q", sess.Kind)
	}
	if len(sess.Turns) != 1 || sess.UnreadCount != 1 || sess.InitiatedBy != "panda" {
		t.Fatalf("expected 1 proactive icebreaker turn with unread=1, got turns=%d unread=%d initiated=%q", len(sess.Turns), sess.UnreadCount, sess.InitiatedBy)
	}
	if sess.Turns[0].IdempotencyKey != "partner:icebreaker" || !strings.Contains(sess.Turns[0].Text, "Panda") {
		t.Fatalf("unexpected icebreaker turn: %+v", sess.Turns[0])
	}

	// Second call must remain idempotent (no duplicate icebreaker).
	rec2 := httptest.NewRecorder()
	h.sessionPartner(rec2, httptest.NewRequest(http.MethodPost, "/api/sessions/partner", nil))
	var sess2 sessions.Session
	_ = json.Unmarshal(rec2.Body.Bytes(), &sess2)
	if len(sess2.Turns) != 1 || sess2.UnreadCount != 1 {
		t.Fatalf("second call duplicated icebreaker: turns=%d unread=%d", len(sess2.Turns), sess2.UnreadCount)
	}
}

func TestSessionPartnerStaysQuietWithoutConfiguredModel(t *testing.T) {
	db := testdb.Open(t)
	store := sessions.NewStore(t.TempDir())
	cfg := config.Default()
	cfg.Model.Model = ""
	cfg.Models = nil

	h := &handler{
		db:       db,
		sessions: store,
		cfg:      cfg,
	}

	rec := httptest.NewRecorder()
	h.sessionPartner(rec, httptest.NewRequest(http.MethodPost, "/api/sessions/partner", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var sess sessions.Session
	_ = json.Unmarshal(rec.Body.Bytes(), &sess)
	if len(sess.Turns) != 0 || sess.UnreadCount != 0 {
		t.Fatalf("expected quiet 0-turn partner session without model, got turns=%d unread=%d", len(sess.Turns), sess.UnreadCount)
	}
}

func TestPeerCircleNoteRejectsPrivateAndPersistsShared(t *testing.T) {
	db := testdb.Open(t)
	cfg := config.Default()
	h := &handler{db: db, cfg: cfg}

	// 1) Hard privacy lock: visibility=private must be rejected with 400.
	badReq := httptest.NewRequest(http.MethodPost, "/api/assistant/peers/note", strings.NewReader(`{"summary":"私密健康记录","visibility":"private"}`))
	badRec := httptest.NewRecorder()
	h.assistantSendPeerNote(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for private peer note, got %d body=%s", badRec.Code, badRec.Body.String())
	}

	h.onPeerNoteSend = func(_ context.Context, _ bus.PeerNote, target string) (int, error) {
		if target != "win-1" {
			t.Fatalf("unexpected recipient %q", target)
		}
		return 1, nil
	}
	noTarget := httptest.NewRecorder()
	h.assistantSendPeerNote(noTarget, httptest.NewRequest(http.MethodPost, "/api/assistant/peers/note", strings.NewReader(`{"summary":"no broadcast"}`)))
	if noTarget.Code != http.StatusBadRequest {
		t.Fatal("missing target must fail closed")
	}
	// 2) Normal shared note succeeds and appears in GET /api/assistant/peers/circle.
	okReq := httptest.NewRequest(http.MethodPost, "/api/assistant/peers/note", strings.NewReader(`{"summary":"周六去济南参加比赛，提醒带充电器","importance":3,"to_peer_id":"win-1"}`))
	okRec := httptest.NewRecorder()
	h.assistantSendPeerNote(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for shared peer note, got %d body=%s", okRec.Code, okRec.Body.String())
	}

	circleRec := httptest.NewRecorder()
	h.assistantGetPeerCircle(circleRec, httptest.NewRequest(http.MethodGet, "/api/assistant/peers/circle", nil))
	if circleRec.Code != http.StatusOK || !strings.Contains(circleRec.Body.String(), "周六去济南参加比赛") {
		t.Fatalf("expected peer note in circle response, status=%d body=%s", circleRec.Code, circleRec.Body.String())
	}
}

func TestPeerCircleCreateGroupCreatesPersistentPeerGroupSession(t *testing.T) {
	db := testdb.Open(t)
	store := sessions.NewStore(t.TempDir())
	cfg := config.Default()
	h := &handler{db: db, sessions: store, cfg: cfg}
	if _, err := db.Exec(`INSERT INTO employee_cache(id,name,trust,last_seen) VALUES('peer-a','阿白',?,1),('peer-b','阿林',?,1)`, string(trust.Mesh), string(trust.Mesh)); err != nil {
		t.Fatal(err)
	}
	var targets []string
	h.onPeerGroupSend = func(_ context.Context, event bus.PeerGroupEvent, target string) (int, error) {
		if event.Kind != bus.PeerGroupKindCreate || event.GroupID == "" || len(event.Members) != 3 {
			t.Fatalf("unexpected create event: %+v", event)
		}
		targets = append(targets, target)
		return 1, nil
	}

	req := httptest.NewRequest(http.MethodPost, "/api/assistant/peers/group", strings.NewReader(`{"title":"三机协同群"}`))
	rec := httptest.NewRecorder()
	h.assistantCreatePeerGroup(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK           bool             `json:"ok"`
		GroupID      string           `json:"group_id"`
		Session      sessions.Session `json:"session"`
		SentPeers    []string         `json:"sent_peers"`
		PendingPeers []string         `json:"pending_peers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode group response: %v", err)
	}
	if !resp.OK || resp.GroupID == "" || resp.Session.PeerGroupID != resp.GroupID || resp.Session.Kind != sessions.SessionKindPeerGroup || resp.Session.Title != "三机协同群" {
		t.Fatalf("unexpected group session: %+v", resp.Session)
	}
	if len(resp.SentPeers) != 2 || len(resp.PendingPeers) != 0 || len(targets) != 2 {
		t.Fatalf("group create was not fanned out: sent=%v pending=%v targets=%v", resp.SentPeers, resp.PendingPeers, targets)
	}
	if len(resp.Session.Turns) != 1 || !strings.Contains(resp.Session.Turns[0].Text, "Peer group ready") {
		t.Fatalf("expected opening roster turn, got %+v", resp.Session.Turns)
	}
}

func TestPeerGroupMessagesPersistAndReachEveryMember(t *testing.T) {
	db := testdb.Open(t)
	store := sessions.NewStore(t.TempDir())
	cfg := config.Default()
	h := &handler{db: db, sessions: store, cfg: cfg}
	if _, err := db.Exec(`INSERT INTO employee_cache(id,name,trust,last_seen) VALUES('peer-a','阿白',?,1),('peer-b','阿林',?,1)`, string(trust.Mesh), string(trust.Mesh)); err != nil {
		t.Fatal(err)
	}
	h.onPeerGroupSend = func(context.Context, bus.PeerGroupEvent, string) (int, error) { return 1, nil }
	create := httptest.NewRecorder()
	h.assistantCreatePeerGroup(create, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"title":"备赛群"}`)))
	if create.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", create.Code, create.Body.String())
	}
	var created struct {
		GroupID string `json:"group_id"`
	}
	if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	var delivered []bus.PeerGroupEvent
	h.onPeerGroupSend = func(_ context.Context, event bus.PeerGroupEvent, _ string) (int, error) {
		delivered = append(delivered, event)
		return 1, nil
	}
	message := httptest.NewRecorder()
	h.assistantSendPeerGroupMessage(message, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"group_id":"`+created.GroupID+`","text":"周六 07:40 出发"}`)))
	if message.Code != http.StatusOK {
		t.Fatalf("message status=%d body=%s", message.Code, message.Body.String())
	}
	if len(delivered) != 2 || delivered[0].Kind != bus.PeerGroupKindMessage || delivered[0].Text != "周六 07:40 出发" {
		t.Fatalf("message fan-out: %+v", delivered)
	}

	circle := httptest.NewRecorder()
	h.assistantGetPeerCircle(circle, httptest.NewRequest(http.MethodGet, "/", nil))
	if circle.Code != http.StatusOK || !strings.Contains(circle.Body.String(), `"groups"`) || !strings.Contains(circle.Body.String(), "周六 07:40 出发") {
		t.Fatalf("circle status=%d body=%s", circle.Code, circle.Body.String())
	}
}

func TestSessionPartnerTempoOffZeroLLMCalls(t *testing.T) {
	db := testdb.Open(t)
	store := sessions.NewStore(t.TempDir())
	cfg := config.Default()
	// Even with a model + API key + local base_url configured, tempo=off MUST
	// make zero background/auto-open LLM calls (Redline #1).
	cfg.Model.Model = "gpt-5.4"
	cfg.Model.APIKey = "sk-test-should-never-be-called"
	cfg.Model.BaseURL = "http://127.0.0.1:1/should-never-dial"
	cfg.Assistant.Autonomy.Tempo = config.TempoOff

	h := &handler{
		db:       db,
		sessions: store,
		cfg:      cfg,
	}

	rec := httptest.NewRecorder()
	h.sessionPartner(rec, httptest.NewRequest(http.MethodPost, "/api/sessions/partner", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var cnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM egress_ledger`).Scan(&cnt); err == nil && cnt != 0 {
		t.Fatalf("expected 0 egress_ledger rows when tempo=off, got %d", cnt)
	}
	var used int64
	_ = db.QueryRow(`SELECT COALESCE(SUM(used_today_tokens), 0) FROM budget_buckets`).Scan(&used)
	if used != 0 {
		t.Fatalf("expected 0 tokens spent in budget_buckets when tempo=off, got %d", used)
	}
}

type stubPanelImageRecognizer struct {
	lines string
}

func (s stubPanelImageRecognizer) RecognizeSchedule(_ context.Context, _ []byte) (string, error) {
	return s.lines, nil
}

func TestJournalAuditEditDeleteAndPersuadeAndImageScheduleEndpoints(t *testing.T) {
	db := testdb.Open(t)
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(dir, "openpanda.db")
	store := sessions.NewStore(filepath.Join(dir, "sessions"))

	h := &handler{
		db:              db,
		sessions:        store,
		cfg:             cfg,
		imageRecognizer: stubPanelImageRecognizer{lines: "10:00 晨间同步\n16:30 代码走查"},
	}

	// 1) Journal audit panel edit + read + delete.
	putReq := httptest.NewRequest(http.MethodPut, "/api/assistant/journal", strings.NewReader(`{"granularity":"daily","period_key":"2026-12-13","content":"今日修正：已删除偏见观察"}`))
	putRec := httptest.NewRecorder()
	h.assistantUpdateJournal(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("update journal status=%d body=%s", putRec.Code, putRec.Body.String())
	}

	getRec := httptest.NewRecorder()
	h.assistantGetJournal(getRec, httptest.NewRequest(http.MethodGet, "/api/assistant/journal", nil))
	if !strings.Contains(getRec.Body.String(), "今日修正：已删除偏见观察") {
		t.Fatalf("expected updated journal entry, got %s", getRec.Body.String())
	}

	delRec := httptest.NewRecorder()
	h.assistantDeleteJournal(delRec, httptest.NewRequest(http.MethodDelete, "/api/assistant/journal?granularity=daily&period_key=2026-12-13", nil))
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete journal status=%d body=%s", delRec.Code, delRec.Body.String())
	}
	getRec2 := httptest.NewRecorder()
	h.assistantGetJournal(getRec2, httptest.NewRequest(http.MethodGet, "/api/assistant/journal", nil))
	if strings.Contains(getRec2.Body.String(), "今日修正：已删除偏见观察") {
		t.Fatalf("deleted journal entry still returned: %s", getRec2.Body.String())
	}

	// 2) Screenshot image schedule parsing.
	b64 := base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4e, 0x47})
	imgRec := httptest.NewRecorder()
	h.assistantParseCalendarImage(imgRec, httptest.NewRequest(http.MethodPost, "/api/assistant/calendar/parse-image", strings.NewReader(`{"image_base64":"`+b64+`"}`)))
	if imgRec.Code != http.StatusOK || !strings.Contains(imgRec.Body.String(), "晨间同步") {
		t.Fatalf("parse-image failed: status=%d body=%s", imgRec.Code, imgRec.Body.String())
	}

	// 3) Consent-first persuasion API over a private memory entry.
	lt := memory.NewLongTermStore(db)
	priv, err := lt.UpsertEntry(context.Background(), memory.Entry{
		Subject:    "user",
		Category:   "project",
		AttrKey:    "priv_1",
		Content:    "内部账单金额 ¥9800 元，联系 bob@example.com 联调",
		Visibility: memory.VisibilityPrivate,
	})
	if err != nil {
		t.Fatalf("seed private entry: %v", err)
	}
	propRec := httptest.NewRecorder()
	h.assistantPersuadePropose(propRec, httptest.NewRequest(http.MethodPost, "/api/assistant/persuade/propose",
		strings.NewReader(`{"entry_id":"`+priv.EntryID+`","peer_id":"srv-1","peer_name":"阿林"}`)))
	if propRec.Code != http.StatusOK {
		t.Fatalf("persuade propose status=%d body=%s", propRec.Code, propRec.Body.String())
	}
	var propBody struct {
		Proposal proactive.Persuasion `json:"proposal"`
	}
	_ = json.Unmarshal(propRec.Body.Bytes(), &propBody)
	if strings.Contains(propBody.Proposal.ProposedSummary, "bob@example.com") || strings.Contains(propBody.Proposal.ProposedSummary, "9800") {
		t.Fatalf("expected deterministic redaction in proposal: %+v", propBody.Proposal)
	}

	confirm := func(digest string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.assistantPersuadeConfirm(rec, httptest.NewRequest(http.MethodPost, "/api/assistant/persuade/confirm", strings.NewReader(`{"persuasion_id":"`+propBody.Proposal.PersuasionID+`","digest":"`+digest+`"}`)))
		return rec
	}
	if rec := confirm(""); rec.Code != 400 {
		t.Fatal("unbound preview accepted", rec.Code)
	}
	if rec := confirm(propBody.Proposal.Digest); rec.Code != 503 || strings.Contains(rec.Body.String(), `"sent":true`) {
		t.Fatal("offline success", rec.Body.String())
	}
	h.onPeerNoteSend = func(_ context.Context, n bus.PeerNote, peer string) (int, error) {
		if n.Summary != propBody.Proposal.ProposedSummary || peer != "srv-1" {
			t.Fatal(peer, n)
		}
		return 1, nil
	}
	if rec := confirm(propBody.Proposal.Digest); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"sent":true`) {
		t.Fatal(rec.Body.String())
	}
	if rec := confirm(propBody.Proposal.Digest); rec.Code != 400 {
		t.Fatal("duplicate consent accepted")
	}
}

func TestPartnerReadStopsAtVisibleRevision(t *testing.T) {
	db := testdb.Open(t)
	store := sessions.NewStore(t.TempDir())
	s, err := store.EnsurePrimaryPartner("")
	if err != nil {
		t.Fatal(err)
	}
	h := &handler{db: db, sessions: store, cfg: config.Default()}
	for _, k := range []string{"proactive:cal:a", "proactive:cal:b"} {
		if _, err := store.AppendProactiveTurn(s.ID, sessions.Turn{Role: "assistant", Ref: "shared-bundle", IdempotencyKey: k}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO delivery_ledger VALUES(?,'owner',1,'owner',0)`, k); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO partner_push VALUES(?,'shared-bundle','id',1,1,0)`, k); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"missing", "proactive:cal:a", "proactive:cal:a"} {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"turn_id":"`+key+`"}`))
		req.SetPathValue("id", s.ID)
		res := httptest.NewRecorder()
		h.sessionMarkRead(res, req)
		want := 200
		if key == "missing" {
			want = 409
		}
		if res.Code != want {
			t.Fatalf("read %s: %d %s", key, res.Code, res.Body.String())
		}
	}
	got, err := store.Get(s.ID)
	if err != nil || got.UnreadCount != 1 || got.LastReadTurnID != "proactive:cal:a" {
		t.Fatalf("stale read: %+v %v", got, err)
	}
	var pending, acked string
	if err := db.QueryRow(`SELECT turn_key FROM partner_push`).Scan(&pending); err != nil || pending != "proactive:cal:b" {
		t.Fatalf("pending %q %v", pending, err)
	}
	if err := db.QueryRow(`SELECT bundle_id FROM delivery_ledger WHERE receipt_at>0`).Scan(&acked); err != nil || acked != "proactive:cal:a" {
		t.Fatalf("ack %q %v", acked, err)
	}
}

func TestCalendarOffersLatestUnexpiredUndoPerBundleOnReopen(t *testing.T) {
	db := testdb.Open(t)
	h := &handler{db: db, cfg: config.Default()}
	for _, row := range []struct {
		id, bundle string
		ttl        int
	}{{"older", "a", 600}, {"newer", "a", 600}, {"recent", "b", 1200}, {"expired", "c", -1}, {"shadowed", "d", 600}, {"shadowing-expired", "d", -1}} {
		if _, err := db.Exec("INSERT INTO bundle_undo_log(undo_id,bundle_id,snapshot_json,created_at,expires_at) VALUES(?,?,?,unixepoch(),unixepoch()+?)", row.id, row.bundle, "private snapshot", row.ttl); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	h.assistantGetCalendar(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	var res struct {
		Undos []struct {
			ID string `json:"undo_id"`
		} `json:"undo_tokens"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || len(res.Undos) != 2 || res.Undos[0].ID != "recent" || res.Undos[1].ID != "newer" || strings.Contains(rec.Body.String(), "private snapshot") {
		t.Fatalf("unexpected undo tokens %s, %v", rec.Body.String(), err)
	}
}

func TestPeerGroupUsesEffectiveConfiguredMeshTrust(t *testing.T) {
	db := testdb.Open(t)
	store := sessions.NewStore(t.TempDir())
	cfg := config.Default()
	cfg.Network.Peers = []config.PeerEntry{{Addr: "127.0.0.1:19836", Trust: "mesh"}}
	h := &handler{db: db, sessions: store, cfg: cfg}
	if _, err := db.Exec(`INSERT INTO employee_cache(id,name,trust,last_seen) VALUES('peer-b','阿林','',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO peer_addrs(addr,node_id,last_seen) VALUES('127.0.0.1:19836','peer-b',1)`); err != nil {
		t.Fatal(err)
	}
	h.onPeerGroupSend = func(context.Context, bus.PeerGroupEvent, string) (int, error) { return 1, nil }

	rec := httptest.NewRecorder()
	h.assistantCreatePeerGroup(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"title":"有效信任群","peer_ids":["peer-b"]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("configured mesh hint was ignored: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		SentPeers []string `json:"sent_peers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.SentPeers) != 1 || out.SentPeers[0] != "peer-b" {
		t.Fatalf("sent peers = %v", out.SentPeers)
	}
}

func TestSessionSnoozePartnerTurn(t *testing.T) {
	db := testdb.Open(t)
	store := sessions.NewStore(t.TempDir())
	s, err := store.EnsurePrimaryPartner("Panda")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendProactiveTurn(s.ID, sessions.Turn{
		Role:           "assistant",
		Text:           "提醒一下",
		IdempotencyKey: "proactive:card:snooze-1",
		Urgency:        "gentle",
		Category:       "draft",
		TS:             time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	h := &handler{db: db, sessions: store, cfg: config.Default()}
	req := httptest.NewRequest(http.MethodPost, "/api/assistant/partner/snooze", strings.NewReader(`{"session_id":"`+s.ID+`","turn_key":"proactive:card:snooze-1","minutes":30}`))
	rec := httptest.NewRecorder()
	h.sessionSnoozePartner(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("snooze failed: %d %s", rec.Code, rec.Body.String())
	}
	got, err := store.Get(s.ID)
	if err != nil || len(got.Turns) == 0 || got.Turns[0].SnoozedUntil <= time.Now().Unix() {
		t.Fatalf("expected snoozed_until in future: %+v %v", got, err)
	}
	if got.UnreadCount != 1 {
		t.Fatalf("snoozing must keep unread count intact, got %d", got.UnreadCount)
	}
}
