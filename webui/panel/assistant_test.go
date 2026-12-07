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
}
