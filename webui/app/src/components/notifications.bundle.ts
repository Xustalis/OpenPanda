// SPDX-License-Identifier: AGPL-3.0-or-later

import { t } from '../i18n/index.ts'

export interface BundleCalendarItem {
  prep_summary?: string
  event_id: string
  title: string
  bundle_id: string
  node_kind: 'event' | 'reminder' | 'prep_task' | 'ephemeral_watch' | 'knowledge_artifact'
  owner_peer_id: string
  status: 'active' | 'cancelled' | 'completed'
  start_at: string
}

export interface ReminderBundleGroup {
  bundle_id: string
  owner_peer_id: string
  reminders: BundleCalendarItem[]
  preps: BundleCalendarItem[]
  artifacts: BundleCalendarItem[]
  undo_hint: string
}

/**
 * Groups active reminder/prep/artifact items by bundle_id for the notif-dialog
 * Reminders tab. Cancelled reminders/preps are excluded so zero zombies appear.
 */
export function buildReminderBundles(items: BundleCalendarItem[]): ReminderBundleGroup[] {
  const byBundle = new Map<string, ReminderBundleGroup>()
  for (const item of items) {
    if (!item.bundle_id) continue
    if (item.status === 'cancelled') continue
    let grp = byBundle.get(item.bundle_id)
    if (!grp) {
      grp = {
        bundle_id: item.bundle_id,
        owner_peer_id: item.owner_peer_id,
        reminders: [],
        preps: [],
        artifacts: [],
        undo_hint: t('partner.bundleUndoHint'),
      }
      byBundle.set(item.bundle_id, grp)
    }
    if (!grp.owner_peer_id && item.owner_peer_id) {
      grp.owner_peer_id = item.owner_peer_id
    }
    if (item.node_kind === 'reminder' || item.node_kind === 'event') {
      grp.reminders.push(item)
    } else if (item.node_kind === 'prep_task' || item.node_kind === 'ephemeral_watch') {
      grp.preps.push(item)
    } else if (item.node_kind === 'knowledge_artifact') {
      grp.artifacts.push(item)
    }
  }
  return Array.from(byBundle.values()).filter(
    (g) => g.reminders.length > 0 || g.preps.length > 0,
  )
}
