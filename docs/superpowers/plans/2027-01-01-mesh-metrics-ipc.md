# Daemon-to-panel mesh metrics IPC Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** the web console shows relay traffic, directory sync and hole-punch success from the daemon's live mesh counters, with a restart or a dead daemon shown as such rather than as zero traffic.

**Architecture:** the process that owns the node row writes a small JSON snapshot of `Core.MeshMetrics()` into the existing `settings` key/value table every 5 s when a counter changed; `GET /api/self` reads it and a new `MeshCard` in the System view renders it. No new endpoint, listener, credential or schema migration.

**Tech Stack:** Go 1.26.12 (`internal/core`, `webui/panel`), Preact + TypeScript (`webui/app`), SQLite via `modernc.org/sqlite`.

**Spec:** `docs/superpowers/specs/2027-01-01-mesh-metrics-ipc-design.md`

## Global Constraints

- Work on branch `feat/mesh-metrics-ipc` cut from `main`. Never commit to `main`.
- No new dependency, no schema migration, no new endpoint, listener or credential.
- New files start with `// SPDX-License-Identifier: AGPL-3.0-or-later` (Go) or the existing `// SPDX-License-Identifier: AGPL-3.0-or-later` line (TS).
- Run Go tests with `LC_ALL=C` — a localized git on this machine makes three `webui/panel` worktree_guard cases fail spuriously.
- Every new console string is a key in all five locale files (`de`, `en`, `es`, `ja`, `zh-CN`); `webui/app/src/i18n/parity.test.ts` must stay green.
- Commit messages: English imperative, no AI attribution trailers or footers.

## Review Focus

- **Daemon and sidecar on one node.** Only the identity-lock owner carries mesh traffic; a borrowed engine's counters are structurally zero. A borrowed core must publish nothing, or the console shows a healthy zero-traffic mesh.
- **Daemon restart.** Counters restart from zero under a new epoch. The previous run's final totals must survive, and the console must name the restart instead of implying traffic collapsed.
- **Daemon stopped, panel still serving.** The row ages. The console shows stale plus the observation time, never zeros presented as current.
- **Node that never meshed, or no row yet.** `mesh` is absent and the card says there is no mesh owner; it must not render a zero table.
- **Truncated or hand-edited row.** A malformed `settings` value is treated as absent, not as a 500 from `/api/self`.

---

### Task 1: snapshot writer and reader in `internal/core`

**Files:**
- Create: `internal/core/meshmetrics_snapshot.go`
- Create: `internal/core/meshmetrics_snapshot_test.go`
- Modify: `internal/core/core.go` (Core struct fields, `NewCore` init)
- Modify: `cmd/panda/main.go` (start the loop beside the daemon heartbeat, ~line 931)
- Modify: `internal/askengine/askengine.go` (start the loop beside `askengine: heartbeat`, ~line 1704)

**Interfaces:**
- Consumes: `Core.MeshMetrics()`, `Core.OwnsNodeRow()`, `Core.nodeID`, `Core.db`, `Core.logger`, the `settings(key TEXT PRIMARY KEY, value TEXT NOT NULL)` table.
- Produces (used by Task 2):

```go
type MeshSnapshot struct {
	NodeID     string      `json:"node_id"`
	Epoch      string      `json:"epoch"`
	PID        int         `json:"pid"`
	StartedAt  int64       `json:"started_at"`
	ObservedAt int64       `json:"observed_at"`
	Counters   MeshMetrics `json:"counters"`
}

func SaveMeshSnapshot(db *sql.DB, s MeshSnapshot) error
func ReadMeshSnapshot(db *sql.DB, nodeID string) (MeshSnapshot, bool, error)
func ReadPrevMeshSnapshot(db *sql.DB, nodeID string) (MeshSnapshot, bool, error)
func (c *Core) RunMeshMetricsSnapshot(ctx context.Context)
```

Keys are `mesh_metrics:<nodeID>` and `mesh_metrics:<nodeID>:prev`. `meshSnapshotInterval` is a package var (5 s) so tests can shorten it. The epoch is 16 random bytes as hex, minted once per Core on its first write; `StartedAt` is the Core's construction time in unix seconds.

- [ ] **Step 1: Write the failing tests** in `internal/core/meshmetrics_snapshot_test.go`, package `core`, using `testdb.Open(t)` and `NewCore(db, "node-a", ledger.Card{}, 1, slog.Default(), config.ModelConfig{})`:

```go
func TestMeshSnapshotRoundTrip(t *testing.T)      // bump c.mesh.transitTxBytes by 123, writeMeshSnapshot(now), ReadMeshSnapshot → counters, node id, epoch non-empty, observed_at == now.Unix()
func TestMeshSnapshotSkipsUnchangedWrite(t *testing.T) // write twice with unchanged counters and a later `now`; observed_at in the row is still the first write's
func TestMeshSnapshotBorrowedRowWritesNothing(t *testing.T) // c.SetOwnsNodeRow(false); RunMeshMetricsSnapshot(ctx with 100 ms timeout); ReadMeshSnapshot → ok == false
func TestMeshSnapshotEpochChangeKeepsPrevious(t *testing.T) // core A writes 10 bytes; core B on the same db writes 3; current row has B's epoch and 3; ReadPrevMeshSnapshot has A's epoch and 10
func TestMeshSnapshotLoopWritesOnTick(t *testing.T)  // meshSnapshotInterval = 10 * time.Millisecond; bump a counter; RunMeshMetricsSnapshot with a 200 ms ctx; row exists
func TestReadMeshSnapshotMalformedRowIsAbsent(t *testing.T) // INSERT a non-JSON value under the key; ReadMeshSnapshot → ok == false, err == nil
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `LC_ALL=C go test -run 'MeshSnapshot' ./internal/core/`
Expected: FAIL — `undefined: writeMeshSnapshot`, `undefined: SaveMeshSnapshot`.

- [ ] **Step 3: Implement `internal/core/meshmetrics_snapshot.go`**

- `SaveMeshSnapshot` upserts (`ON CONFLICT(key) DO UPDATE SET value = excluded.value`) the marshalled snapshot under `mesh_metrics:<nodeID>`.
- `ReadMeshSnapshot` / `ReadPrevMeshSnapshot` return `(zero, false, nil)` for `sql.ErrNoRows` and for a value that does not unmarshal; other query errors are returned.
- `writeMeshSnapshot(now time.Time) error` (unexported, mutex-guarded): build the snapshot; return early when `Counters` equals the last written value; on the process's first write, read the existing row and, when its epoch differs, `SaveMeshSnapshot` it under the `:prev` key before writing the current one.
- `RunMeshMetricsSnapshot(ctx)`: return immediately when `!c.OwnsNodeRow()`; otherwise tick on `meshSnapshotInterval` and call `writeMeshSnapshot(time.Now())`, logging write errors at debug.

Add to the `Core` struct: `meshSnapMu sync.Mutex`, `meshEpoch string`, `meshStartedAt int64`, `meshLastWritten MeshMetrics`, `meshSnapWrote bool`. Initialize `meshStartedAt: time.Now().Unix()` in `NewCore`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `LC_ALL=C go test -run 'MeshSnapshot' ./internal/core/`
Expected: PASS (6 tests).

- [ ] **Step 5: Start the loop in both owners**

`cmd/panda/main.go`, beside `guard.Go(logger, "daemon: heartbeat", …)`:

```go
guard.Go(logger, "daemon: mesh metrics snapshot", cancel, func() { coreNode.RunMeshMetricsSnapshot(ctx) })
```

`internal/askengine/askengine.go`, beside `e.goBG("askengine: heartbeat", …)` (inside the `ownsRow` branch):

```go
e.goBG("askengine: mesh metrics snapshot", func() { sched.RunMeshMetricsSnapshot(ownCtx) })
```

- [ ] **Step 6: Verify the wiring builds and the package suites pass**

Run: `LC_ALL=C go build ./... && LC_ALL=C go test ./internal/core/ ./internal/askengine/ ./cmd/panda/`
Expected: build succeeds, tests pass.

- [ ] **Step 7: Commit**

```bash
git add internal/core/meshmetrics_snapshot.go internal/core/meshmetrics_snapshot_test.go internal/core/core.go cmd/panda/main.go internal/askengine/askengine.go
git commit -m "feat(core): publish mesh counters as a settings snapshot"
```

---

### Task 2: `/api/self` carries the snapshot

**Files:**
- Modify: `webui/panel/self.go` (`selfJSON`, `getSelf`)
- Create: `webui/panel/self_mesh_test.go`

**Interfaces:**
- Consumes: `core.ReadMeshSnapshot`, `core.ReadPrevMeshSnapshot`, `core.SaveMeshSnapshot` from Task 1; `localNodeID(cfg)`; `h.db`.
- Produces (used by Task 3): the JSON shape

```json
"mesh": {"epoch":"…","pid":1234,"started_at":0,"observed_at":0,"stale":false,
         "counters":{"transit_bytes_tx":0,"transit_bytes_rx":0,"transit_relayed":0,"transit_refused":0,
                     "dir_rows_in":0,"dir_rows_out":0,"dir_pulls":0,"punch_attempts":0,"punch_success":0,
                     "dial_check_ok":0,"dial_check_fail":0},
         "previous":{"epoch":"…","started_at":0,"observed_at":0,"counters":{…}}}
```

`mesh` is omitted when there is no row. `previous` is omitted when there is no `:prev` row. `stale` is true when `now - observed_at` exceeds `meshStaleAfter` (30 s).

- [ ] **Step 1: Write the failing tests** in `webui/panel/self_mesh_test.go`, package `panel`, building the handler the way `newFsPanel` in `extras_test.go` does (`testdb.Open(t)`, `config.Default()`, `New(Deps{…})`) with `cfg.Node.Name = "node-a"`, then `doJSON(t, h, authedReq(http.MethodGet, "/api/self", nil))`:

```go
func TestSelfMeshAbsentWithoutRow(t *testing.T)        // response has no "mesh" key
func TestSelfMeshCarriesCounters(t *testing.T)          // SaveMeshSnapshot(db, core.MeshSnapshot{NodeID: localNodeID(cfg), Epoch: "e1", ObservedAt: now, Counters: core.MeshMetrics{TransitBytesTx: 4096, PunchAttempts: 4, PunchSuccess: 3}}); mesh.stale == false, counters match
func TestSelfMeshStaleWhenOld(t *testing.T)             // ObservedAt = now - 120 → mesh.stale == true
func TestSelfMeshIncludesPrevious(t *testing.T)         // a :prev row → mesh.previous.epoch == "e0"
func TestSelfMeshMalformedRowIsAbsent(t *testing.T)     // garbage value under the key → 200, no "mesh" key
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `LC_ALL=C go test -run 'TestSelfMesh' ./webui/panel/`
Expected: FAIL — the `mesh` key is missing from the response.

- [ ] **Step 3: Implement** in `webui/panel/self.go`: add `Mesh *meshJSON \`json:"mesh,omitempty"\`` to `selfJSON`; add `meshJSON` and `meshPreviousJSON`; in `getSelf`, after `out.NodeID` is known, when `h.db != nil && out.NodeID != ""` read the current row (ignoring read errors — the field degrades to absent) and, when present, the `:prev` row; compute `Stale` from `meshStaleAfter`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `LC_ALL=C go test -run 'TestSelfMesh' ./webui/panel/`
Expected: PASS (5 tests).

- [ ] **Step 5: Commit**

```bash
git add webui/panel/self.go webui/panel/self_mesh_test.go
git commit -m "feat(panel): expose the mesh counters snapshot on /api/self"
```

---

### Task 3: console `MeshCard`

**Files:**
- Modify: `webui/app/src/api/client.ts` (`SelfInfo` gains `mesh?: MeshInfo`; new exported `MeshInfo`, `MeshPrevious`)
- Create: `webui/app/src/views/system-mesh.tsx`
- Create: `webui/app/src/views/system-mesh.test.ts`
- Modify: `webui/app/src/views/system.tsx` (render `<MeshCard />` inside the `system.metrics` block)
- Modify: `webui/app/src/i18n/{de,en,es,ja,zh-CN}.ts`

**Interfaces:**
- Consumes: `api.self()` (`SelfInfo`), `useVisibleInterval` from `../hooks`, `t` from `../i18n`.
- Produces: `MeshCard` (default-exported from `system-mesh.tsx`) and the pure helpers `formatBytes(n: number): string`, `punchRate(c: MeshInfo['counters']): number | null`, `meshAgeSec(observedAt: number, now: number): number`, `meshRestarted(current: string, lastSeen: string): boolean`.

- [ ] **Step 1: Write the failing test** in `webui/app/src/views/system-mesh.test.ts`:

```ts
import { formatBytes, punchRate, meshAgeSec, meshRestarted } from './system-mesh'

// formatBytes(0) === '0 B'; formatBytes(1536) === '1.5 KiB'; formatBytes(3 * 1024 * 1024) === '3.0 MiB'
// punchRate({punch_attempts: 4, punch_success: 3, …}) === 0.75; punchRate with 0 attempts === null
// meshAgeSec(100, 130) === 30
// meshRestarted('e2', 'e1') === true; meshRestarted('e1', 'e1') === false; meshRestarted('e1', '') === false
```

- [ ] **Step 2: Run the test to verify it fails**

Run: `cd webui/app && npx vitest run src/views/system-mesh.test.ts` (or the project's unit-test command from `webui/app/package.json`)
Expected: FAIL — module `./system-mesh` not found.

- [ ] **Step 3: Implement `system-mesh.tsx`**

- Pure helpers as specified above; `punchRate` returns `null` when `punch_attempts` is 0.
- `MeshCard`: `useState` for the snapshot and the last epoch seen; `useVisibleInterval` every 5000 ms calls `api.self()` and stores `data.mesh`; when `mesh` is null render `t('system.meshNone')`; otherwise render four rows — relay (`formatBytes(transit_bytes_tx)` / `formatBytes(transit_bytes_rx)`, relayed, refused), directory (rows in, rows out, pulls), punch (attempts, success rate as a percentage or `—` when `punchRate` is null), dial_check (ok, fail) — plus a footer line with `t('system.meshObserved', { n })`, a warning line when `stale`, and when `meshRestarted(mesh.epoch, lastEpoch)` a line `t('system.meshRestarted', { t })` followed by the previous run's relay totals when `previous` is present.
- `system.tsx`: `<MeshCard />` directly under `<h2 class="block-title">{t('system.metrics')}</h2>`.
- `client.ts`: `MeshInfo` mirrors the Task 2 JSON; `SelfInfo` gains `mesh?: MeshInfo`.
- i18n keys, all five locales: `system.meshTitle`, `system.meshRelay`, `system.meshDir`, `system.meshPunch`, `system.meshDial`, `system.meshObserved`, `system.meshStale`, `system.meshRestarted`, `system.meshPrevious`, `system.meshNone`.

- [ ] **Step 4: Run the web checks**

Run: `make web-gate`
Expected: typecheck clean, all unit tests pass including the new one and `parity.test.ts`, `vite build` succeeds.

- [ ] **Step 5: Commit**

```bash
git add webui/app/src/api/client.ts webui/app/src/views/system-mesh.tsx webui/app/src/views/system-mesh.test.ts webui/app/src/views/system.tsx webui/app/src/i18n
git commit -m "feat(webui): render mesh counters in the system view"
```

---

### Task 4: docs, gate, PR

**Files:**
- Modify: `docs/status.md` (drop daemon-to-panel mesh metrics IPC from the not-done list; update the mesh metrics row)
- Modify: `CLAUDE.md` (one Cross-artifact contracts line for the `mesh_metrics:<node_id>` settings key: written by `internal/core`, read by `webui/panel`)

**Interfaces:** none.

- [ ] **Step 1: Update `docs/status.md` and `CLAUDE.md`**, then run `sh scripts/check-docs.sh`.
- [ ] **Step 2: Run the full gate**

Run: `make gate` then `make web-gate`, then the four TUI PTY targets (`make tui-pty-test tui-pty-exit-test tui-pty-side-test tui-pty-sidebar-test`).
Expected: all green. Paste the real output into the PR body.

- [ ] **Step 3: Commit, push, open the PR**

```bash
git add docs/status.md CLAUDE.md docs/superpowers
git commit -m "docs: record mesh metrics IPC as shipped"
git push -u origin feat/mesh-metrics-ipc
gh pr create --base main --head feat/mesh-metrics-ipc --title "feat: daemon-to-panel mesh metrics IPC" --body "Closes #147 …"
```

- [ ] **Step 4: Merge and close** — after the required checks are green, `gh pr merge --squash --delete-branch`, then comment on #147 with what landed and close it.
