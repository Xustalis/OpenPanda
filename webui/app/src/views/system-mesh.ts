// SPDX-License-Identifier: AGPL-3.0-or-later

// Pure helpers behind the System view's mesh card. They live in a .ts module
// (no JSX) so the node test runner can import them without a transform.

import type { MeshCounters, MeshInfo } from '../api/client.ts'

const UNITS = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']

/** Human size for a byte counter: whole bytes below 1 KiB, one decimal above.
 *  The counters are monotonic totals, so a negative or non-finite value is a
 *  decode artefact rather than a number to render. */
export function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return '0 B'
  let v = n
  let u = 0
  while (v >= 1024 && u < UNITS.length - 1) {
    v /= 1024
    u++
  }
  return u === 0 ? `${Math.round(v)} B` : `${v.toFixed(1)} ${UNITS[u]}`
}

/** Share of hole-punch attempts that opened a pinhole, or null when nothing
 *  has been attempted — "0%" and "never tried" are different answers. */
export function punchRate(c: MeshCounters): number | null {
  if (c.punch_attempts <= 0) return null
  return c.punch_success / c.punch_attempts
}

/** Seconds since the snapshot was written, floored at zero: a host clock that
 *  jumped backwards must not render "observed -5s ago". */
export function meshAgeSec(observedAt: number, now: number): number {
  return Math.max(0, now - observedAt)
}

/** True when the owner publishing now is not the one seen last time. The
 *  first poll has nothing to compare against and is not a restart. */
export function meshRestarted(current: string, lastSeen: string): boolean {
  return lastSeen !== '' && current !== lastSeen
}

/** How long the card keeps trusting a snapshot after its last successful
 *  poll. The server marks a snapshot stale on the same threshold; this is the
 *  client half, for the failure the server cannot see — the console's own
 *  polls failing or hanging, which would otherwise leave the age line frozen
 *  at "5s ago" for as long as the failure lasts. */
export const meshPollStaleSec = 30

/** What the card shows for a snapshot, given the poll clock: how old the
 *  counters are, whether to call them stale, and whether the last refresh
 *  failed. `lastOkSec` is when a poll last succeeded, `nowSec` the current
 *  poll clock — both in unix seconds. */
export function meshDisplay(
  mesh: MeshInfo,
  lastOkSec: number,
  nowSec: number,
  pollFailed: boolean,
): { ageSec: number; stale: boolean; pollFailed: boolean } {
  return {
    ageSec: meshAgeSec(mesh.observed_at, nowSec),
    stale: mesh.stale || nowSec - lastOkSec > meshPollStaleSec,
    pollFailed,
  }
}
