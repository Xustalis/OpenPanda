// SPDX-License-Identifier: AGPL-3.0-or-later

/** Pure logic of the autonomy schedule form.
 *
 *  The schedule is the table of what the assistant may do on its own: one row
 *  per purpose, each naming a model, a level of initiative, the action classes
 *  it may use, a budget bucket, a daily ceiling and the hours it may run in.
 *  The server decides what a row will actually run at (it knows the Grants);
 *  this module keeps the form honest about that before the reader saves. */

import type {
  AssistantAutonomy,
  AssistantModelPool,
  AutonomyCapabilities,
  AutonomyInterpretResponse,
  AutonomyPolicy,
  ProactiveDiagnosticsResponse,
} from '../api/client'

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

const DEFAULT_CAPABILITIES: AutonomyCapabilities = {
  sensing: true,
  thinking: true,
  sandbox: false,
  research: false,
}

/** Normalize a possibly partial/legacy autonomy response into a policy the
 *  form can render without null dereferences. */
export function normalizeAutonomyPolicy(meta: AssistantAutonomy): AutonomyPolicy {
  const base: AutonomyPolicy = {
    tempo: meta?.tempo ?? 'off',
    capabilities: { ...DEFAULT_CAPABILITIES },
    active_hours: '',
    daily_budget_tier: 'standard',
    daily_budget: 200_000,
    model_strategy: 'auto',
    external_actions: false,
    auto_enqueue: false,
  }
  const p = meta?.policy
  if (!p) return base
  return {
    ...base,
    ...p,
    tempo: p.tempo ?? base.tempo,
    capabilities: { ...base.capabilities, ...(p.capabilities ?? {}) },
    active_hours: typeof p.active_hours === 'string' ? p.active_hours : base.active_hours,
    daily_budget_tier: typeof p.daily_budget_tier === 'string' && p.daily_budget_tier
      ? p.daily_budget_tier
      : base.daily_budget_tier,
    daily_budget: typeof p.daily_budget === 'number' && Number.isFinite(p.daily_budget) && p.daily_budget >= 0
      ? p.daily_budget
      : base.daily_budget,
    model_strategy: typeof p.model_strategy === 'string' && p.model_strategy
      ? p.model_strategy
      : base.model_strategy,
    external_actions: typeof p.external_actions === 'boolean' ? p.external_actions : base.external_actions,
    auto_enqueue: typeof p.auto_enqueue === 'boolean' ? p.auto_enqueue : base.auto_enqueue,
  }
}

/** The interpret endpoint historically returned `changes: null` when a
 *  sentence contained no recognized directive. Normalize every list field so
 *  the preview never dereferences a null array. */
export function normalizeAutonomyInterpretation(res: AutonomyInterpretResponse): AutonomyInterpretResponse {
  const raw = (res ?? {}) as AutonomyInterpretResponse
  return {
    ...raw,
    changes: Array.isArray(raw.changes) ? raw.changes : [],
    summary: Array.isArray(raw.summary) ? raw.summary : [],
  }
}

/** Normalize the additive diagnostics payload so every nested field the panel
 *  reads is present even from an older or partially failing node. */
export function normalizeProactiveDiagnostics(res: ProactiveDiagnosticsResponse): ProactiveDiagnosticsResponse {
  const diag = res?.diagnostics
  const material = diag?.material
  const rhythm = diag?.rhythm
  const delivery = res?.delivery
  const autonomyRaw = res?.autonomy
  const autonomy = autonomyRaw ? {
    tempo: autonomyRaw.tempo ?? 'off',
    effective_tempo: autonomyRaw.effective_tempo ?? autonomyRaw.tempo ?? 'off',
    enabled: autonomyRaw.enabled === true,
    paused: autonomyRaw.paused === true,
    primary: autonomyRaw.primary !== false,
    kinds: Array.isArray(autonomyRaw.kinds) ? autonomyRaw.kinds : [],
    blockers: Array.isArray(autonomyRaw.blockers) ? autonomyRaw.blockers : [],
    last_tick_at: typeof autonomyRaw.last_tick_at === 'number' ? autonomyRaw.last_tick_at : 0,
    last_proposal_at: typeof autonomyRaw.last_proposal_at === 'number' ? autonomyRaw.last_proposal_at : 0,
  } : undefined
  return {
    ok: res?.ok ?? true,
    ...(autonomy ? { autonomy } : {}),
    diagnostics: {
      paused: diag?.paused === true,
      tempo: diag?.tempo ?? 'off',
      can_speak: diag?.can_speak === true,
      reasons: Array.isArray(diag?.reasons) ? diag.reasons : [],
      material: {
        calendar_upcoming: typeof material?.calendar_upcoming === 'number' ? material.calendar_upcoming : 0,
        commitments_due: typeof material?.commitments_due === 'number' ? material.commitments_due : 0,
        ephemeral_due: typeof material?.ephemeral_due === 'number' ? material.ephemeral_due : 0,
        peer_notes: typeof material?.peer_notes === 'number' ? material.peer_notes : 0,
        pending_cards: typeof material?.pending_cards === 'number' ? material.pending_cards : 0,
        curiosity_ready: material?.curiosity_ready === true,
        candidate_ready: material?.candidate_ready === true,
      },
      relationship_stage: typeof diag?.relationship_stage === 'string' ? diag.relationship_stage : 'stranger',
      relationship_turns: typeof diag?.relationship_turns === 'number' ? diag.relationship_turns : 0,
      rhythm: {
        late_night_last_night: rhythm?.late_night_last_night === true,
        unanswered_streak: typeof rhythm?.unanswered_streak === 'number' ? rhythm.unanswered_streak : 0,
        budget_remaining: typeof rhythm?.budget_remaining === 'number' ? rhythm.budget_remaining : 0,
        quiet_hours: rhythm?.quiet_hours === true,
      },
      quiet_start_hour: typeof diag?.quiet_start_hour === 'number' ? diag.quiet_start_hour : 23,
      quiet_end_hour: typeof diag?.quiet_end_hour === 'number' ? diag.quiet_end_hour : 7,
      ...(typeof diag?.last_proactive_at === 'number' ? { last_proactive_at: diag.last_proactive_at } : {}),
      has_curiosity_topic: diag?.has_curiosity_topic === true,
      curiosity_allowed: diag?.curiosity_allowed === true,
    },
    delivery: {
      os_notify: delivery?.os_notify === true,
      push_enabled: delivery?.push_enabled === true,
      push_subscriptions: typeof delivery?.push_subscriptions === 'number' ? delivery.push_subscriptions : 0,
      ...(typeof delivery?.runner_active === 'boolean' ? { runner_active: delivery.runner_active } : {}),
    },
  }
}

export interface PendingGuardrails {
  hours: string
  hoursValid: boolean
  budgetK: string
}

/** A pointer moving focus to another control suppresses the custom input's
 *  blur autosave so the clicked control stays usable. When that control saves
 *  the policy, fold still-pending valid custom values into the payload unless
 *  the action explicitly owns (or already changed) that field. */
export function mergePendingGuardrails(
  next: AutonomyPolicy,
  current: AutonomyPolicy | null,
  pending: PendingGuardrails,
  explicit: ReadonlyArray<'hours' | 'budget'> = [],
): AutonomyPolicy {
  if (!current) return next
  const explicitSet = new Set(explicit)
  let merged = next
  const hoursChanged = (next.active_hours ?? '') !== (current.active_hours ?? '')
  if (!explicitSet.has('hours') && !hoursChanged && pending.hoursValid) {
    const clean = pending.hours.trim()
    if (clean !== (current.active_hours ?? '')) {
      merged = { ...merged, active_hours: clean }
    }
  }
  if (!explicitSet.has('budget') && next.daily_budget === current.daily_budget && pending.budgetK.trim() !== '') {
    const k = Number(pending.budgetK)
    if (Number.isFinite(k) && k >= 5 && k <= 10000) {
      const tokens = Math.round(k) * 1000
      if (tokens !== current.daily_budget) {
        merged = { ...merged, daily_budget_tier: 'custom', daily_budget: tokens }
      }
    }
  }
  return merged
}
