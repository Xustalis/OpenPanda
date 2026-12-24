// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// newPrivacyMux builds the privacy routes over a bare handler so the test
// exercises the same registration the panel uses.
func newPrivacyMux(t *testing.T, db *sql.DB) (http.Handler, *handler) {
	t.Helper()
	h := &handler{db: db}
	mux := http.NewServeMux()
	h.registerPrivacyRoutes(mux)
	return mux, h
}

func privacyReq(method, target, body string) *http.Request {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

func TestPrivacyPauseRoundTrip(t *testing.T) {
	db := newTestDB(t)
	mux, _ := newPrivacyMux(t, db)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, privacyReq(http.MethodPost, "/api/privacy/pause",
		`{"scope_kind":"provider","scope_value":"deepseek","paused":true,"reason":"cost"}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("pause status = %d, want 200 (body %s)", rr.Code, rr.Body.String())
	}

	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, privacyReq(http.MethodGet, "/api/privacy/egress", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("summary status = %d, want 200", rr.Code)
	}
	var out struct {
		Days      int               `json:"days"`
		Providers []map[string]any  `json:"providers"`
		Sources   []map[string]any  `json:"sources"`
		Pauses    []map[string]any  `json:"pauses"`
		Tiers     map[string]string `json:"tiers"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode summary: %v (%s)", err, rr.Body.String())
	}
	if out.Days != 30 {
		t.Fatalf("days = %d, want 30", out.Days)
	}
	if len(out.Pauses) != 1 || out.Pauses[0]["scope_value"] != "deepseek" || out.Pauses[0]["paused"] != true {
		t.Fatalf("pauses = %+v, want one paused deepseek row", out.Pauses)
	}
	if out.Providers == nil || out.Sources == nil {
		t.Fatalf("summary must always carry provider and source arrays: %s", rr.Body.String())
	}
}

func TestPrivacyPauseRejectsBadScope(t *testing.T) {
	db := newTestDB(t)
	mux, _ := newPrivacyMux(t, db)
	for _, body := range []string{
		`{"scope_kind":"planet","scope_value":"earth","paused":true}`,
		`{"scope_kind":"source","scope_value":"   ","paused":true}`,
		`{"scope_kind":"provider","paused":true}`,
	} {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, privacyReq(http.MethodPost, "/api/privacy/pause", body))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("body %s: status = %d, want 400", body, rr.Code)
		}
	}
}

func TestPrivacyTierReturnsDowngradeNote(t *testing.T) {
	db := newTestDB(t)
	mux, _ := newPrivacyMux(t, db)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, privacyReq(http.MethodPost, "/api/privacy/tier",
		`{"source":"imap_mail","tier":"local_only"}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("tier status = %d, want 200 (body %s)", rr.Code, rr.Body.String())
	}
	var out struct {
		Source string `json:"source"`
		Tier   string `json:"tier"`
		Note   struct {
			Key  string `json:"key"`
			Text string `json:"text"`
		} `json:"note"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode tier: %v", err)
	}
	if out.Source != "imap_mail" || out.Tier != "local_only" {
		t.Fatalf("tier response = %+v", out)
	}
	if out.Note.Key == "" || out.Note.Text == "" {
		t.Fatalf("local_only must return a capability-downgrade note, got %+v", out.Note)
	}

	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, privacyReq(http.MethodPost, "/api/privacy/tier", `{"source":"imap_mail","tier":"bogus"}`))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("bogus tier status = %d, want 400", rr.Code)
	}
}

func TestPrivacyRequiresDatabase(t *testing.T) {
	mux, _ := newPrivacyMux(t, nil)
	for _, tc := range []struct{ method, target string }{
		{http.MethodGet, "/api/privacy/egress"},
		{http.MethodPost, "/api/privacy/pause"},
		{http.MethodPost, "/api/privacy/tier"},
	} {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, privacyReq(tc.method, tc.target, ""))
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s: status = %d, want 503", tc.method, tc.target, rr.Code)
		}
	}
}

// TestPrivacyTiersAgreeAcrossPackages guards the duplicated tier literals: the
// values security writes to source_privacy_tiers must all be accepted by the
// config-side validator the console-facing API uses.
func TestPrivacyTiersAgreeAcrossPackages(t *testing.T) {
	for _, tier := range security.AllPrivacyTiers() {
		if !config.ValidPrivacyTier(tier) {
			t.Fatalf("tier %q is written by internal/security but rejected by internal/config", tier)
		}
	}
}
