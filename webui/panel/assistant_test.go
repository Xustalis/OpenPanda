// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestAssistantPersonalityAndSensoryEndpoints(t *testing.T) {
	db := testdb.Open(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir work: %v", err)
	}
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(tmp, "panda.db")
	cfg.Storage.MemoryPath = filepath.Join(tmp, "memory")
	cfg.Storage.WorkPath = workDir
	cfg.Models = []config.ModelConfig{{Name: "solo", Model: "solo-model"}}
	cfg.Assistant.Autonomy.Tempo = config.TempoLight

	h := New(Deps{DB: db, Cfg: cfg, Token: "test-token"})
	auth := func(req *http.Request) *http.Request {
		req.Header.Set("Authorization", "Bearer test-token")
		return req
	}

	// 1. Save customized personality sliders via POST /api/assistant/personality.
	payload := `{"directness":91,"warmth":48,"humor":25,"taste_strictness":88,"proactive_freq":62}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/personality", bytes.NewBufferString(payload))))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST personality status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Read back via GET /api/assistant/personality & GET /api/assistant/pulse.
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, auth(httptest.NewRequest(http.MethodGet, "/api/assistant/personality", nil)))
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `"directness":91`) {
		t.Fatalf("GET personality failed: status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	recPulse := httptest.NewRecorder()
	h.ServeHTTP(recPulse, auth(httptest.NewRequest(http.MethodGet, "/api/assistant/pulse", nil)))
	if recPulse.Code != http.StatusOK || !strings.Contains(recPulse.Body.String(), `"directness":91`) {
		t.Fatalf("GET pulse missing personality: status=%d body=%s", recPulse.Code, recPulse.Body.String())
	}

	// 3. Create an intent + drop a matching file in workDir + trigger POST /api/assistant/sensory/scan.
	intentBody := `{"title":"2027 机器人竞赛","kind":"campaign","horizon":"year","opportunity_patterns":["机器人竞赛","红头文件"]}`
	recInt := httptest.NewRecorder()
	h.ServeHTTP(recInt, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/intents", bytes.NewBufferString(intentBody))))
	if recInt.Code != http.StatusOK {
		t.Fatalf("POST intents status=%d body=%s", recInt.Code, recInt.Body.String())
	}
	if err := os.WriteFile(filepath.Join(workDir, "notice.md"), []byte("2027 机器人竞赛华东赛区红头文件报名截止下周五"), 0o644); err != nil {
		t.Fatalf("write notice.md: %v", err)
	}

	recScan := httptest.NewRecorder()
	h.ServeHTTP(recScan, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/sensory/scan", nil)))
	if recScan.Code != http.StatusOK {
		t.Fatalf("POST sensory/scan status=%d body=%s", recScan.Code, recScan.Body.String())
	}
	var scanResp struct {
		OK           bool `json:"ok"`
		CardsCreated int  `json:"cards_created"`
	}
	if err := json.Unmarshal(recScan.Body.Bytes(), &scanResp); err != nil || !scanResp.OK || scanResp.CardsCreated < 1 {
		t.Fatalf("expected >=1 card from sensory/scan, got %+v raw=%s", scanResp, recScan.Body.String())
	}

	// 4. Fetch pending card from pulse -> preview PREP_DRAFT.md -> accept & verify materialization into deliverables!
	recPulse2 := httptest.NewRecorder()
	h.ServeHTTP(recPulse2, auth(httptest.NewRequest(http.MethodGet, "/api/assistant/pulse", nil)))
	var pulse2 struct {
		Cards []struct {
			CardID       string `json:"card_id"`
			ArtifactPath string `json:"artifact_path"`
		} `json:"cards"`
	}
	if err := json.Unmarshal(recPulse2.Body.Bytes(), &pulse2); err != nil || len(pulse2.Cards) == 0 {
		t.Fatalf("pulse missing pending card: %s", recPulse2.Body.String())
	}
	cardID := pulse2.Cards[0].CardID

	recPrev := httptest.NewRecorder()
	h.ServeHTTP(recPrev, auth(httptest.NewRequest(http.MethodGet, "/api/assistant/cards/"+cardID+"/preview", nil)))
	if recPrev.Code != http.StatusOK || !strings.Contains(recPrev.Body.String(), "PREP_DRAFT.md") || !strings.Contains(recPrev.Body.String(), `"binary":true`) {
		t.Fatalf("card preview failed (expected PREP_DRAFT.md + binary REPORT.docx marker): status=%d body=%s", recPrev.Code, recPrev.Body.String())
	}

	// 4b. Edit draft text via POST /api/assistant/cards/{id}/edit and verify implicit diff learning.
	editPayload := `{"filename":"PREP_DRAFT.md","content":"# 改写后的参赛准备清单\n完全精简为三条硬指标：1. 报名表 2. 技术方案 3. 答辩 PPT。"}`
	recEdit := httptest.NewRecorder()
	h.ServeHTTP(recEdit, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/cards/"+cardID+"/edit", bytes.NewBufferString(editPayload))))
	if recEdit.Code != http.StatusOK || !strings.Contains(recEdit.Body.String(), `"edit_ratio"`) {
		t.Fatalf("card edit failed: status=%d body=%s", recEdit.Code, recEdit.Body.String())
	}

	// A conflicting delivery path must not consume the pending decision.
	dest := filepath.Join(workDir, "deliverables", filepath.Base(pulse2.Cards[0].ArtifactPath))
	if err := os.MkdirAll(dest, 0700); err != nil {
		t.Fatal(err)
	}
	conflict := httptest.NewRecorder()
	h.ServeHTTP(conflict, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/cards/"+cardID+"/accept", nil)))
	var status string
	if err := db.QueryRow("SELECT status FROM proactive_cards WHERE card_id=?", cardID).Scan(&status); err != nil || conflict.Code < 400 || status != "pending" {
		t.Fatalf("conflict: %d %s %v", conflict.Code, status, err)
	}
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	recAcc := httptest.NewRecorder()
	h.ServeHTTP(recAcc, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/cards/"+cardID+"/accept", nil)))
	if recAcc.Code != http.StatusOK {
		t.Fatalf("card accept failed: status=%d body=%s", recAcc.Code, recAcc.Body.String())
	}
	var accResp struct {
		OK           bool     `json:"ok"`
		AppliedPath  string   `json:"applied_path"`
		AppliedFiles []string `json:"applied_files"`
	}
	if err := json.Unmarshal(recAcc.Body.Bytes(), &accResp); err != nil || accResp.AppliedPath == "" || len(accResp.AppliedFiles) == 0 {
		t.Fatalf("card accept did not materialize draft into workspace: %+v raw=%s", accResp, recAcc.Body.String())
	}
	if _, err := os.Stat(filepath.Join(accResp.AppliedPath, "PREP_DRAFT.md")); err != nil {
		t.Fatalf("expected materialized PREP_DRAFT.md at %s: %v", accResp.AppliedPath, err)
	}

	replay := httptest.NewRecorder()
	h.ServeHTTP(replay, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/cards/"+cardID+"/accept", nil)))
	if replay.Code != 200 || !strings.Contains(replay.Body.String(), `"already_resolved":true`) {
		t.Fatalf("replay %s", replay.Body.String())
	}

	// 5. Decision outcome HTTP endpoint updates weights when clean and blocks when tainted (403).
	taintedOutcome := `{"chosen":{"id":"a","title":"A","social_capital_impact":0.9},"rejected":{"id":"b","title":"B","social_capital_impact":0.1},"tainted":true}`
	recOutBad := httptest.NewRecorder()
	h.ServeHTTP(recOutBad, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/decision/outcome", bytes.NewBufferString(taintedOutcome))))
	if recOutBad.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on tainted decision outcome, got %d body=%s", recOutBad.Code, recOutBad.Body.String())
	}
	cleanOutcome := `{"chosen":{"id":"a","title":"A","social_capital_impact":0.9},"rejected":{"id":"b","title":"B","social_capital_impact":0.1},"tainted":false}`
	recOutOK := httptest.NewRecorder()
	h.ServeHTTP(recOutOK, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/decision/outcome", bytes.NewBufferString(cleanOutcome))))
	if recOutOK.Code != http.StatusOK || !strings.Contains(recOutOK.Body.String(), `"weights"`) {
		t.Fatalf("clean decision outcome failed: %d body=%s", recOutOK.Code, recOutOK.Body.String())
	}

	// 6. Peer Brain lease sync endpoint propagates higher epoch cleanly.
	syncPayload := `{"owner_node":"peer-brain","epoch":5,"failover_mode":"auto","last_heartbeat_at":1790000000,"last_sync_seq":99}`
	recSync := httptest.NewRecorder()
	h.ServeHTTP(recSync, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/brain/sync", bytes.NewBufferString(syncPayload))))
	if recSync.Code != http.StatusOK || !strings.Contains(recSync.Body.String(), `"epoch":5`) {
		t.Fatalf("brain sync failed: %d body=%s", recSync.Code, recSync.Body.String())
	}
	recBrain := httptest.NewRecorder()
	h.ServeHTTP(recBrain, auth(httptest.NewRequest(http.MethodGet, "/api/assistant/brain", nil)))
	if recBrain.Code != http.StatusOK || !strings.Contains(recBrain.Body.String(), `"peer-brain"`) {
		t.Fatalf("brain status failed: %d body=%s", recBrain.Code, recBrain.Body.String())
	}

	// 7. Unified organized memory fact CRUD endpoints (create -> list -> update -> delete).
	recCreate := httptest.NewRecorder()
	h.ServeHTTP(recCreate, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/memory/facts", bytes.NewBufferString(`{"content":"偏好简洁直接的中文回答","category":"preferences"}`))))
	if recCreate.Code != http.StatusOK {
		t.Fatalf("create fact failed: %d body=%s", recCreate.Code, recCreate.Body.String())
	}
	var createRes struct {
		Fact struct {
			FactID   string `json:"fact_id"`
			Category string `json:"category"`
		} `json:"fact"`
	}
	if err := json.Unmarshal(recCreate.Body.Bytes(), &createRes); err != nil || createRes.Fact.FactID == "" || createRes.Fact.Category != "preferences" {
		t.Fatalf("unexpected create fact response: %+v body=%s", createRes, recCreate.Body.String())
	}

	recList := httptest.NewRecorder()
	h.ServeHTTP(recList, auth(httptest.NewRequest(http.MethodGet, "/api/assistant/memory/facts", nil)))
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), "偏好简洁直接") {
		t.Fatalf("list facts failed: %d body=%s", recList.Code, recList.Body.String())
	}

	recUpd := httptest.NewRecorder()
	h.ServeHTTP(recUpd, auth(httptest.NewRequest(http.MethodPut, "/api/assistant/memory/facts/"+createRes.Fact.FactID, bytes.NewBufferString(`{"content":"偏好结论先行的中文回答"}`))))
	if recUpd.Code != http.StatusOK || !strings.Contains(recUpd.Body.String(), "结论先行") {
		t.Fatalf("update fact failed: %d body=%s", recUpd.Code, recUpd.Body.String())
	}
	var updRes struct {
		Fact struct {
			FactID string `json:"fact_id"`
		} `json:"fact"`
	}
	_ = json.Unmarshal(recUpd.Body.Bytes(), &updRes)

	recDel := httptest.NewRecorder()
	h.ServeHTTP(recDel, auth(httptest.NewRequest(http.MethodDelete, "/api/assistant/memory/facts/"+updRes.Fact.FactID, nil)))
	if recDel.Code != http.StatusOK {
		t.Fatalf("delete fact failed: %d body=%s", recDel.Code, recDel.Body.String())
	}

	// 8. Living prose narrative memory endpoints (GET -> PUT -> synthesize).
	recNarr1 := httptest.NewRecorder()
	h.ServeHTTP(recNarr1, auth(httptest.NewRequest(http.MethodGet, "/api/assistant/memory/narrative?locale=zh-CN", nil)))
	if recNarr1.Code != http.StatusOK || !strings.Contains(recNarr1.Body.String(), `"narrative"`) {
		t.Fatalf("get narrative failed: %d body=%s", recNarr1.Code, recNarr1.Body.String())
	}
	recNarrSave := httptest.NewRecorder()
	h.ServeHTTP(recNarrSave, auth(httptest.NewRequest(http.MethodPut, "/api/assistant/memory/narrative", bytes.NewBufferString(`{"content":"你偏好简洁自然的段落式记忆，不喜欢零散条目。"}`))))
	if recNarrSave.Code != http.StatusOK || !strings.Contains(recNarrSave.Body.String(), "段落式记忆") {
		t.Fatalf("save narrative failed: %d body=%s", recNarrSave.Code, recNarrSave.Body.String())
	}
	recNarrSynth := httptest.NewRecorder()
	h.ServeHTTP(recNarrSynth, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/memory/narrative/synthesize", bytes.NewBufferString(`{"locale":"zh-CN"}`))))
	if recNarrSynth.Code != http.StatusOK || !strings.Contains(recNarrSynth.Body.String(), `"narrative"`) {
		t.Fatalf("synthesize narrative failed: %d body=%s", recNarrSynth.Code, recNarrSynth.Body.String())
	}

	// 9. Living Mind + 10-year fractal compaction + external Obsidian vault sync endpoints.
	extVault := filepath.Join(tmp, "obsidian-ext")
	if err := os.MkdirAll(extVault, 0o755); err != nil {
		t.Fatalf("mkdir extVault: %v", err)
	}
	if err := os.WriteFile(filepath.Join(extVault, "architecture.md"), []byte("---\ntags: [agent, local]\n---\n# 端侧认知引擎笔记\n保持零 CGO 与本地优先架构。\n"), 0o644); err != nil {
		t.Fatalf("write extVault note: %v", err)
	}
	cfg.Assistant.VaultMounts = []config.VaultMountConfig{
		{Path: extVault, Mode: "read_only", Label: "ObsidianExt"},
	}

	recVaultSync := httptest.NewRecorder()
	h.ServeHTTP(recVaultSync, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/vault/sync", nil)))
	if recVaultSync.Code != http.StatusOK || !strings.Contains(recVaultSync.Body.String(), `"synced":1`) {
		t.Fatalf("POST vault/sync failed: %d body=%s", recVaultSync.Code, recVaultSync.Body.String())
	}

	recFractal := httptest.NewRecorder()
	h.ServeHTTP(recFractal, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/fractal/compact", nil)))
	if recFractal.Code != http.StatusOK || !strings.Contains(recFractal.Body.String(), `"report"`) {
		t.Fatalf("POST fractal/compact failed: %d body=%s", recFractal.Code, recFractal.Body.String())
	}

	recMind := httptest.NewRecorder()
	h.ServeHTTP(recMind, auth(httptest.NewRequest(http.MethodGet, "/api/assistant/mind", nil)))
	if recMind.Code != http.StatusOK || !strings.Contains(recMind.Body.String(), `"chain_ok":true`) || !strings.Contains(recMind.Body.String(), `"fractal_counts"`) {
		t.Fatalf("GET mind failed: %d body=%s", recMind.Code, recMind.Body.String())
	}

	// 10. Review-hardening endpoints: preference conflicts, weekly idea rating, blind eval, and protected relationships.
	recConf := httptest.NewRecorder()
	h.ServeHTTP(recConf, auth(httptest.NewRequest(http.MethodGet, "/api/assistant/preferences/conflicts", nil)))
	if recConf.Code != http.StatusOK || !strings.Contains(recConf.Body.String(), `"conflicts"`) {
		t.Fatalf("GET preferences/conflicts failed: %d body=%s", recConf.Code, recConf.Body.String())
	}
	recRate := httptest.NewRecorder()
	h.ServeHTTP(recRate, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/ideas/rate", bytes.NewBufferString(`{"card_id":"c1","valuable":true,"novelty_rating":4}`))))
	if recRate.Code != http.StatusOK || !strings.Contains(recRate.Body.String(), `"expression_bar"`) {
		t.Fatalf("POST ideas/rate failed: %d body=%s", recRate.Code, recRate.Body.String())
	}
	recBlindPost := httptest.NewRecorder()
	h.ServeHTTP(recBlindPost, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/eval/blind", bytes.NewBufferString(`{"task_summary":"refactor auth","winner":"engine","notes":"kept project style"}`))))
	if recBlindPost.Code != http.StatusOK {
		t.Fatalf("POST eval/blind failed: %d body=%s", recBlindPost.Code, recBlindPost.Body.String())
	}
	recBlindGet := httptest.NewRecorder()
	h.ServeHTTP(recBlindGet, auth(httptest.NewRequest(http.MethodGet, "/api/assistant/eval/blind", nil)))
	if recBlindGet.Code != http.StatusOK || !strings.Contains(recBlindGet.Body.String(), `"engine_wins":1`) {
		t.Fatalf("GET eval/blind failed: %d body=%s", recBlindGet.Code, recBlindGet.Body.String())
	}
	recRel := httptest.NewRecorder()
	h.ServeHTTP(recRel, auth(httptest.NewRequest(http.MethodGet, "/api/assistant/relationships", nil)))
	if recRel.Code != http.StatusOK || !strings.Contains(recRel.Body.String(), `"relationships"`) {
		t.Fatalf("GET relationships failed: %d body=%s", recRel.Code, recRel.Body.String())
	}
	// The adoption summary always carries its denominator and a gate verdict;
	// a rate is never printed without the counts it was computed from.
	recAdopt := httptest.NewRecorder()
	h.ServeHTTP(recAdopt, auth(httptest.NewRequest(http.MethodGet, "/api/assistant/eval/adoption", nil)))
	adoptBody := recAdopt.Body.String()
	if recAdopt.Code != http.StatusOK || !strings.Contains(adoptBody, `"denominator"`) || !strings.Contains(adoptBody, `"gate"`) || !strings.Contains(adoptBody, `"threshold"`) {
		t.Fatalf("GET eval/adoption failed: %d body=%s", recAdopt.Code, adoptBody)
	}
}

func TestAssistantBrainCrossSubnetEndpointsAndScopedHMACAuth(t *testing.T) {
	db := testdb.Open(t)
	tmp := t.TempDir()
	cfg := &config.Config{}
	cfg.Node.Name = "primary-vps"
	cfg.Network.SharedSecret = "shared-mesh-secret-for-panel"
	cfg.Storage.DBPath = filepath.Join(tmp, "openpanda.db")
	cfg.Storage.MemoryPath = filepath.Join(tmp, "memory")

	meshSyncCalls := 0
	h := New(Deps{
		Store: core.NewTaskStore(db, nil),
		DB:    db,
		Cfg:   cfg,
		Token: "ephemeral-panel-token",
		OnMeshSync: func(context.Context) int {
			meshSyncCalls++
			return 2
		},
	})

	// Seed one event on primary.
	_, err := memory.NewLongTermStore(db).AppendEvent(context.Background(), "quick_capture", "user", "user_direct", `{"text":"panel replicate test"}`)
	if err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	// 1. X-Panda-Mesh-Auth grants access to /api/assistant/brain/replicate/pull without Bearer token.
	pullBody := []byte(`{"requester_node":"laptop","after_seq":0,"include_hmac_key":true}`)
	reqPull := httptest.NewRequest(http.MethodPost, "/api/assistant/brain/replicate/pull", bytes.NewReader(pullBody))
	core.SignBrainHTTPRequest(reqPull, pullBody, cfg.Network.SharedSecret, time.Now())
	recPull := httptest.NewRecorder()
	h.ServeHTTP(recPull, reqPull)
	if recPull.Code != http.StatusOK || !strings.Contains(recPull.Body.String(), "panel replicate test") {
		t.Fatalf("HMAC-authenticated replicate/pull failed: %d body=%s", recPull.Code, recPull.Body.String())
	}

	// 2. X-Panda-Mesh-Auth MUST NOT unlock non-brain endpoints like /api/tasks.
	reqTasks := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	core.SignBrainHTTPRequest(reqTasks, nil, cfg.Network.SharedSecret, time.Now())
	recTasks := httptest.NewRecorder()
	h.ServeHTTP(recTasks, reqTasks)
	if recTasks.Code != http.StatusUnauthorized {
		t.Fatalf("X-Panda-Mesh-Auth must not authorize /api/tasks, got %d", recTasks.Code)
	}

	// 3. POST /api/assistant/brain/sync-now invokes OnMeshSync and returns sync_summary.
	reqSync := httptest.NewRequest(http.MethodPost, "/api/assistant/brain/sync-now", bytes.NewBufferString(`{}`))
	reqSync.Header.Set("Authorization", "Bearer ephemeral-panel-token")
	recSync := httptest.NewRecorder()
	h.ServeHTTP(recSync, reqSync)
	if recSync.Code != http.StatusOK || meshSyncCalls != 1 || !strings.Contains(recSync.Body.String(), `"mesh_peers_triggered":2`) {
		t.Fatalf("sync-now failed: code=%d calls=%d body=%s", recSync.Code, meshSyncCalls, recSync.Body.String())
	}

	// 4. On a read-only replica (lease owned by a different node), /api/assistant/capture queues
	//    into memory_sync_outbox instead of creating a split-brain local memory_events write.
	_, _, _ = core.NewBrainLeaseManager(db).SyncFromPeer(context.Background(), core.BrainLease{
		OwnerNode:       "other-primary",
		Epoch:           5,
		FailoverMode:    core.FailoverModeManual,
		LastHeartbeatAt: time.Now().Unix(),
	})
	reqCap := httptest.NewRequest(http.MethodPost, "/api/assistant/capture", bytes.NewBufferString(`{"text":"offline replica note"}`))
	reqCap.Header.Set("Authorization", "Bearer ephemeral-panel-token")
	recCap := httptest.NewRecorder()
	h.ServeHTTP(recCap, reqCap)
	if recCap.Code != http.StatusOK || !strings.Contains(recCap.Body.String(), `"queued_for_primary":true`) {
		t.Fatalf("replica capture should queue into outbox: code=%d body=%s", recCap.Code, recCap.Body.String())
	}
	if memory.NewReplicator(db, "", nil).PendingOutboxCount(context.Background()) != 1 {
		t.Fatalf("expected 1 pending outbox item on replica")
	}
}

func TestAssistantSaveVaultDocCASAndParentSymlink(t *testing.T) {
	db := testdb.Open(t)
	tmp := t.TempDir()
	memRoot := filepath.Join(tmp, "memory")
	outside := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(tmp, "panda.db")
	cfg.Storage.MemoryPath = memRoot
	cfg.Storage.WorkPath = filepath.Join(tmp, "work")

	h := New(Deps{DB: db, Cfg: cfg, Token: "test-token"})
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/assistant/vault-doc", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. CAS against an externally deleted file must return 409 instead of recreating it.
	vaultRoot := filepath.Join(tmp, "vault")
	deletedDir := filepath.Join(vaultRoot, "projects", "deleted")
	if err := os.MkdirAll(deletedDir, 0o700); err != nil {
		t.Fatalf("mkdir deleted project: %v", err)
	}
	rec := put(`{"rel_path":"projects/deleted/MEMORY.md","expected_sha256":"deadbeef","content":"recovered draft"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 when expected_sha256 set for missing file, got %d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(deletedDir, "MEMORY.md")); !os.IsNotExist(err) {
		t.Fatalf("expected projects/deleted/MEMORY.md not to be recreated on CAS conflict, stat err=%v", err)
	}
	if !strings.Contains(rec.Body.String(), `"conflict_copy"`) {
		t.Fatalf("expected conflict_copy in 409 response body=%s", rec.Body.String())
	}

	// 2. Parent directory symlink under vault root must be rejected before reading or writing.
	projectsDir := filepath.Join(vaultRoot, "projects")
	if err := os.MkdirAll(projectsDir, 0o700); err != nil {
		t.Fatalf("mkdir projects: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(projectsDir, "escape")); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}
	recSym := put(`{"rel_path":"projects/escape/MEMORY.md","expected_sha256":"","content":"escape write"}`)
	if recSym.Code != http.StatusBadRequest || !strings.Contains(recSym.Body.String(), "symlink") {
		t.Fatalf("expected 400 symlink rejection, got %d body=%s", recSym.Code, recSym.Body.String())
	}
	if _, err := os.Stat(filepath.Join(outside, "MEMORY.md")); !os.IsNotExist(err) {
		t.Fatalf("must not write through symlinked parent dir, stat err=%v", err)
	}
}

func TestAssistantFactMutationsTransactionalAndRoutingFuseTripped(t *testing.T) {
	db := testdb.Open(t)
	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(tmp, "panda.db")
	cfg.Storage.MemoryPath = filepath.Join(tmp, "memory")
	cfg.Storage.WorkPath = filepath.Join(tmp, "work")
	h := New(Deps{DB: db, Cfg: cfg, Token: "test-token"})
	doReq := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Create an entry, delete it once (200), then repeat update and delete (both 404).
	recCreate := doReq(http.MethodPost, "/api/assistant/memory/facts", `{"content":"偏好用 go test 验证改动","category":"preferences"}`)
	if recCreate.Code != http.StatusOK {
		t.Fatalf("create fact: %d %s", recCreate.Code, recCreate.Body.String())
	}
	var createRes struct {
		Fact struct {
			FactID string `json:"fact_id"`
		} `json:"fact"`
	}
	if err := json.Unmarshal(recCreate.Body.Bytes(), &createRes); err != nil || createRes.Fact.FactID == "" {
		t.Fatalf("decode create fact: %v %s", err, recCreate.Body.String())
	}
	id := createRes.Fact.FactID

	// Update active entry succeeds and updates FTS + Vault atomically.
	recUpd := doReq(http.MethodPut, "/api/assistant/memory/facts/"+id, `{"content":"偏好先跑单元测试再提交"}`)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("update active fact: %d %s", recUpd.Code, recUpd.Body.String())
	}
	var ftsCnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_fts WHERE doc_id = ?`, id).Scan(&ftsCnt); err != nil || ftsCnt != 1 {
		t.Fatalf("expected 1 FTS row after update, got %d err=%v", ftsCnt, err)
	}

	// Delete active entry removes FTS, vectors, records tombstone, and clears Vault line.
	recDel := doReq(http.MethodDelete, "/api/assistant/memory/facts/"+id, "")
	if recDel.Code != http.StatusOK {
		t.Fatalf("delete active fact: %d %s", recDel.Code, recDel.Body.String())
	}
	var tombCnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_sync_tombstones WHERE kind = 'entry' AND item_id = ?`, id).Scan(&tombCnt); err != nil || tombCnt != 1 {
		t.Fatalf("expected entry tombstone after delete, got %d err=%v", tombCnt, err)
	}

	// Stale/inactive ID must return 404 for both PUT and DELETE without modifying Vault.
	userMD := filepath.Join(tmp, "vault", "profile", "USER.md")
	beforeVault, _ := os.ReadFile(userMD)
	if rec := doReq(http.MethodPut, "/api/assistant/memory/facts/"+id, `{"content":"should not apply"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 updating inactive entry, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodDelete, "/api/assistant/memory/facts/"+id, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 deleting inactive entry, got %d %s", rec.Code, rec.Body.String())
	}
	afterVault, _ := os.ReadFile(userMD)
	if string(beforeVault) != string(afterVault) {
		t.Fatalf("inactive entry mutation modified USER.md")
	}

	// loadAgentRoutingStats must count exit_code=124 with fuse_tripped=true as a real failure,
	// while still excluding plain exit_code=124 timeouts.
	now := time.Now().Unix()
	events := []string{
		`{"agent":"codex","ok":1}`,
		`{"agent":"codex","ok":0,"exit_code":124,"reason":"plain timeout"}`,
		`{"agent":"codex","ok":0,"exit_code":124,"fuse_tripped":true,"reason":"loop halted"}`,
	}
	for _, ev := range events {
		if _, err := db.Exec(`INSERT INTO task_events(task_id, type, data_json, ts) VALUES('t1', 'harness_attempt_result', ?, ?)`, ev, now); err != nil {
			t.Fatal(err)
		}
	}
	stats := loadAgentRoutingStats(context.Background(), db)
	if len(stats) != 1 || stats[0].Agent != "codex" || stats[0].Runs != 2 || stats[0].SuccessRate != 0.5 {
		t.Fatalf("unexpected routing stats (want runs=2, success_rate=0.5): %+v", stats)
	}
}
