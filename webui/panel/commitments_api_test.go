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
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestCommitmentLedgerAPI(t *testing.T) {
	const token = "commitment-test-token"
	db := testdb.Open(t)
	h := New(Deps{DB: db, Cfg: config.Default(), Token: token})
	auth := func(req *http.Request) *http.Request {
		req.Header.Set("Authorization", "Bearer "+token)
		return req
	}
	ctx := context.Background()
	ledger := defense.NewCommitmentLedger(db)
	now := time.Now()
	iowe, err := ledger.RecordExtracted(ctx, defense.Commitment{
		Counterparty: "张教授", Summary: "提交周报", Direction: defense.DirectionIOwe,
		ActionClass: "commitment.accept", SourceKind: "chat", SourceRef: "s1", DueAt: now.Add(2 * time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	theyOwe, err := ledger.RecordExtracted(ctx, defense.Commitment{
		Counterparty: "王老师", Summary: "请审阅论文", Direction: defense.DirectionTheyOwe,
		ActionClass: "commitment.accept", SourceKind: "chat", SourceRef: "s2",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. List: both non-terminal rows, directions and waiting/overdue flags.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, auth(httptest.NewRequest(http.MethodGet, "/api/assistant/commitments", nil)))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET commitments status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list struct {
		OK          bool             `json:"ok"`
		Commitments []commitmentView `json:"commitments"`
		Counts      map[string]int   `json:"counts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || !list.OK {
		t.Fatalf("decode list: %v body=%s", err, rec.Body.String())
	}
	if len(list.Commitments) != 2 || list.Counts["proposed"] != 2 {
		t.Fatalf("commitments=%d counts=%+v body=%s", len(list.Commitments), list.Counts, rec.Body.String())
	}
	dirs := map[string]string{}
	for _, c := range list.Commitments {
		if c.DirectionLabel != defense.DirectionIOwe && c.DirectionLabel != defense.DirectionTheyOwe {
			t.Fatalf("direction_label=%q", c.DirectionLabel)
		}
		dirs[c.CommitmentID] = c.DirectionLabel
	}
	if dirs[iowe.CommitmentID] != defense.DirectionIOwe || dirs[theyOwe.CommitmentID] != defense.DirectionTheyOwe {
		t.Fatalf("directions=%+v", dirs)
	}

	// 2. Confirm without a matching Grant is refused; with a Grant succeeds.
	recConf := httptest.NewRecorder()
	h.ServeHTTP(recConf, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/commitments/"+iowe.CommitmentID+"/action", bytes.NewBufferString(`{"action":"confirm"}`))))
	if recConf.Code != http.StatusConflict {
		t.Fatalf("un-granted confirm status=%d body=%s", recConf.Code, recConf.Body.String())
	}
	if _, err := defense.NewGrantStore(db).CreateUserGrant(ctx, "commitment.accept", `{}`, time.Hour, "user_confirmed"); err != nil {
		t.Fatal(err)
	}
	recConf = httptest.NewRecorder()
	h.ServeHTTP(recConf, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/commitments/"+iowe.CommitmentID+"/action", bytes.NewBufferString(`{"action":"confirm"}`))))
	if recConf.Code != http.StatusOK || !strings.Contains(recConf.Body.String(), `"status":"confirmed"`) {
		t.Fatalf("granted confirm status=%d body=%s", recConf.Code, recConf.Body.String())
	}

	// 3. Waiting transition and waiting filter.
	recWait := httptest.NewRecorder()
	h.ServeHTTP(recWait, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/commitments/"+iowe.CommitmentID+"/action", bytes.NewBufferString(`{"action":"waiting"}`))))
	if recWait.Code != http.StatusOK || !strings.Contains(recWait.Body.String(), `"status":"waiting_other"`) {
		t.Fatalf("waiting status=%d body=%s", recWait.Code, recWait.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, auth(httptest.NewRequest(http.MethodGet, "/api/assistant/commitments?status=waiting", nil)))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET waiting status=%d", rec.Code)
	}
	var waiting struct {
		Commitments []commitmentView `json:"commitments"`
		Counts      map[string]int   `json:"counts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &waiting); err != nil {
		t.Fatal(err)
	}
	if len(waiting.Commitments) != 1 || !waiting.Commitments[0].Waiting || waiting.Commitments[0].Status != defense.CommitmentStatusWaitingOther {
		t.Fatalf("waiting list=%+v", waiting.Commitments)
	}
	if waiting.Counts["waiting"] != 1 {
		t.Fatalf("waiting counts=%+v", waiting.Counts)
	}

	// 4. Terminal transitions and validation.
	recFul := httptest.NewRecorder()
	h.ServeHTTP(recFul, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/commitments/"+iowe.CommitmentID+"/action", bytes.NewBufferString(`{"action":"fulfill"}`))))
	if recFul.Code != http.StatusOK || !strings.Contains(recFul.Body.String(), `"status":"fulfilled"`) {
		t.Fatalf("fulfill status=%d body=%s", recFul.Code, recFul.Body.String())
	}
	recDismiss := httptest.NewRecorder()
	h.ServeHTTP(recDismiss, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/commitments/"+theyOwe.CommitmentID+"/action", bytes.NewBufferString(`{"action":"dismiss"}`))))
	if recDismiss.Code != http.StatusOK || !strings.Contains(recDismiss.Body.String(), `"status":"dismissed"`) {
		t.Fatalf("dismiss status=%d body=%s", recDismiss.Code, recDismiss.Body.String())
	}
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/commitments/"+iowe.CommitmentID+"/action", bytes.NewBufferString(`{"action":"bogus"}`))))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("unknown action status=%d, want 400", recBad.Code)
	}
	recMissing := httptest.NewRecorder()
	h.ServeHTTP(recMissing, auth(httptest.NewRequest(http.MethodPost, "/api/assistant/commitments/nope/action", bytes.NewBufferString(`{"action":"fulfill"}`))))
	if recMissing.Code != http.StatusNotFound {
		t.Fatalf("missing commitment status=%d, want 404", recMissing.Code)
	}
}
