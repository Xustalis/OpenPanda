// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import {
  addSlot,
  downgradeNote,
  emptySlot,
  levelOptions,
  removeSlot,
  toRequest,
  toggleAction,
  updateSlot,
  validateSlots,
  type AutonomySlot,
} from './autonomy-settings.ts'

const granted = ['fs.write.worktree', 'test.run']

function slot(patch: Partial<AutonomySlot> = {}): AutonomySlot {
  return { ...emptySlot('code_fix'), ...patch }
}

describe('autonomy schedule form', () => {
  it('adds a slot for a purpose once and removes it again', () => {
    const first = addSlot([], 'code_fix')
    assert.equal(first.length, 1)
    assert.equal(first[0]?.purpose, 'code_fix')
    assert.equal(first[0]?.level, 'draft')
    const again = addSlot(first, 'code_fix')
    assert.equal(again.length, 1, 'a purpose is configured once')
    const other = addSlot(again, 'research')
    assert.deepEqual(other.map((s) => s.purpose), ['code_fix', 'research'])
    assert.deepEqual(removeSlot(other, 0).map((s) => s.purpose), ['research'])
  })

  it('updates one slot without touching the others', () => {
    const slots = [slot(), slot({ purpose: 'research' })]
    const next = updateSlot(slots, 1, { bucket: 'organize', daily_limit_tokens: 20000 })
    assert.equal(next[1]?.bucket, 'organize')
    assert.equal(next[1]?.daily_limit_tokens, 20000)
    assert.equal(next[0]?.bucket, slots[0]?.bucket)
    assert.notEqual(next, slots)
  })

  it('toggles action classes without mutating the input list', () => {
    const initial = ['browser.read']
    const added = toggleAction(initial, 'test.run')
    assert.deepEqual(added, ['browser.read', 'test.run'])
    assert.deepEqual(initial, ['browser.read'])
    assert.deepEqual(toggleAction(added, 'browser.read'), ['test.run'])
  })

  it('offers execute only when the slot has actions and every one of them is granted', () => {
    const none = levelOptions(slot(), granted)
    assert.equal(none.find((o) => o.level === 'execute')?.enabled, false)
    const ungranted = levelOptions(slot({ allowed_actions: ['fs.write.worktree', 'mail.send'] }), granted)
    assert.equal(ungranted.find((o) => o.level === 'execute')?.enabled, false)
    const partial = levelOptions(slot({ allowed_actions: ['fs.write.worktree'] }), [])
    assert.equal(partial.find((o) => o.level === 'execute')?.enabled, false)
    const full = levelOptions(slot({ allowed_actions: ['fs.write.worktree', 'test.run'] }), granted)
    assert.equal(full.find((o) => o.level === 'execute')?.enabled, true)
    for (const options of [none, ungranted, partial, full]) {
      assert.equal(options.find((o) => o.level === 'draft')?.enabled, true)
      assert.equal(options.find((o) => o.level === 'enqueue')?.enabled, true)
      assert.equal(options.length, 3)
    }
  })

  it('says why an execute slot will only draft', () => {
    assert.equal(downgradeNote(slot({ level: 'execute', allowed_actions: ['fs.write.worktree'] }), []), 'autonomy.downgrade.missing_grant')
    assert.equal(downgradeNote(slot({ level: 'execute', allowed_actions: ['test.run'] }), granted), null)
    assert.equal(downgradeNote(slot({ level: 'enqueue', allowed_actions: ['mail.send'] }), []), null)
  })

  it('reports every slot that cannot be saved', () => {
    assert.deepEqual(validateSlots([slot({ level: 'execute', allowed_actions: ['test.run'], bucket: 'work', active_hours: '09:00-23:00' })]), [])
    const problems = validateSlots([
      slot({ purpose: 'do_everything' }),
      slot({ level: 'sandbox' }),
      slot({ bucket: 'foreground' }),
      slot({ allowed_actions: ['rm.rf'] }),
      slot({ active_hours: '9am-11pm' }),
      slot({ daily_limit_tokens: -1 }),
    ])
    assert.equal(problems.length, 6)
  })

  it('sends only what the server owns', () => {
    const state = {
      enabled: true,
      slots: [slot({
        level: 'execute', allowed_actions: ['test.run'], bucket: 'work',
        effective_level: 'draft', missing_grants: ['test.run'],
      })],
    }
    assert.deepEqual(toRequest(state), {
      slots: [{
        purpose: 'code_fix', model: '', level: 'execute', allowed_actions: ['test.run'],
        bucket: 'work', daily_limit_tokens: 0, active_hours: '',
      }],
    })
  })
})
