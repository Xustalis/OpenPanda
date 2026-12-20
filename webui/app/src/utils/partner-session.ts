// SPDX-License-Identifier: AGPL-3.0-or-later

import { api, type Session } from '../api/client'

let inflight: Promise<Session> | null = null
let lastValue: { at: number; session: Session } | null = null

/** Coalesces simultaneous mount reads of POST /api/sessions/partner (SidebarPartner
 *  and NotificationBell) into a single request. */
export function loadPartnerSession(force = false): Promise<Session> {
  if (!force && lastValue && Date.now() - lastValue.at < 1500) {
    return Promise.resolve(lastValue.session)
  }
  if (inflight) return inflight
  inflight = api.partnerSession().then((session) => {
    lastValue = { at: Date.now(), session }
    return session
  }).finally(() => {
    inflight = null
  })
  return inflight
}

export function resetPartnerSessionCache(): void {
  inflight = null
  lastValue = null
}
