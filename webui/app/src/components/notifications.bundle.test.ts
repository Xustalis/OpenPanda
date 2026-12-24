// SPDX-License-Identifier: AGPL-3.0-or-later

import test from 'node:test'
import assert from 'node:assert/strict'
import { setLocale } from '../i18n/index.ts'
import { buildReminderBundles, type BundleCalendarItem } from './notifications.bundle.ts'

test('TestReminderBundleExpand: groups items into reminders/preps/artifacts with owner peer and undo hint', async () => {
  await setLocale('zh-CN')
  const items: BundleCalendarItem[] = [
    { event_id: 'e1', title: '07:40 出发提醒', bundle_id: 'bnd-sat', node_kind: 'reminder', owner_peer_id: 'macbook-a', status: 'active', start_at: '2026-12-19T07:40:00Z' },
    { event_id: 'e2', title: '查天气与路况', bundle_id: 'bnd-sat', node_kind: 'prep_task', owner_peer_id: 'macbook-a', status: 'active', start_at: '2026-12-19T07:00:00Z' },
    { event_id: 'e3', title: '对手战术复盘草稿', bundle_id: 'bnd-sat', node_kind: 'knowledge_artifact', owner_peer_id: 'macbook-a', status: 'active', start_at: '2026-12-18T20:00:00Z' },
  ]
  const bundles = buildReminderBundles(items)
  assert.equal(bundles.length, 1)
  assert.equal(bundles[0]?.owner_peer_id, 'macbook-a')
  assert.equal(bundles[0]?.reminders.length, 1)
  assert.equal(bundles[0]?.preps.length, 1)
  assert.equal(bundles[0]?.artifacts.length, 1)
  assert.match(bundles[0]?.undo_hint ?? '', /24 小时内可随时撤销/)
  await setLocale('en')
  const enBundles = buildReminderBundles(items)
  assert.match(enBundles[0]?.undo_hint ?? '', /Undoable for 24h/)
})

test('TestReminderNoZombieAfterCancel: cancelled bundle produces zero active reminder groups', () => {
  const items: BundleCalendarItem[] = [
    { event_id: 'e1', title: '07:40 出发提醒', bundle_id: 'bnd-sat', node_kind: 'reminder', owner_peer_id: 'macbook-a', status: 'cancelled', start_at: '2026-12-19T07:40:00Z' },
    { event_id: 'e3', title: '对手战术复盘草稿', bundle_id: 'bnd-sat', node_kind: 'knowledge_artifact', owner_peer_id: 'macbook-a', status: 'active', start_at: '2026-12-18T20:00:00Z' },
  ]
  const bundles = buildReminderBundles(items)
  assert.equal(bundles.length, 0)
})
