// SPDX-License-Identifier: AGPL-3.0-or-later

export type SessionKind = 'primary_partner' | 'work_thread' | 'peer_group'

export type PartnerViewportMode =
  | 'new_chat_splash'
  | 'quiet_presence'
  | 'proactive_arrival'
  | 'history_revealed'

export interface QuietPresenceSession {
  id: string
  kind?: SessionKind
  initiated_by?: 'user' | 'panda'
  unread_count?: number
  last_read_turn_id?: string
  pinned?: boolean
  updated_at?: string
}

export interface QuietPresenceTurn {
  id: string
  role: 'user' | 'assistant'
  text: string
  idempotency_key?: string
  source_name?: string
  ref?: string
  urgency?: 'quiet' | 'gentle' | 'urgent'
  category?: string
  suggested_replies?: string[]
  snoozed_until?: number
  ts?: number
}

export interface ScrollDampingState {
  consecutiveUpCount: number
  revealed: boolean
}

export const SCROLL_REVEAL_THRESHOLD_PX = 40
export const SCROLL_REVEAL_REQUIRED_GESTURES = 2

/**
 * Determines which viewport mode to render for a session without leaking prior
 * history DOM nodes on initial open.
 */
export function resolvePartnerViewportMode(
  session: QuietPresenceSession | null,
  historyRevealed: boolean,
): PartnerViewportMode {
  if (!session) return 'new_chat_splash'
  if (session.kind !== 'primary_partner') {
    return historyRevealed ? 'history_revealed' : 'new_chat_splash'
  }
  if (historyRevealed) return 'history_revealed'
  const unread = session.unread_count ?? 0
  if (unread <= 0) return 'quiet_presence'
  return 'proactive_arrival'
}

/**
 * Selects the exact turns allowed to enter the DOM for the current mode.
 * Quiet presence returns [] (zero history DOM nodes, never CSS-hidden);
 * proactive arrival with 1 unread returns only that single latest message.
 */
export function visibleTurnsForMode(
  turns: QuietPresenceTurn[],
  mode: PartnerViewportMode,
): QuietPresenceTurn[] {
  if (mode === 'quiet_presence' || mode === 'new_chat_splash') {
    return []
  }
  if (mode === 'proactive_arrival') {
    const last = turns[turns.length - 1]
    return last && isProactiveTurn(last) ? [last] : []
  }
  return turns
}

/**
 * Damped scroll-up gesture tracker: requires two consecutive upward scroll
 * gestures each exceeding 40px to reveal history, preventing accidental leaks.
 */
export function stepScrollDamping(
  state: ScrollDampingState,
  deltaUpPx: number,
): ScrollDampingState {
  if (state.revealed) return state
  if (deltaUpPx > SCROLL_REVEAL_THRESHOLD_PX) {
    const next = state.consecutiveUpCount + 1
    return {
      consecutiveUpCount: next,
      revealed: next >= SCROLL_REVEAL_REQUIRED_GESTURES,
    }
  }
  return { consecutiveUpCount: 0, revealed: false }
}

/**
 * Pins primary_partner threads to the top of the sidebar history list.
 */
export function sortSessionsForSidebar<T extends QuietPresenceSession>(list: T[]): T[] {
  return [...list].sort((a, b) => {
    const ap = a.kind === 'primary_partner' ? 1 : 0
    const bp = b.kind === 'primary_partner' ? 1 : 0
    if (ap !== bp) return bp - ap
    const apin = a.pinned ? 1 : 0
    const bpin = b.pinned ? 1 : 0
    if (apin !== bpin) return bpin - apin
    return (b.updated_at ?? '').localeCompare(a.updated_at ?? '')
  })
}

export function isProactiveTurn(turn?: { role: string; idempotency_key?: string }): boolean {
  return turn?.role === 'assistant' && (turn.idempotency_key === 'partner:icebreaker' || !!turn.idempotency_key?.startsWith('proactive:'))
}

export function latestInitiativeKey(turns?: readonly { role: string; idempotency_key?: string }[]): string | undefined {
  if (!turns) return
  for (let i = turns.length - 1; i >= 0; i--) {
    if (isProactiveTurn(turns[i])) return turns[i]?.idempotency_key
  }
}

// A stale message must never acquire the action buttons of a different event.
export function partnerSchedule<T extends {status: string; bundle_id: string; start_at: string; node_kind: string; kind: string; delivery_key?: string}>(events: T[], message?: QuietPresenceTurn | null, now = Date.now()): T | null {
  if (message && (!message.ref || !message.idempotency_key?.startsWith('proactive:cal:'))) return null
  return events.find(e => e.status === 'active' && e.kind === 'human_block' &&
    (e.node_kind === 'event' || e.node_kind === 'reminder') && Date.parse(e.start_at) > now &&
    (!message || (e.bundle_id === message.ref && e.delivery_key === message.idempotency_key))) ?? null
}

/** Collect unread, non-snoozed proactive turns ordered newest-first so the
 *  partner page can stack multiple arrivals cleanly without exposing user turns. */
export function activeUnreadProactiveTurns(
  turns: readonly QuietPresenceTurn[],
  unreadCount: number,
  nowSec = Math.floor(Date.now() / 1000),
): QuietPresenceTurn[] {
  if (unreadCount <= 0 || turns.length === 0) return []
  const collected: QuietPresenceTurn[] = []
  for (let i = turns.length - 1; i >= 0 && collected.length < unreadCount; i--) {
    const turn = turns[i]
    if (!turn || !isProactiveTurn(turn)) continue
    if (turn.snoozed_until && turn.snoozed_until > nowSec) continue
    collected.push(turn)
  }
  return collected
}
