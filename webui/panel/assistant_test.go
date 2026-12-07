// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestAssistantPulseCaptureAndPauseAPI(t *testing.T) {
	db := testdb.Open(t)
	h := &handler{db: db}

	// 1. Capture S0 secret -> rejected 422.
	recBad := httptest.NewRecorder()
	reqBad := httptest.NewRequest(http.MethodPost, "/api/assistant/capture", bytes.NewBufferString(`{"text":"sk-proj-1234567890abcdefghijklmnop"}`))
	h.assistantCapture(recBad, reqBad)
	if recBad.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on S0 secret capture, got %d", recBad.Code)
	}

	// 2. Capture normal thought -> 200 OK.
	recCap := httptest.NewRecorder()
	reqCap := httptest.NewRequest(http.MethodPost, "/api/assistant/capture", bytes.NewBufferString(`{"text":"周五前整理比赛报名表草稿"}`))
	h.assistantCapture(recCap, reqCap)
	if recCap.Code != http.StatusOK {
		t.Fatalf("capture failed: %d %s", recCap.Code, recCap.Body.String())
	}

	// 3. Toggle global proactive pause -> 200 OK.
	recPause := httptest.NewRecorder()
	reqPause := httptest.NewRequest(http.MethodPost, "/api/assistant/proactive/pause", bytes.NewBufferString(`{"paused":true}`))
	h.assistantSetPaused(recPause, reqPause)
	if recPause.Code != http.StatusOK {
		t.Fatalf("pause failed: %d", recPause.Code)
	}

	// 4. Fetch unified Today's Pulse -> verifies paused=true, schedule>=2, recent_captures>=1.
	recPulse := httptest.NewRecorder()
	reqPulse := httptest.NewRequest(http.MethodGet, "/api/assistant/pulse", nil)
	h.assistantPulse(recPulse, reqPulse)
	if recPulse.Code != http.StatusOK {
		t.Fatalf("pulse failed: %d %s", recPulse.Code, recPulse.Body.String())
	}
	var payload struct {
		Paused         bool  `json:"paused"`
		Schedule       []any `json:"schedule"`
		RecentCaptures []any `json:"recent_captures"`
	}
	if err := json.Unmarshal(recPulse.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode pulse: %v", err)
	}
	if !payload.Paused || len(payload.Schedule) < 2 || len(payload.RecentCaptures) < 1 {
		t.Fatalf("unexpected pulse payload: %+v", payload)
	}
}
