// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import {
  addSlot,
  downgradeNote,
  emptySlot,
  levelOptions,
  mergePendingGuardrails,
  normalizeAutonomyInterpretation,
  normalizeAutonomyPolicy,
  normalizeProactiveDiagnostics,
  removeSlot,
  toRequest,
  toggleAction,
  updateSlot,
  validateSlots,
  type AutonomySlot,
} from './autonomy-settings.ts'
import type {
  AssistantAutonomy,
  AutonomyInterpretResponse,
  AutonomyPolicy,
  ProactiveDiagnosticsResponse,
} from '../api/client.ts'

const granted = ['fs.write.worktree', 'test.run']

function slot(patch: Partial<AutonomySlot> = {}): AutonomySlot {
  return { ...emptySlot('code_fix'), ...patch }
}

describe('autonomy schedule form', () => {
  it('adds a slot for a purpose once and removes it again', () => {
    const first = addSlot([], 'code_fix')
    assert.equal(first.length, 1)
    assert.equal(first[0]?.purpose, 'code_fix')
    assert.equal(first[0]?.level, 'draft')
    const again = addSlot(first, 'code_fix')
    assert.equal(again.length, 1, 'a purpose is configured once')
    const other = addSlot(again, 'research')
    assert.deepEqual(other.map((s) => s.purpose), ['code_fix', 'research'])
    assert.deepEqual(removeSlot(other, 0).map((s) => s.purpose), ['research'])
  })

  it('updates one slot without touching the others', () => {
    const slots = [slot(), slot({ purpose: 'research' })]
    const next = updateSlot(slots, 1, { bucket: 'organize', daily_limit_tokens: 20000 })
    assert.equal(next[1]?.bucket, 'organize')
    assert.equal(next[1]?.daily_limit_tokens, 20000)
    assert.equal(next[0]?.bucket, slots[0]?.bucket)
    assert.notEqual(next, slots)
  })

  it('toggles action classes without mutating the input list', () => {
    const initial = ['browser.read']
    const added = toggleAction(initial, 'test.run')
    assert.deepEqual(added, ['browser.read', 'test.run'])
    assert.deepEqual(initial, ['browser.read'])
    assert.deepEqual(toggleAction(added, 'browser.read'), ['test.run'])
  })

  it('offers execute only when the slot has actions and every one of them is granted', () => {
    const none = levelOptions(slot(), granted)
    assert.equal(none.find((o) => o.level === 'execute')?.enabled, false)
    const ungranted = levelOptions(slot({ allowed_actions: ['fs.write.worktree', 'mail.send'] }), granted)
    assert.equal(ungranted.find((o) => o.level === 'execute')?.enabled, false)
    const partial = levelOptions(slot({ allowed_actions: ['fs.write.worktree'] }), [])
    assert.equal(partial.find((o) => o.level === 'execute')?.enabled, false)
    const full = levelOptions(slot({ allowed_actions: ['fs.write.worktree', 'test.run'] }), granted)
    assert.equal(full.find((o) => o.level === 'execute')?.enabled, true)
    for (const options of [none, ungranted, partial, full]) {
      assert.equal(options.find((o) => o.level === 'draft')?.enabled, true)
      assert.equal(options.find((o) => o.level === 'enqueue')?.enabled, true)
      assert.equal(options.length, 3)
    }
  })

  it('says why an execute slot will only draft', () => {
    assert.equal(downgradeNote(slot({ level: 'execute', allowed_actions: ['fs.write.worktree'] }), []), 'autonomy.downgrade.missing_grant')
    assert.equal(downgradeNote(slot({ level: 'execute', allowed_actions: ['test.run'] }), granted), null)
    assert.equal(downgradeNote(slot({ level: 'enqueue', allowed_actions: ['mail.send'] }), []), null)
  })

  it('reports every slot that cannot be saved', () => {
    assert.deepEqual(validateSlots([slot({ level: 'execute', allowed_actions: ['test.run'], bucket: 'work', active_hours: '09:00-23:00' })]), [])
    const problems = validateSlots([
      slot({ purpose: 'do_everything' }),
      slot({ level: 'sandbox' }),
      slot({ bucket: 'foreground' }),
      slot({ allowed_actions: ['rm.rf'] }),
      slot({ active_hours: '9am-11pm' }),
      slot({ daily_limit_tokens: -1 }),
    ])
    assert.equal(problems.length, 6)
  })

  it('sends only what the server owns', () => {
    const state = {
      enabled: true,
      slots: [slot({
        level: 'execute', allowed_actions: ['test.run'], bucket: 'work',
        effective_level: 'draft', missing_grants: ['test.run'],
      })],
    }
    assert.deepEqual(toRequest(state), {
      slots: [{
        purpose: 'code_fix', model: '', level: 'execute', allowed_actions: ['test.run'],
        bucket: 'work', daily_limit_tokens: 0, active_hours: '',
      }],
    })
  })
})

describe('autonomy response normalization', () => {
  it('turns null interpret changes into an empty preview list', () => {
    const preview = normalizeAutonomyInterpretation({
      ok: true,
      policy: {
        tempo: 'balanced',
        capabilities: { sensing: true, thinking: true, sandbox: false, research: false },
        active_hours: '',
        daily_budget_tier: 'standard',
        daily_budget: 200_000,
        model_strategy: 'auto',
        external_actions: false,
      },
      changes: null as unknown as string[],
      summary: null as unknown as string[],
      slot_count: 0,
    } as AutonomyInterpretResponse)
    assert.deepEqual(preview.changes, [])
    assert.deepEqual(preview.summary, [])
  })

  it('fills missing policy fields from a legacy or partial payload', () => {
    const meta = {
      ok: true,
      enabled: false,
      tempo: 'balanced',
      slots: [],
      purposes: [],
      levels: [],
      buckets: [],
      action_classes: [],
      models: [],
      grants: [],
      policy: {
        tempo: 'balanced',
        capabilities: null,
        active_hours: null,
        daily_budget_tier: '',
        daily_budget: null,
        model_strategy: '',
        external_actions: null,
      },
    } as unknown as AssistantAutonomy
    const policy = normalizeAutonomyPolicy(meta)
    assert.equal(policy.tempo, 'balanced')
    assert.deepEqual(policy.capabilities, { sensing: true, thinking: true, sandbox: false, research: false })
    assert.equal(policy.active_hours, '')
    assert.equal(policy.daily_budget, 200_000)
    assert.equal(policy.daily_budget_tier, 'standard')
    assert.equal(policy.model_strategy, 'auto')
    assert.equal(policy.external_actions, false)
  })

  it('fills missing diagnostics containers instead of exposing nulls', () => {
    const diag = normalizeProactiveDiagnostics({
      ok: true,
      diagnostics: {
        paused: false,
        tempo: 'light',
        can_speak: false,
        reasons: null,
        material: null,
        relationship_stage: 'stranger',
        relationship_turns: 0,
        rhythm: null,
        quiet_start_hour: 23,
        quiet_end_hour: 7,
        has_curiosity_topic: false,
        curiosity_allowed: false,
      },
      delivery: null,
    } as unknown as ProactiveDiagnosticsResponse)
    assert.deepEqual(diag.diagnostics.reasons, [])
    assert.equal(diag.diagnostics.material.calendar_upcoming, 0)
    assert.equal(diag.diagnostics.rhythm.budget_remaining, 0)
    assert.equal(diag.delivery.push_enabled, false)
    assert.equal(diag.delivery.push_subscriptions, 0)
  })
})

describe('pending guardrail merge', () => {
  const base: AutonomyPolicy = {
    tempo: 'balanced',
    capabilities: { sensing: true, thinking: true, sandbox: false, research: false },
    active_hours: '09:00-23:00',
    daily_budget_tier: 'standard',
    daily_budget: 200_000,
    model_strategy: 'auto',
    external_actions: false,
  }

  it('keeps typed custom hours and budget when another control saves first', () => {
    const merged = mergePendingGuardrails(
      { ...base, tempo: 'abundant' },
      base,
      { hours: '10:00-22:00', hoursValid: true, budgetK: '150' },
    )
    assert.equal(merged.tempo, 'abundant')
    assert.equal(merged.active_hours, '10:00-22:00')
    assert.equal(merged.daily_budget, 150_000)
    assert.equal(merged.daily_budget_tier, 'custom')
  })

  it('lets an explicit preset win over the same pending field while keeping the other', () => {
    const merged = mergePendingGuardrails(
      { ...base, active_hours: '' },
      base,
      { hours: '10:00-22:00', hoursValid: true, budgetK: '150' },
      ['hours'],
    )
    assert.equal(merged.active_hours, '')
    assert.equal(merged.daily_budget, 150_000)
  })

  it('does not overwrite a budget the action itself changed and ignores invalid input', () => {
    const fromPreview = mergePendingGuardrails(
      { ...base, daily_budget: 100_000, daily_budget_tier: 'standard' },
      base,
      { hours: 'bad', hoursValid: false, budgetK: '2' },
    )
    assert.equal(fromPreview.daily_budget, 100_000)
    assert.equal(fromPreview.active_hours, base.active_hours)
  })
})
