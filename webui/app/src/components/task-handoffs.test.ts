// SPDX-License-Identifier: AGPL-3.0-or-later

import assert from 'node:assert/strict'
import { test } from 'node:test'
import { taskHandoffs } from './task-handoffs.ts'

test('handoff history only renders structured observations and device names', () => {
  const event = { ts: 3, type: 'agent_fallback', data: 'broken' }
  const base = { from: 'codex', to: 'opencode' }
  const records = taskHandoffs([
    event,
    { ...event, data: JSON.stringify({ ...base, reason: 'private error', files_changed: ['private'] }) },
    { ...event, data: JSON.stringify({ ...base, attempt_id: 'a', executor_id: 'laptop', reason: 'stagnation',
      files_changed: ['scene.svg', 'removed', '.private', '../private'], missing: ['removed', 'private'],
      checks: [{ command: 'go test', failed: true }, { command: 'make test private', failed: false },
        { command: 'npm test' }, null], files_truncated: true }) },
    { ...event, type: 'retry', data: '{"target":"office@private","attempt_id":"b","reason":"user_device_handoff"}' },
    { ...event, type: 'retry', data: '{"target":"private","reason":"other"}' },
  ])
  assert.deepEqual(records.map(r => r.reason), ['route', 'stalled', 'device'])
  assert.equal(records[2]?.to, 'office')
  assert.deepEqual(records[1]?.files, ['scene.svg', 'removed'])
  assert.deepEqual(records[1]?.missing, ['removed'])
  assert.deepEqual(records[1]?.checks, [{ command: 'go test', failed: true }])
  assert.equal(records[1]?.partial, true)
  assert.ok(!JSON.stringify(records).includes('private'))
})
