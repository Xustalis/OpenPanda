// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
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
	if recPrev.Code != http.StatusOK || !strings.Contains(recPrev.Body.String(), "PREP_DRAFT.md") {
		t.Fatalf("card preview failed: status=%d body=%s", recPrev.Code, recPrev.Body.String())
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
}
