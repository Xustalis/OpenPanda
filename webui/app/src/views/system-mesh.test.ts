// SPDX-License-Identifier: AGPL-3.0-or-later

import assert from 'node:assert/strict'
import { test } from 'node:test'
import { formatBytes, meshAgeSec, meshRestarted, punchRate } from './system-mesh.ts'
import type { MeshCounters } from '../api/client.ts'

const counters: MeshCounters = {
  transit_bytes_tx: 0,
  transit_bytes_rx: 0,
  transit_relayed: 0,
  transit_refused: 0,
  dir_rows_in: 0,
  dir_rows_out: 0,
  dir_pulls: 0,
  punch_attempts: 0,
  punch_success: 0,
  dial_check_ok: 0,
  dial_check_fail: 0,
}

test('formatBytes renders whole bytes and one-decimal binary units', () => {
  assert.equal(formatBytes(0), '0 B')
  assert.equal(formatBytes(512), '512 B')
  assert.equal(formatBytes(1536), '1.5 KiB')
  assert.equal(formatBytes(3 * 1024 * 1024), '3.0 MiB')
})

test('punchRate is null without attempts and a ratio otherwise', () => {
  assert.equal(punchRate(counters), null)
  assert.equal(punchRate({ ...counters, punch_attempts: 4, punch_success: 3 }), 0.75)
})

test('meshAgeSec counts seconds since the observation and never goes negative', () => {
  assert.equal(meshAgeSec(100, 130), 30)
  assert.equal(meshAgeSec(130, 100), 0)
})

test('meshRestarted needs a previous epoch to compare against', () => {
  assert.equal(meshRestarted('e2', 'e1'), true)
  assert.equal(meshRestarted('e1', 'e1'), false)
  assert.equal(meshRestarted('e1', ''), false)
})
