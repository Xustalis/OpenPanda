// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { memoryChanges, plainEntry, withoutEntry } from './memory-notes.ts'

const act = (name: string, input: unknown, status = 'success') =>
  ({ id: `${name}-1`, sequence: 1, round: 1, name, status, input, started_at: 0 })

describe('memory notes', () => {
  it('lists only successful memory writes', () => {
    const list = memoryChanges([
      act('memory_read', {}),
      act('memory_add', { target: 'user', entry: '用户不吃香菜', category: 'preference', key: 'preference.food' }),
      act('memory_add', { target: 'user', entry: 'x' }, 'failed'),
      act('workspace_read', {}),
    ])
    assert.equal(list.length, 1)
    assert.equal(list[0]!.text, '用户不吃香菜')
    assert.deepEqual(list[0]!.undo, { file: 'user', entry: '用户不吃香菜' })
  })

  it('accepts a JSON-string input and offers no undo for replace, remove or project', () => {
    const list = memoryChanges([
      act('memory_replace', JSON.stringify({ target: 'user', old: 'a', new: '[fact:identity:user.name] 用户叫小明' })),
      act('memory_remove', { target: 'memory', old: '旧环境' }),
      act('memory_add', { target: 'project', entry: '后端无状态' }),
    ])
    assert.deepEqual(list.map(c => c.verb), ['replace', 'remove', 'add'])
    assert.equal(list[0]!.text, '用户叫小明')
    assert.ok(list.every(c => c.undo === undefined))
  })

  it('strips the fact header for display', () => {
    assert.equal(plainEntry('[fact:preference:preference.theme] 偏好深色'), '偏好深色')
  })

  it('undo removes exactly one matching entry', () => {
    const file = ['[fact:identity:user.name] 用户叫小明', '[fact:preference:preference.food] 用户不吃香菜'].join('\n§\n')
    assert.equal(withoutEntry(file, '用户不吃香菜'), '[fact:identity:user.name] 用户叫小明')
    assert.equal(withoutEntry(file, '不存在'), null)
    // Substring-only neighbors are NOT touched; only true duplicate exact entries return null.
    assert.equal(
      withoutEntry(file + '\n§\n重复 用户叫小明', '用户叫小明'),
      '[fact:preference:preference.food] 用户不吃香菜\n§\n重复 用户叫小明',
    )
    assert.equal(withoutEntry(file + '\n§\n用户叫小明', '用户叫小明'), null)
  })
})
