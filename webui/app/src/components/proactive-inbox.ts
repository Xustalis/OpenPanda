// SPDX-License-Identifier: AGPL-3.0-or-later

/** Pure logic of the proactive inbox.
 *
 *  The inbox is where the assistant's own cards are read and acted on: what
 *  it drafted or queued while nobody was looking, plus the three controls
 *  that bound it (quick capture, the pause switch, a one-line correction)
 *  and the feedback surfaces (idea rating, blind evaluation, decision
 *  write-back). Every action here is one API call; the component owns the
 *  state around them. */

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

export interface CardGroups {
  pending: InboxCard[]
  resolved: InboxCard[]
}

/** The slice of the API client the inbox uses. */
export interface InboxApi {
  assistantResolveCard(cardId: string, action: 'accept' | 'dismiss'): Promise<unknown>
  assistantSetPaused(paused: boolean): Promise<unknown>
  assistantCapture(text: string): Promise<unknown>
  assistantCorrect(text: string): Promise<unknown>
  assistantPreviewCard(cardId: string): Promise<unknown>
  assistantEditCardDraft(cardId: string, filename: string, content: string): Promise<unknown>
  assistantRateIdea(body: { card_id: string; valuable: boolean; novelty_rating?: number; week_key?: string }): Promise<unknown>
  assistantBlindEvalSummary(): Promise<unknown>
  assistantRecordBlindEval(body: { task_summary: string; winner: 'engine' | 'direct' | 'tie'; notes?: string }): Promise<unknown>
  assistantDecisionOutcome(body: { chosen: Record<string, unknown>; rejected: Record<string, unknown>; tainted?: boolean }): Promise<unknown>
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

export interface DecisionOutcome {
  chosen: Record<string, unknown>
  rejected: Record<string, unknown>
}

export interface InboxActions {
  accept(cardId: string): Promise<void>
  dismiss(cardId: string): Promise<void>
  setPaused(paused: boolean): Promise<void>
  capture(text: string): Promise<void>
  correct(text: string): Promise<void>
  preview(cardId: string): Promise<unknown>
  editDraft(cardId: string, filename: string, content: string): Promise<void>
  rateIdea(cardId: string, valuable: boolean): Promise<void>
  blindSummary(): Promise<unknown>
  recordBlindEval(taskSummary: string, winner: 'engine' | 'direct' | 'tie', notes: string): Promise<void>
  recordDecisionOutcome(outcome: DecisionOutcome): Promise<void>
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
      await api.assistantResolveCard(cardId, 'accept')
    },
    async dismiss(cardId) {
      await api.assistantResolveCard(cardId, 'dismiss')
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
      await api.assistantRateIdea({ card_id: cardId, valuable })
    },
    blindSummary() {
      return api.assistantBlindEvalSummary()
    },
    async recordBlindEval(taskSummary, winner, notes) {
      await api.assistantRecordBlindEval({ task_summary: required(taskSummary, 'task summary'), winner, notes })
    },
    async recordDecisionOutcome(outcome) {
      if (Object.keys(outcome.chosen).length === 0 || Object.keys(outcome.rejected).length === 0) {
        throw new Error('inbox: a decision outcome needs a chosen and a rejected candidate')
      }
      await api.assistantDecisionOutcome({ chosen: outcome.chosen, rejected: outcome.rejected })
    },
  }
}
