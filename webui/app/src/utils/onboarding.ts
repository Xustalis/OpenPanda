// SPDX-License-Identifier: AGPL-3.0-or-later

import type { InterviewChange, InterviewFocus, OnboardingState } from '../api/client'

export interface OnboardingGate {
  /** Consent is missing or stale — something must still be acknowledged. */
  needsWizard: boolean
  /** The user has already answered something, so this is not a fresh install. */
  recorded: boolean
  /** Fresh install: the wizard opens without a click. */
  firstRun: boolean
  /** A recorded user with stale consent: open only at the terms step. */
  termsOnly: boolean
  /** Which banner the page should show when the modal is closed. */
  banner: 'terms' | 'model' | 'none'
}

/** Decide how the first-run gate behaves for one onboarding payload.
 *
 *  Consent, not wizard completion, is the hard gate. But an explicit dismissal
 *  is itself an answer: re-opening the full wizard on every page load for
 *  someone who already clicked "not now" is nagging, not consent. A dismissed
 *  install therefore gets a banner whose CTA reopens the wizard — the terms
 *  step stays one click away without blocking the console. */
export function onboardingGate(state: OnboardingState): OnboardingGate {
  const current = state.terms_version_current ?? 0
  const termsCurrent = state.terms_accepted && (state.terms_version ?? 0) >= current
  const needsWizard = !termsCurrent
  const recorded = Boolean(
    state.onboarded || state.terms_accepted || state.model_configured || state.locale,
  )
  return {
    needsWizard,
    recorded,
    firstRun: needsWizard && !recorded,
    termsOnly: needsWizard && recorded,
    banner: needsWizard ? 'terms' : state.model_configured ? 'none' : 'model',
  }
}

/** The full-screen setup flow (model → conversation) runs until the user
 *  finishes it or skips it. Both outcomes record `onboarded: true`, so that
 *  flag is the only gate the shell has to check. */
export function setupRequired(state: OnboardingState): boolean {
  return !state.onboarded
}

/** Pick at most one optional question from the first response. Choose before
 * editing so deleting a suggestion or retrying a partial save never re-asks it. */
export function interviewFollowUp(focus: InterviewFocus, changes: InterviewChange[]) {
  if (focus !== 'intro') return null
  if (!changes.some(c => c.kind === 'routine')) return 'routine'
  if (!changes.some(c => c.kind === 'preference')) return 'preference'
  return null
}

const SINGLETON_INTERVIEW_KINDS = new Set<InterviewChange['kind']>([
  'user_name',
  'panda_name',
  'about',
  'approval_mode',
  'sandbox_mode',
  'autonomy_tempo',
  'theme',
])

/** Merge newly extracted suggestions into the live configuration blueprint.
 *  Singleton fields replace earlier values; list fields deduplicate by
 *  normalized text while preserving origin and reason metadata. */
export function mergeInterviewChanges(
  existing: InterviewChange[],
  incoming: InterviewChange[],
  maxItems = 14,
): InterviewChange[] {
  const next = existing.map(item => ({ ...item }))
  for (const raw of incoming) {
    const value = raw.value.trim()
    if (!value) continue
    const entry: InterviewChange = { kind: raw.kind, value }
    if (raw.origin) entry.origin = raw.origin
    if (raw.reason?.trim()) entry.reason = raw.reason.trim()
    if (SINGLETON_INTERVIEW_KINDS.has(raw.kind)) {
      const idx = next.findIndex(item => item.kind === raw.kind)
      if (idx >= 0) next[idx] = entry
      else if (next.length < maxItems) next.push(entry)
      continue
    }
    const lower = value.toLocaleLowerCase()
    const duplicate = next.some(
      item => item.kind === raw.kind && item.value.trim().toLocaleLowerCase() === lower,
    )
    if (!duplicate && next.length < maxItems) {
      next.push(entry)
    }
  }
  return next
}

/** Measure how complete the core onboarding blueprint is across 5 dimensions:
 *  identity (name/about), style/routine, approval, sandbox, and autonomy. */
export function blueprintReadiness(changes: InterviewChange[]): { pct: number; covered: number; total: number } {
  const total = 5
  let covered = 0
  if (changes.some(c => c.kind === 'user_name' || c.kind === 'about')) covered += 1
  if (changes.some(c => c.kind === 'preference' || c.kind === 'routine')) covered += 1
  if (changes.some(c => c.kind === 'approval_mode')) covered += 1
  if (changes.some(c => c.kind === 'sandbox_mode')) covered += 1
  if (changes.some(c => c.kind === 'autonomy_tempo')) covered += 1
  return { pct: Math.round((covered / total) * 100), covered, total }
}
