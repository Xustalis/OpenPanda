// SPDX-License-Identifier: AGPL-3.0-or-later

/** Pure logic of the commitment ledger view.
 *
 *  A commitment is a promise tracked in commitment_ledger: extracted from a
 *  conversation or mail summary, or recorded manually. Direction says who owes
 *  whom; status tracks proposed/draft/confirmed/waiting_other/overdue and the
 *  terminal states. Keeping the label and action rules pure makes them testable
 *  without a DOM. */

import type { AssistantCommitment } from '../api/client'

export interface CommitmentView extends AssistantCommitment {
  direction?: string
  direction_label?: string
  waiting?: boolean
  waiting_days?: number
  overdue?: boolean
  confidence?: number
  source_kind?: string
}

export function directionLabel(d: string | undefined): string {
  return d === 'they_owe' ? 'commitments.directionTheyOwe' : 'commitments.directionIOwe'
}

export function statusLabel(s: string | undefined): string {
  switch (s) {
    case 'proposed': return 'commitments.statusProposed'
    case 'draft': return 'commitments.statusDraft'
    case 'confirmed': return 'commitments.statusConfirmed'
    case 'waiting_other': return 'commitments.statusWaiting'
    case 'overdue': return 'commitments.statusOverdue'
    case 'fulfilled': return 'commitments.statusFulfilled'
    case 'cancelled': return 'commitments.statusCancelled'
    case 'dismissed': return 'commitments.statusDismissed'
    default: return s || ''
  }
}

/** Actions the console may offer for a commitment in its current state. */
export function availableActions(c: Pick<CommitmentView, 'status'>): string[] {
  switch (c.status) {
    case 'proposed':
      return ['confirm', 'dismiss', 'cancel']
    case 'draft':
      return ['confirm', 'cancel']
    case 'confirmed':
      return ['waiting', 'fulfill', 'cancel']
    case 'waiting_other':
      return ['fulfill', 'cancel']
    case 'overdue':
      return ['fulfill', 'cancel']
    default:
      return []
  }
}
