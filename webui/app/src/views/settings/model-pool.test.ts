// SPDX-License-Identifier: AGPL-3.0-or-later

import test from 'node:test'
import assert from 'node:assert/strict'
import {
  SEMANTIC_SLOTS,
  parsePoolMembers,
  defaultTempo,
  groupPoolMembers,
} from './model-pool.ts'

test('TestTempoSelectorDefaultsOff: defaults to off', () => {
  assert.equal(defaultTempo(), 'off')
})

test('TestPoolEditorGroupsMembers: groups two weighted models into background pool', () => {
  const pools = groupPoolMembers(
    {},
    'background',
    [
      { model: 'mimo-free', weight: 80 },
      { model: 'ollama-local', weight: 20 },
    ],
    'weighted',
    500000,
  )
  assert.equal(pools.background?.members.length, 2)
  assert.equal(pools.background?.members[0]?.weight, 80)
  assert.equal(pools.background?.members[1]?.weight, 20)
  assert.equal(SEMANTIC_SLOTS.length, 6)
})

test('preserves provider tags and capabilities when changing a weight', () => {
  const members = [{model: 'local:7b', capabilities: ['vision']}]
  assert.deepEqual(parsePoolMembers('local:7b:90, other:latest', members), [{...members[0], weight: 90}, {model: 'other:latest'}])
})
