// SPDX-License-Identifier: AGPL-3.0-or-later

import test from 'node:test'
import assert from 'node:assert/strict'
import {
  resolvePartnerViewportMode,
  sortSessionsForSidebar,
  stepScrollDamping,
  visibleTurnsForMode,
  type QuietPresenceSession,
  type QuietPresenceTurn,
} from './quiet-presence.ts'

const sampleTurns: QuietPresenceTurn[] = [
  { id: 't1', role: 'user', text: 'private prompt from yesterday' },
  { id: 't2', role: 'assistant', text: 'earlier reply' },
  { id: 't3', role: 'assistant', text: '听阿墨说周六的比赛改到下午了，要联动改期吗？', source_name: '阿墨' },
]

test('TestQuietPresenceShowsNoHistory: renders zero history turns when unread_count == 0', () => {
  const sess: QuietPresenceSession = { id: 's-main', kind: 'primary_partner', unread_count: 0 }
  const mode = resolvePartnerViewportMode(sess, false)
  assert.equal(mode, 'quiet_presence')
  assert.deepEqual(visibleTurnsForMode(sampleTurns, mode), [])
})

test('TestSingleUnreadShowsOnlyThatMessage: renders only the single latest proactive message', () => {
  const sess: QuietPresenceSession = { id: 's-main', kind: 'primary_partner', unread_count: 1, initiated_by: 'panda' }
  const mode = resolvePartnerViewportMode(sess, false)
  assert.equal(mode, 'proactive_arrival')
  const visible = visibleTurnsForMode(sampleTurns, mode)
  assert.equal(visible.length, 1)
  assert.equal(visible[0]?.id, 't3')
})

test('TestScrollUpRevealsHistory: reveals history only after two upward scrolls > 40px', () => {
  let st = { consecutiveUpCount: 0, revealed: false }
  st = stepScrollDamping(st, 25)
  assert.equal(st.revealed, false)
  st = stepScrollDamping(st, 50)
  assert.equal(st.revealed, false)
  st = stepScrollDamping(st, 45)
  assert.equal(st.revealed, true)

  const sess: QuietPresenceSession = { id: 's-main', kind: 'primary_partner', unread_count: 0 }
  const mode = resolvePartnerViewportMode(sess, st.revealed)
  assert.equal(mode, 'history_revealed')
  assert.equal(visibleTurnsForMode(sampleTurns, mode).length, 3)
})

test('TestPrimaryPartnerPinnedToTop: pins primary_partner above pinned and recent work threads', () => {
  const sorted = sortSessionsForSidebar([
    { id: 'w1', kind: 'work_thread', pinned: true, updated_at: '2026-12-13T12:00:00Z' },
    { id: 'p1', kind: 'primary_partner', pinned: false, updated_at: '2026-12-12T08:00:00Z' },
    { id: 'w2', kind: 'work_thread', pinned: false, updated_at: '2026-12-13T13:00:00Z' },
  ])
  assert.equal(sorted[0]?.id, 'p1')
})

test('TestNewChatKeepsExistingSplash: null session renders existing new_chat_splash', () => {
  assert.equal(resolvePartnerViewportMode(null, false), 'new_chat_splash')
})
