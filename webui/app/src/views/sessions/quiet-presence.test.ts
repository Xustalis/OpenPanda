// SPDX-License-Identifier: AGPL-3.0-or-later

import test from 'node:test'
import assert from 'node:assert/strict'
import {
  activeUnreadProactiveTurns,
  latestInitiativeKey,
  partnerSchedule,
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
  { id: 't3', idempotency_key: 'proactive:cal:test', role: 'assistant', text: '听阿墨说周六的比赛改到下午了，要联动改期吗？', source_name: '阿墨' },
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

test('stale unread counters cannot expose a user prompt or an ordinary answer', () => {
  for (const turn of sampleTurns.slice(0, 2)) assert.deepEqual(visibleTurnsForMode([turn], 'proactive_arrival'), [])
})

test('Read boundary ignores user input and ordinary assistant replies', () => {
  assert.equal(latestInitiativeKey(sampleTurns.slice(0, 2)), undefined)
  assert.equal(latestInitiativeKey([...sampleTurns, { role: 'user', idempotency_key: 'proactive:cal:ignored' },
    { role: 'assistant', idempotency_key: 'ask:other:reply' }]), 'proactive:cal:test')
})

test('stale reminders, greetings and peer messages cannot mutate another schedule', () => {
  const event = {delivery_key: 'proactive:cal:test', status: 'active', bundle_id: 'today', start_at: '2030-01-01T00:00:00Z', node_kind: 'event', kind: 'human_block'}
  const msg = {...sampleTurns[2]!, ref: 'old'}
  assert.equal(partnerSchedule([event], msg, 0), null)
  assert.equal(partnerSchedule([event], {...msg, ref:'today'}, 0), event)
  assert.equal(partnerSchedule([event], {...msg, idempotency_key: 'partner:icebreaker'}, 0), null)
  assert.equal(partnerSchedule([event], {...msg, ref:'today', idempotency_key:'proactive:cal:test:r2'}, 0), null)
  assert.equal(partnerSchedule([event], null, 0), event)
})

test('activeUnreadProactiveTurns returns newest-first unread non-snoozed proactive turns only', () => {
  const turns: QuietPresenceTurn[] = [
    { id: 'u1', role: 'user', text: 'hello' },
    { id: 'p1', role: 'assistant', text: 'first', idempotency_key: 'proactive:briefing:1', category: 'briefing' },
    { id: 'p2', role: 'assistant', text: 'snoozed', idempotency_key: 'proactive:card:2', snoozed_until: 2000 },
    { id: 'a1', role: 'assistant', text: 'normal reply' },
    { id: 'p3', role: 'assistant', text: 'urgent event', idempotency_key: 'proactive:cal:3', urgency: 'urgent' },
  ]
  const active = activeUnreadProactiveTurns(turns, 3, 1000)
  assert.deepEqual(active.map(t => t.id), ['p3', 'p1'])
  assert.deepEqual(activeUnreadProactiveTurns(turns, 0, 1000), [])
  const afterWake = activeUnreadProactiveTurns(turns, 3, 2500)
  assert.deepEqual(afterWake.map(t => t.id), ['p3', 'p2', 'p1'])
})
