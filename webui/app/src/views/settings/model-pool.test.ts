// SPDX-License-Identifier: AGPL-3.0-or-later

import test from 'node:test'
import assert from 'node:assert/strict'
import {
  SEMANTIC_SLOTS,
  parsePoolMembers,
  budgetCutHint,
  defaultTempo,
  groupPoolMembers,
  tempoHint,
} from './model-pool.ts'

test('TestTempoSelectorDefaultsOff: defaults to off with 0 Token hint', () => {
  const t = defaultTempo()
  assert.equal(t, 'off')
  assert.equal(tempoHint(t), '0 Token')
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

test('TestPoolEditorShowsBudgetCutHint: background pool with cap displays sleep-without-fallback hint', () => {
  const hint = budgetCutHint('background', {
    members: [{ model: 'mimo-free', weight: 100 }],
    strategy: 'weighted',
    daily_limit_tokens: 100000,
  })
  assert.match(hint, /超预算立即休眠，不回退贵模型/)
})

test('preserves provider tags and capabilities when changing a weight', () => {
  const members = [{model: 'local:7b', capabilities: ['vision']}]
  assert.deepEqual(parsePoolMembers('local:7b:90, other:latest', members), [{...members[0], weight: 90}, {model: 'other:latest'}])
})
