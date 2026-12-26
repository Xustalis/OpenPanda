// SPDX-License-Identifier: AGPL-3.0-or-later

import type { ExplorationSnapshot, ProactiveDiagnosticsResponse, ProactiveSilenceReason } from '../api/client'

export function explorationSummary(snapshot: ExplorationSnapshot, runnerActive?: boolean) {
  const observed = snapshot.topics.filter(item => item.observation?.trim()).length
  const status = snapshot.source_paused ? 'sourcePaused' : !snapshot.allowed ? 'off'
    : runnerActive === false ? 'offline' : 'scheduled'
  return { observed, status }
}

/** Pure logic of the quiet inbox.
 *
 *  The inbox is a fallback channel for low-priority cards the assistant
 *  produced while nobody was looking: a draft in the isolated area, or a
 *  task it queued. Each card is previewed, edited, accepted or dismissed,
 *  and explains why it exists. High-priority outreach goes straight to the
 *  partner conversation, the notification window and the desktop instead. */

export interface InboxCard {
  card_id: string
  kind: string
  title: string
  summary: string
  status: string
  expires_at?: number
  why_json?: string
  artifact_path?: string
}


/** The blocking reasons the inbox should show: the partner-silence reasons
 *  first, then autonomy discovery blockers not already covered by their code.
 *  The same cause is never listed twice. */
export function inboxSilenceReasons(
  diag: ProactiveDiagnosticsResponse | null | undefined,
): ProactiveSilenceReason[] {
  if (!diag) return []
  const out: ProactiveSilenceReason[] = []
  const seen = new Set<string>()
  for (const reason of diag.diagnostics?.reasons ?? []) {
    if (!reason || !reason.blocking) continue
    out.push(reason)
    seen.add(reason.code)
  }
  for (const blocker of diag.autonomy?.blockers ?? []) {
    if (!blocker?.code || seen.has(blocker.code)) continue
    seen.add(blocker.code)
    const params: Record<string, string | number> = {}
    if (blocker.purpose) params.purpose = blocker.purpose
    out.push({ code: blocker.code, blocking: true, params })
  }
  return out
}

export interface CardGroups {
  pending: InboxCard[]
  resolved: InboxCard[]
}

/** The slice of the API client the inbox uses. */
export interface InboxApi {
  assistantResolveCard(cardId: string, action: 'accept' | 'dismiss'): Promise<unknown>
  assistantSnoozeCard?(cardId: string, seconds: number): Promise<unknown>
  assistantSetPaused(paused: boolean): Promise<unknown>
  assistantCapture(text: string): Promise<unknown>
  assistantCorrect(text: string): Promise<unknown>
  assistantPreviewCard(cardId: string): Promise<unknown>
  assistantEditCardDraft(cardId: string, filename: string, content: string): Promise<unknown>
  assistantRateIdea(body: { card_id: string; valuable: boolean; novelty_rating?: number }): Promise<unknown>
}

/** Cards by state, as the inbox shows them: what is waiting, and what was
 *  already decided. A pending card past its expiry is gone — the server's GC
 *  will mark it expired, and a card nobody can act on is not shown. */
export function groupCards(cards: InboxCard[], nowSeconds: number): CardGroups {
  const pending: InboxCard[] = []
  const resolved: InboxCard[] = []
  for (const card of cards) {
    if (card.status === 'pending') {
      if (card.expires_at !== undefined && card.expires_at <= nowSeconds) continue
      pending.push(card)
    } else if (card.status === 'accepted' || card.status === 'dismissed') {
      resolved.push(card)
    }
  }
  return { pending, resolved }
}

export interface InboxActions {
  accept(cardId: string): Promise<string>
  dismiss(cardId: string): Promise<void>
  snooze(cardId: string, seconds: number): Promise<void>
  setPaused(paused: boolean): Promise<void>
  capture(text: string): Promise<void>
  correct(text: string): Promise<void>
  preview(cardId: string): Promise<unknown>
  editDraft(cardId: string, filename: string, content: string): Promise<void>
  rateIdea(cardId: string, valuable: boolean): Promise<void>
}

/** One cause→evidence row from a card's why_json. */
export interface WhyFact {
  key: string
  value: string
}

/** Flatten why_json into readable scalar rows. Unknown or malformed values
 *  yield an empty list, never a raw JSON blob. */
export function parseWhy(whyJSON: string | undefined): WhyFact[] {
  if (!whyJSON) return []
  let parsed: unknown
  try {
    parsed = JSON.parse(whyJSON)
  } catch {
    return []
  }
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return []
  const out: WhyFact[] = []
  for (const [key, raw] of Object.entries(parsed as Record<string, unknown>)) {
    if (raw === null || raw === undefined) continue
    let value = ''
    if (typeof raw === 'string') value = raw
    else if (typeof raw === 'number' || typeof raw === 'boolean') value = String(raw)
    else if (Array.isArray(raw)) value = raw.filter((v) => typeof v === 'string' || typeof v === 'number').join('、')
    else continue
    value = value.trim()
    if (value) out.push({ key, value })
  }
  return out
}

function required(text: string, what: string): string {
  const trimmed = text.trim()
  if (!trimmed) throw new Error(`inbox: ${what} is empty`)
  return trimmed
}

/** The inbox's verbs, each one call. Nothing is retried here: a failed call
 *  surfaces to the component, which keeps the card where it was. */
export function createInboxActions(api: InboxApi): InboxActions {
  return {
    async accept(cardId) {
      const result = await api.assistantResolveCard(cardId, 'accept') as { applied_path?: string } | undefined
      return result?.applied_path || ''
    },
    async dismiss(cardId) {
      await api.assistantResolveCard(cardId, 'dismiss')
    },
    async snooze(cardId, seconds) {
      if (!api.assistantSnoozeCard) throw new Error('snooze unavailable')
      await api.assistantSnoozeCard(cardId, seconds)
    },
    async setPaused(paused) {
      await api.assistantSetPaused(paused)
    },
    async capture(text) {
      await api.assistantCapture(required(text, 'capture'))
    },
    async correct(text) {
      await api.assistantCorrect(required(text, 'correction'))
    },
    preview(cardId) {
      return api.assistantPreviewCard(cardId)
    },
    async editDraft(cardId, filename, content) {
      await api.assistantEditCardDraft(cardId, filename, content)
    },
    async rateIdea(cardId, valuable) {
      // The card id is the quality gate's sample id; week_key is left to the
      // server so the rating lands in the server's ISO week, not the browser's.
      await api.assistantRateIdea({ card_id: required(cardId, 'card'), valuable, novelty_rating: valuable ? 4 : 2 })
    },
  }
}
