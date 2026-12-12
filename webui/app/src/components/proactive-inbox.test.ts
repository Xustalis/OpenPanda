// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { createInboxActions, groupCards, type InboxApi, type InboxCard } from './proactive-inbox.ts'

function card(patch: Partial<InboxCard> = {}): InboxCard {
  return { card_id: 'card-1', kind: 'speculative_draft', title: '草稿', summary: '', status: 'pending', ...patch }
}

function fakeApi() {
  const calls: string[] = []
  const api = {
    assistantResolveCard: async (id: string, action: 'accept' | 'dismiss') => { calls.push(`resolve:${id}:${action}`) },
    assistantSetPaused: async (paused: boolean) => { calls.push(`pause:${paused}`) },
    assistantCapture: async (text: string) => { calls.push(`capture:${text}`) },
    assistantCorrect: async (text: string) => { calls.push(`correct:${text}`) },
    assistantPreviewCard: async (id: string) => { calls.push(`preview:${id}`); return { ok: true, card: card(), files: [] } },
    assistantEditCardDraft: async (id: string, filename: string, content: string) => { calls.push(`edit:${id}:${filename}:${content}`) },
    assistantRateIdea: async (body: { card_id: string; valuable: boolean }) => { calls.push(`rate:${body.card_id}:${body.valuable}`) },
    assistantBlindEvalSummary: async () => { calls.push('blind:summary'); return { ok: true, summary: { total: 0 } } },
    assistantRecordBlindEval: async (body: { task_summary: string; winner: string }) => { calls.push(`blind:record:${body.winner}`) },
    assistantDecisionOutcome: async (body: { chosen: Record<string, unknown>; rejected: Record<string, unknown> }) => { calls.push(`decision:${JSON.stringify(body.chosen)}`) },
  }
  return { api: api as unknown as InboxApi, calls }
}

describe('proactive inbox', () => {
  const now = 1_800_000_000

  it('groups cards by status and leaves out the expired ones', () => {
    const cards = [
      card({ card_id: 'a' }),
      card({ card_id: 'b', status: 'accepted' }),
      card({ card_id: 'c', status: 'dismissed' }),
      card({ card_id: 'd', expires_at: now - 1 }),
      card({ card_id: 'e', expires_at: now + 3600 }),
      card({ card_id: 'f', status: 'expired' }),
    ]
    const groups = groupCards(cards, now)
    assert.deepEqual(groups.pending.map((c) => c.card_id), ['a', 'e'])
    assert.deepEqual(groups.resolved.map((c) => c.card_id), ['b', 'c'])
  })

  it('accepts and dismisses a card with exactly one call each', async () => {
    const { api, calls } = fakeApi()
    const actions = createInboxActions(api)
    await actions.accept('card-1')
    assert.deepEqual(calls, ['resolve:card-1:accept'])
    await actions.dismiss('card-2')
    assert.deepEqual(calls, ['resolve:card-1:accept', 'resolve:card-2:dismiss'])
  })

  it('toggles the pause switch through the pause endpoint', async () => {
    const { api, calls } = fakeApi()
    const actions = createInboxActions(api)
    await actions.setPaused(true)
    await actions.setPaused(false)
    assert.deepEqual(calls, ['pause:true', 'pause:false'])
  })

  it('captures a note and a one-line correction, and refuses empty ones', async () => {
    const { api, calls } = fakeApi()
    const actions = createInboxActions(api)
    await actions.capture('  周五前回复报价  ')
    await actions.correct('先给结论')
    await assert.rejects(() => actions.capture('   '))
    await assert.rejects(() => actions.correct(''))
    assert.deepEqual(calls, ['capture:周五前回复报价', 'correct:先给结论'])
  })

  it('rates an idea and records a blind evaluation and a decision outcome', async () => {
    const { api, calls } = fakeApi()
    const actions = createInboxActions(api)
    await actions.rateIdea('card-9', true)
    await actions.recordBlindEval('整理报名材料', 'engine', '')
    await actions.recordDecisionOutcome({ chosen: { id: 'a' }, rejected: { id: 'b' } })
    assert.deepEqual(calls, ['rate:card-9:true', 'blind:record:engine', 'decision:{"id":"a"}'])
    await assert.rejects(() => actions.recordDecisionOutcome({ chosen: {}, rejected: {} }))
    await assert.rejects(() => actions.recordBlindEval('', 'engine', ''))
  })
})
