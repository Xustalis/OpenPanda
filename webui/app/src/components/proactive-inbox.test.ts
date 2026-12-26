// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { explorationSummary, createInboxActions, groupCards, inboxSilenceReasons, parseWhy, type InboxApi, type InboxCard } from './proactive-inbox.ts'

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
    assistantRateIdea: async (body: { card_id: string; valuable: boolean; novelty_rating?: number }) => { calls.push(`rate:${body.card_id}:${body.valuable}:${body.novelty_rating}`); return { ok: true, expression_bar: 0.85 } },
  }
  return { api: api as unknown as InboxApi, calls }
}

describe('proactive inbox', () => {
  const now = 1_800_000_000

  it('lists blocking silence reasons plus uncovered autonomy blockers once', () => {
    const diag = {
      ok: true,
      diagnostics: {
        paused: false,
        tempo: 'light',
        can_speak: false,
        reasons: [
          { code: 'tempo_off', blocking: true },
          { code: 'quiet_hours', blocking: false, params: { start: 22, end: 8 } },
        ],
        material: {},
      },
      autonomy: {
        blockers: [
          { code: 'tempo_off', detail: 'off' },
          { code: 'no_candidates', detail: 'nothing to do' },
          { code: 'not_primary', detail: 'replica' },
        ],
      },
    } as unknown as Parameters<typeof inboxSilenceReasons>[0]
    const reasons = inboxSilenceReasons(diag)
    assert.deepEqual(reasons.map((r) => r.code), ['tempo_off', 'no_candidates', 'not_primary'])
    assert.equal(reasons[0]?.blocking, true)
    assert.equal(reasons[1]?.blocking, true)
    assert.deepEqual(inboxSilenceReasons(null), [])
  })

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

  it('rates a card through the weekly idea quality gate with the card as sample', async () => {
    const { api, calls } = fakeApi()
    const actions = createInboxActions(api)
    await actions.rateIdea('col-1', true)
    await actions.rateIdea('col-2', false)
    await assert.rejects(() => actions.rateIdea('   ', true))
    assert.deepEqual(calls, ['rate:col-1:true:4', 'rate:col-2:false:2'])
  })

  it('flattens a card why_json into readable facts', () => {
    const facts = parseWhy(JSON.stringify({
      trigger: 'web_watch',
      evidence: '报名截止更新',
      matched_intent: 'intent-1',
      count: 3,
      ignored: { nested: true },
      empty: '',
    }))
    assert.deepEqual(facts, [
      { key: 'trigger', value: 'web_watch' },
      { key: 'evidence', value: '报名截止更新' },
      { key: 'matched_intent', value: 'intent-1' },
      { key: 'count', value: '3' },
    ])
    assert.deepEqual(parseWhy('not json'), [])
    assert.deepEqual(parseWhy(undefined), [])
  })
})

describe('exploration view', () => {
  it('never implies verification from an empty or hypothesized topic', () => {
    const topics = [
      { topic: 'one', interest: false, hypothesis: 'possibly true' },
      { topic: 'two', interest: true, observation: 'Evidence (unverified snippet): source quote' },
    ]
    const data = { topics, allowed: true, source_paused: false }
    assert.deepEqual(explorationSummary(data), { observed: 1, status: 'scheduled' })
    assert.equal(explorationSummary(data, false).status, 'offline')
    assert.equal(explorationSummary({ ...data, allowed: false }).status, 'off')
    assert.equal(explorationSummary({ ...data, source_paused: true }).status, 'sourcePaused')
  })
})
