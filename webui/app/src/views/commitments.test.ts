// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { availableActions, directionLabel, statusLabel } from './commitments.ts'

describe('commitment ledger view', () => {
  it('maps directions to i18n keys', () => {
    assert.equal(directionLabel('i_owe'), 'commitments.directionIOwe')
    assert.equal(directionLabel('they_owe'), 'commitments.directionTheyOwe')
    assert.equal(directionLabel(undefined), 'commitments.directionIOwe')
  })

  it('maps every status to a distinct i18n key', () => {
    const keys = ['proposed', 'draft', 'confirmed', 'waiting_other', 'overdue', 'fulfilled', 'cancelled', 'dismissed'].map(statusLabel)
    for (const k of keys) assert.ok(k.startsWith('commitments.status'))
    assert.equal(new Set(keys).size, keys.length)
    assert.equal(statusLabel('unknown'), 'unknown')
  })

  it('offers confirm/dismiss/cancel for proposed and confirm/cancel for draft', () => {
    assert.deepEqual(availableActions({ status: 'proposed' }), ['confirm', 'dismiss', 'cancel'])
    assert.deepEqual(availableActions({ status: 'draft' }), ['confirm', 'cancel'])
  })

  it('offers waiting/fulfill/cancel for confirmed and fulfill/cancel for waiting_other and overdue', () => {
    assert.deepEqual(availableActions({ status: 'confirmed' }), ['waiting', 'fulfill', 'cancel'])
    assert.deepEqual(availableActions({ status: 'waiting_other' }), ['fulfill', 'cancel'])
    assert.deepEqual(availableActions({ status: 'overdue' }), ['fulfill', 'cancel'])
  })

  it('offers no actions for terminal states', () => {
    for (const s of ['fulfilled', 'cancelled', 'dismissed']) {
      assert.deepEqual(availableActions({ status: s }), [])
    }
  })
})
