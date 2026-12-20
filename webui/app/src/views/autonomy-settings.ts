// SPDX-License-Identifier: AGPL-3.0-or-later

/** Pure logic of the autonomy schedule form.
 *
 *  The schedule is the table of what the assistant may do on its own: one row
 *  per purpose, each naming a model, a level of initiative, the action classes
 *  it may use, a budget bucket, a daily ceiling and the hours it may run in.
 *  The server decides what a row will actually run at (it knows the Grants);
 *  this module keeps the form honest about that before the reader saves. */

import type { AssistantModelPool } from '../api/client'

export interface AutonomySlot {
  pool?: AssistantModelPool
  purpose: string
  model: string
  level: string
  allowed_actions: string[]
  bucket: string
  daily_limit_tokens: number
  active_hours: string
  /** Server-computed: what the row will run at given the Grants in force. */
  effective_level?: string
  /** Server-computed: the action classes this row has no Grant for. */
  missing_grants?: string[]
}

export interface AutonomyState {
  enabled: boolean
  slots: AutonomySlot[]
}

export type AutonomyRequestSlot = Omit<AutonomySlot, 'effective_level' | 'missing_grants'>

export interface AutonomyRequest {
  slots: AutonomyRequestSlot[]
}

export const PURPOSES = [
  'sense_summarize',
  'speculative_prep',
  'campaign_pave',
  'collision',
  'code_fix',
  'research',
  'weekly_review', 'journal', 'dream', 'ephemeral_recheck', 'curiosity',
] as const

export const LEVELS = ['draft', 'enqueue', 'execute'] as const

export const BUCKETS = ['organize', 'work'] as const

/** The action classes the server has registered. A row may only name these. */
export const ACTION_CLASSES = [
  'browser.read',
  'browser.submit',
  'calendar.write',
  'commitment.accept',
  'desktop.control',
  'fs.delete',
  'fs.write.worktree',
  'mail.send',
  'money.pay',
  'social.post',
  'test.run',
] as const

const HOURS = /^([01]\d|2[0-3]):([0-5]\d)-([01]\d|2[0-3]):([0-5]\d)$/

/** A new row for a purpose, at the safest level. */
export function emptySlot(purpose: string): AutonomySlot {
  return {
    purpose,
    model: '',
    level: 'draft',
    allowed_actions: [],
    bucket: purpose === 'code_fix' ? 'work' : 'organize',
    daily_limit_tokens: 0,
    active_hours: '',
  }
}

/** Appends a row for a purpose. A purpose is configured once: a second row
 *  for the same purpose would be dead config, since the runtime takes the
 *  first match. */
export function addSlot(slots: AutonomySlot[], purpose: string): AutonomySlot[] {
  if (slots.some((s) => s.purpose === purpose)) return slots
  return [...slots, emptySlot(purpose)]
}

export function removeSlot(slots: AutonomySlot[], index: number): AutonomySlot[] {
  return slots.filter((_, i) => i !== index)
}

export function updateSlot(slots: AutonomySlot[], index: number, patch: Partial<AutonomySlot>): AutonomySlot[] {
  return slots.map((slot, i) => (i === index ? { ...slot, ...patch } : slot))
}

/** Toggles one action class on a slot while keeping order deterministic. */
export function toggleAction(actions: string[], action: string): string[] {
  const clean = action.trim()
  if (!clean) return actions
  if (actions.includes(clean)) return actions.filter((a) => a !== clean)
  return [...actions, clean]
}

function allGranted(slot: AutonomySlot, grants: string[]): boolean {
  return slot.allowed_actions.length > 0 && slot.allowed_actions.every((a) => grants.includes(a))
}

export interface LevelOption {
  level: string
  enabled: boolean
  /** i18n key of why the level cannot be chosen, or null. */
  reason: string | null
}

/** The levels a row may be set to, given the actions it names and the Grants
 *  in force. Execute is the only one that needs both: the runtime downgrades
 *  an execute row without them to a draft, so the form does not offer it. */
export function levelOptions(slot: AutonomySlot, grants: string[]): LevelOption[] {
  return LEVELS.map((level) => {
    if (level !== 'execute') return { level, enabled: true, reason: null }
    if (slot.allowed_actions.length === 0) return { level, enabled: false, reason: 'autonomy.level.needs_actions' }
    if (!allGranted(slot, grants)) return { level, enabled: false, reason: 'autonomy.level.needs_grants' }
    return { level, enabled: true, reason: null }
  })
}

/** The i18n key explaining that a row will run below its level, or null. */
export function downgradeNote(slot: AutonomySlot, grants: string[]): string | null {
  if (slot.level === 'execute' && !allGranted(slot, grants)) return 'autonomy.downgrade.missing_grant'
  return null
}

/** One i18n key per row that the server would refuse, in row order. */
export function validateSlots(slots: AutonomySlot[]): string[] {
  const problems: string[] = []
  for (const slot of slots) {
    let problem: string | null = null
    if (!(PURPOSES as readonly string[]).includes(slot.purpose)) problem = 'autonomy.invalid.purpose'
    else if (!(LEVELS as readonly string[]).includes(slot.level)) problem = 'autonomy.invalid.level'
    else if (!(BUCKETS as readonly string[]).includes(slot.bucket)) problem = 'autonomy.invalid.bucket'
    else if (slot.allowed_actions.some((a) => !(ACTION_CLASSES as readonly string[]).includes(a))) problem = 'autonomy.invalid.action'
    else if (slot.active_hours.trim() !== '' && !HOURS.test(slot.active_hours.trim())) problem = 'autonomy.invalid.hours'
    else if (!(slot.daily_limit_tokens >= 0)) problem = 'autonomy.invalid.limit'
    if (problem) problems.push(problem)
  }
  return problems
}

/** What PUT /api/assistant/autonomy takes: the form's own fields only, never
 *  the server-computed ones. */
export function toRequest(state: AutonomyState): AutonomyRequest {
  return {
    slots: state.slots.map((slot) => ({
      purpose: slot.purpose,
      ...(slot.pool ? { pool: slot.pool } : {}),
      model: slot.model,
      level: slot.level,
      allowed_actions: slot.allowed_actions,
      bucket: slot.bucket,
      daily_limit_tokens: slot.daily_limit_tokens,
      active_hours: slot.active_hours,
    })),
  }
}
