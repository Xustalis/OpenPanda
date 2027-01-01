# Daemon-to-panel mesh metrics IPC (#147)

Date: 2027-01-01. Issue: Xustalis/OpenPanda#147.

## Intent

The console should show relay traffic, directory sync and hole-punch success
from the daemon's live counters. Today `Core.MeshMetrics()`
(`internal/core/meshmetrics.go`) exposes eleven monotonic counters and nothing
reads them: the panel is a separate process that shares the SQLite store with
the daemon, not its memory, so `/api/self` has no mesh source.

## Goals

- The panel renders transit bytes (tx/rx), relayed/refused frames, directory
  rows in/out and pulls, punch attempts with success rate, and dial_check
  ok/fail.
- A daemon restart reads as a restart (new epoch, counters since), never as
  traffic dropping to zero.
- A snapshot whose owner is gone is shown as stale with its observation time,
  never as a healthy zero-traffic mesh.
- No new endpoint, listener or credential.

## Non-goals

- No time series. The counters are monotonic; the console derives rates by
  subtracting two polls.
- No change to the counters themselves.
- No general daemon-to-panel RPC channel.
- `panda metrics` is not extended.

## Constraints

- One process per node identity carries mesh traffic: the identity lock
  decides. A borrowed engine (`Core.OwnsNodeRow() == false`) has structurally
  zero counters, so only the row owner may write a snapshot.
- The panel must keep working when no daemon runs at all (sidecar-only node),
  and when the daemon stops while the panel keeps serving.
- Cross-platform: no unix socket / named pipe plumbing.
- Console strings go through `webui/app/src/i18n/` in all five locales; the
  parity test must stay green.

## Approaches

1. **Persisted snapshot in the shared store (picked).** The row owner writes a
   small JSON snapshot into the `settings` key/value table; the panel reads it
   inside `GET /api/self`. No schema migration, no listener, no new
   credential. Lag is bounded by the write interval.
2. **Live IPC over a loopback socket or named pipe.** Rejected: it adds a
   second listener that needs its own authentication, cross-platform pipe
   plumbing, and reconnect handling after a panel restart. That is the
   attack-surface widening the issue rules out.
3. **A new `GET /api/mesh` route on the panel.** Rejected in favour of
   extending `/api/self`: same authentication, but literally a new endpoint,
   and `/api/self` already answers "this node's own runtime status" —
   `panda metrics --runtime` already points operators there.

## Design

### Snapshot

Key `mesh_metrics:<node_id>` in `settings`, value is JSON:

    {"node_id":"…","epoch":"<128-bit hex>","pid":1234,
     "started_at":<unix>,"observed_at":<unix>,
     "counters":{"transit_bytes_tx":0,"transit_bytes_rx":0,"transit_relayed":0,
                 "transit_refused":0,"dir_rows_in":0,"dir_rows_out":0,"dir_pulls":0,
                 "punch_attempts":0,"punch_success":0,"dial_check_ok":0,"dial_check_fail":0}}

`epoch` is minted once per process that owns the row. On the first write of a
process, an existing row for the same node is moved to
`mesh_metrics:<node_id>:prev` before the new one is written, so the previous
run's final totals survive a restart.

### Writer

`Core.RunMeshMetricsSnapshot(ctx)` in `internal/core/meshmetrics.go`:

- returns immediately when `!c.OwnsNodeRow()`;
- ticks every 5 s and upserts only when any counter differs from the last
  written value, so an idle node produces no writes;
- records `observed_at` at write time.

Started from `cmd/panda/main.go` beside the daemon heartbeat, and from
`internal/askengine` where mesh duties start (`e.meshNode && sched.OwnsNodeRow()`).

### Reader

`getSelf` (`webui/panel/self.go`) gains an optional `mesh` object:

    {"epoch":"…","started_at":…,"observed_at":…,"stale":false,
     "counters":{…},"previous":{"epoch":"…","started_at":…,"observed_at":…,"counters":{…}}}

`stale` is true when `now - observed_at` exceeds 30 s (six write intervals).
`mesh` is null when no row exists. `previous` is omitted when there is none.

### Console

A `MeshCard` in the System view's metrics block
(`webui/app/src/views/system.tsx`), polling `/api/self` every 5 s while the
page is mounted:

- relay bytes tx/rx as human sizes, relayed and refused counts;
- directory rows in/out and pulls;
- punch attempts and success rate;
- dial_check ok/fail;
- "observed N s ago", plus a warning line when `stale`;
- when the epoch differs from the previous poll, one line naming the restart
  time and the previous run's totals;
- when `mesh` is null, "no mesh owner on this node" rather than zeros.

New keys under `system.mesh*` in `de/en/es/ja/zh-CN`.

### Docs

- `docs/status.md`: drop daemon-to-panel mesh metrics IPC from the not-done
  list and update the mesh metrics row.
- `CLAUDE.md`: one line under Cross-artifact contracts for the
  `mesh_metrics:<node_id>` key (written by `internal/core`, read by
  `webui/panel`).

## Tests

- `internal/core`: round trip; no write when counters are unchanged; a
  borrowed row writes nothing; an epoch change preserves the previous row.
- `webui/panel`: `/api/self` carries `mesh`; `stale` is true for an old
  `observed_at`; `mesh` is absent with no row.
- `webui/app`: i18n parity stays green; a unit test for the card's stale and
  restart branches.

## Done-when mapping

| Issue criterion | How it is met |
| --- | --- |
| Panel renders relay bytes, directory sync and punch success from live counters | `MeshCard` over `/api/self`, at most 5 s behind the daemon |
| A daemon restart does not zero the panel to a misleading state | epoch + `:prev` row + restart line; stale state is labelled, never zeros |
| Exposed without a new authenticated endpoint that widens the attack surface | extends `GET /api/self`; no listener, no credential |

## Left to the builder

Exact key and JSON field names, card layout, poll interval, whether the
`:prev` row is pruned after N restarts.
