// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func newSelfMeshPanel(t *testing.T) (http.Handler, *config.Config, *sql.DB) {
	t.Helper()
	cfg := config.Default()
	cfg.Node.Name = "node-a"
	db := testdb.Open(t)
	h := New(Deps{
		Store:     newTestStore(t),
		DB:        db,
		Cfg:       cfg,
		StaticDir: t.TempDir(),
		Token:     testToken,
	})
	return h, cfg, db
}

func selfMesh(t *testing.T, h http.Handler) map[string]any {
	t.Helper()
	code, out := doJSON(t, h, authedReq(http.MethodGet, "/api/self", nil))
	if code != http.StatusOK {
		t.Fatalf("GET /api/self status = %d", code)
	}
	mesh, ok := out["mesh"].(map[string]any)
	if !ok {
		t.Fatalf("mesh missing from /api/self: %v", out["mesh"])
	}
	return mesh
}

func TestSelfMeshAbsentWithoutRow(t *testing.T) {
	h, _, _ := newSelfMeshPanel(t)

	code, out := doJSON(t, h, authedReq(http.MethodGet, "/api/self", nil))
	if code != http.StatusOK {
		t.Fatalf("GET /api/self status = %d", code)
	}
	if _, ok := out["mesh"]; ok {
		t.Fatalf("mesh present without a snapshot row: %v", out["mesh"])
	}
}

func TestSelfMeshCarriesCounters(t *testing.T) {
	h, cfg, db := newSelfMeshPanel(t)
	now := time.Now().Unix()
	if err := core.SaveMeshSnapshot(db, core.MeshSnapshot{
		NodeID: localNodeID(cfg), Epoch: "e1", PID: 42, StartedAt: now - 60, ObservedAt: now,
		Counters: core.MeshMetrics{TransitBytesTx: 4096, PunchAttempts: 4, PunchSuccess: 3},
	}); err != nil {
		t.Fatal(err)
	}

	mesh := selfMesh(t, h)
	if mesh["stale"] != false {
		t.Fatalf("stale = %v, want false for a fresh snapshot", mesh["stale"])
	}
	if mesh["epoch"] != "e1" {
		t.Fatalf("epoch = %v, want e1", mesh["epoch"])
	}
	counters, ok := mesh["counters"].(map[string]any)
	if !ok {
		t.Fatalf("counters missing: %v", mesh["counters"])
	}
	if counters["transit_bytes_tx"] != float64(4096) {
		t.Fatalf("transit_bytes_tx = %v, want 4096", counters["transit_bytes_tx"])
	}
	if counters["punch_attempts"] != float64(4) || counters["punch_success"] != float64(3) {
		t.Fatalf("punch counters = %v/%v, want 4/3", counters["punch_attempts"], counters["punch_success"])
	}
}

func TestSelfMeshStaleWhenOld(t *testing.T) {
	h, cfg, db := newSelfMeshPanel(t)
	now := time.Now().Unix()
	if err := core.SaveMeshSnapshot(db, core.MeshSnapshot{
		NodeID: localNodeID(cfg), Epoch: "e1", ObservedAt: now - 120,
	}); err != nil {
		t.Fatal(err)
	}

	if mesh := selfMesh(t, h); mesh["stale"] != true {
		t.Fatalf("stale = %v, want true for a two-minute-old snapshot", mesh["stale"])
	}
}

func TestSelfMeshIncludesPrevious(t *testing.T) {
	h, cfg, db := newSelfMeshPanel(t)
	now := time.Now().Unix()
	if err := core.SaveMeshSnapshot(db, core.MeshSnapshot{
		NodeID: localNodeID(cfg), Epoch: "e0", ObservedAt: now,
		Counters: core.MeshMetrics{TransitBytesTx: 999},
	}); err != nil {
		t.Fatal(err)
	}
	// A new owner on the same store archives the row above under :prev and
	// publishes its own — the restart path, exercised through the real writer
	// rather than a hand-written key.
	owner := core.NewCore(db, localNodeID(cfg), ledger.Card{}, 1, slog.Default(), config.ModelConfig{})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	owner.RunMeshMetricsSnapshot(ctx)

	mesh := selfMesh(t, h)
	prev, ok := mesh["previous"].(map[string]any)
	if !ok {
		t.Fatalf("previous missing after a restart: %v", mesh["previous"])
	}
	if prev["epoch"] != "e0" {
		t.Fatalf("previous epoch = %v, want e0", prev["epoch"])
	}
	counters, ok := prev["counters"].(map[string]any)
	if !ok || counters["transit_bytes_tx"] != float64(999) {
		t.Fatalf("previous counters = %v, want transit_bytes_tx 999", prev["counters"])
	}
}

func TestSelfMeshMalformedRowIsAbsent(t *testing.T) {
	h, cfg, db := newSelfMeshPanel(t)
	if err := core.SaveMeshSnapshot(db, core.MeshSnapshot{
		NodeID: localNodeID(cfg), Epoch: "e1", ObservedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE settings SET value = 'not json' WHERE key LIKE 'mesh_metrics:%'`); err != nil {
		t.Fatal(err)
	}

	code, out := doJSON(t, h, authedReq(http.MethodGet, "/api/self", nil))
	if code != http.StatusOK {
		t.Fatalf("GET /api/self status = %d, want 200 with a corrupt row", code)
	}
	if _, ok := out["mesh"]; ok {
		t.Fatalf("mesh present for a corrupt row: %v", out["mesh"])
	}
}
