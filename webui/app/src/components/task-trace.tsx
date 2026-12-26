// SPDX-License-Identifier: AGPL-3.0-or-later

import type { ComponentChildren } from 'preact'
import { useMemo, useState } from 'preact/hooks'
import type { ScoredCandidate, Task, TraceEvent } from '../api/client'
import { locale, t } from '../i18n'
import { orbitPhaseFromTraces, useTraceForTask } from '../hooks'
import { AgentTag } from './agent-tag'
import { Icon } from './icons'
import { RouteComparison } from './route-comparison.tsx'
import { latestActivity } from './task-activity'
import { contextPercent } from './mission-overview'

// —---------------------------------------------------------------------------
// TaskTrace — the task detail page's 5-stage closed-loop execution strip.
//
// Translates internal orchestration traces into five plain-language stages:
//   Understand → Pick device → Work → Independent Check / Needs OK → Deliver
// Active connectors glow and flow; Tier-2 pauses surface as an amber safety
// shield; the expanded panel renders RouteComparison bars, check round pills,
// the safety shield callout, and the assistant focus window gauge.
// ---------------------------------------------------------------------------

type StepState = 'done' | 'active' | 'check' | 'warn' | 'failed' | 'idle'

interface Step {
  key: string
  label: string
  fact?: string
  /** Set when the fact is an agent's name — it is drawn as the agent chip
   *  rather than as grey text, so the one identity on the strip reads first. */
  agent?: string
  state: StepState
  /** Optional glyph override for shield/check emphasis. */
  icon?: 'shield' | 'check' | 'x' | 'sparkles'
  /** Tooltip when the fact is clipped. */
  hint?: string
}

interface CheckRoundView {
  round: number
  budget?: number
  status: 'passed' | 'continue' | 'review' | 'failed' | 'running'
  note?: string
}

interface ShieldOpView {
  op: string
  target?: string
  risk: string
}

/** Everything the strip and its detail panel read off one task. Split out of
 *  the component because the detail page now draws the two halves in different
 *  places — the strip as a card's always-visible lead, the cells inside that
 *  card's fold — and both must read the same derivation. */
export interface TraceModel {
  steps: Step[]
  round: string
  progress: number
  live: string
  running: boolean
  hasDetail: boolean
  classify: ClassifyData | null
  route: RouteData | null
  exec: ExecData | null
  supervision: SupervisionData | null
  checkRounds: CheckRoundView[]
  shieldOps: ShieldOpView[]
  ctxPct: number | null
  ctxCompacted: boolean
  verification: string
  classifyEv: TraceEvent | null
  routeEv: TraceEvent | null
  execEv: TraceEvent | null
  execLabel: string
}

export function useTaskTrace(task: Task): TraceModel {
  // Same seeding as the orbit: the task's newest event may be the only row
  // that says what a mid-flight run is doing on first paint.
  const seed = useMemo(() => {
    const arr = [...(task.traces ?? [])]
    if (task.last_event && !arr.some((e) => e.id === task.last_event!.id)) arr.push(task.last_event)
    return arr
  }, [task.traces, task.last_event])
  const traces = useTraceForTask(task.id, seed)

  const classifyEv = useMemo(() => firstEvent(traces, 'classify_result'), [traces])
  const routeEv = useMemo(() => firstEvent(traces, 'route_decision'), [traces])
  const execEv = useMemo(() => lastEvent(traces, 'exec_agent_start'), [traces])
  const judgeEv = useMemo(() => lastEvent(traces, 'judge_start'), [traces])
  const classify = (classifyEv?.data ?? null) as ClassifyData | null
  const route = (routeEv?.data ?? null) as RouteData | null
  const exec = useMemo(() => {
    const start = (execEv?.data ?? null) as ExecData | null
    const profile = lastEvent(traces, 'adapter_execution_profile')
    if (!profile || profile.id < (execEv?.id ?? 0) || (task.attempt_id && profile.data?.attempt_id !== task.attempt_id)) return start
    const launch = profile.data?.profile
    if (!launch?.agent) return start
    return { ...start, agent: launch.agent, adapter: launch.adapter, model: launch.model_preference || undefined }
  }, [execEv, traces, task.attempt_id])
  const supervision = useMemo(
    () => lastData<SupervisionData>(traces, 'supervision_round'),
    [traces],
  )

  const checkRounds = useMemo<CheckRoundView[]>(() => {
    const rows: CheckRoundView[] = []
    for (const ev of traces) {
      if (ev?.type === 'supervision_round') {
        const d = (ev.data ?? {}) as SupervisionData
        const v = (d.verdict_status ?? d.verdict ?? '').toLowerCase()
        const status: CheckRoundView['status'] =
          v === 'done' || v === 'passed' || v === 'ok'
            ? 'passed'
            : v === 'review'
              ? 'review'
              : v === 'failed' || v === 'fail'
                ? 'failed'
                : 'continue'
        rows.push({
          round: typeof d.round === 'number' && d.round > 0 ? d.round : rows.length + 1,
          budget: d.budget,
          status,
          note: d.judge_summary,
        })
      }
    }
    if (judgeEv && (rows.length === 0 || (judgeEv.id ?? 0) > (lastEvent(traces, 'supervision_round')?.id ?? 0))) {
      const jd = (judgeEv.data ?? {}) as { round?: number; budget?: number }
      rows.push({
        round: typeof jd.round === 'number' && jd.round > 0 ? jd.round : rows.length + 1,
        budget: jd.budget,
        status: 'running',
      })
    }
    return rows
  }, [traces, judgeEv])

  const shieldOps = useMemo<ShieldOpView[]>(() => {
    const ops: ShieldOpView[] = []
    for (const ev of traces) {
      if (ev?.type !== 'tier2_triggered') continue
      const d = (ev.data ?? {}) as { operations?: Array<{ op?: string; target?: string; risk?: string }>; op?: string; target?: string; risk?: string }
      if (Array.isArray(d.operations) && d.operations.length > 0) {
        for (const item of d.operations) {
          if (item?.op) ops.push({ op: item.op, target: item.target, risk: item.risk || 'high' })
        }
      } else if (d.op) {
        ops.push({ op: d.op, target: d.target, risk: d.risk || 'high' })
      }
    }
    return ops
  }, [traces])

  const ctxPct = useMemo(() => contextPercent(task), [task])
  const ctxCompacted = useMemo(
    () => traces.some((e) => e?.type === 'context_overflow' && (e.data as { action?: string } | undefined)?.action === 'compact_retry'),
    [traces],
  )

  const state = task.state
  const running = state === 'running' || state === 'dispatched' || state === 'waiting_context'
  const queued = state === 'queued' || state === 'submitted'
  const failed = state === 'failed' || state === 'cancelled' || state === 'expired'
  const inReview = state === 'review'
  const done = state === 'done'
  const settled = done || inReview
  const checkingNow =
    running &&
    Boolean(judgeEv) &&
    (judgeEv?.id ?? 0) >= (lastEvent(traces, 'supervision_round')?.id ?? 0)

  const live = useMemo(() => (running ? latestActivity(traces, task) : ''), [running, traces, task])
  const execLabel = settled || failed ? t('orbit.step.execEnded') : t('viz.step.work')
  const classifyText = useMemo(() => (classify ? classifyFact(classify) : undefined), [classify])
  const verification = task.verification || ''

  const steps = useMemo<Step[]>(() => {
    const out: Step[] = []
    // 1. Understand
    out.push({
      key: 'understand',
      label: t('viz.step.understand'),
      fact: classifyText,
      state: 'done',
      icon: 'check',
      hint: classify?.plan_goal ?? classify?.note ?? classify?.label,
    })
    // 2. Pick device
    out.push({
      key: 'route',
      label: t('viz.step.pickDevice'),
      fact: route ? routedName(route) : exec?.node_name || t('viz.step.directLocal'),
      state: 'done',
      icon: 'check',
    })
    // 3. Work
    const workState: StepState = failed && checkRounds.length === 0
      ? 'failed'
      : done || inReview || checkingNow
        ? 'done'
        : running
          ? 'active'
          : 'idle'
    out.push({
      key: 'exec',
      label: execLabel,
      fact: exec?.agent || (queued ? t('detail.trace.waiting') : undefined),
      agent: exec?.agent,
      state: workState,
      icon: workState === 'done' ? 'check' : workState === 'failed' ? 'x' : undefined,
    })
    // 4. Independent check / Needs your OK
    const hasShield = shieldOps.length > 0 || inReview
    const checkState: StepState = inReview
      ? 'warn'
      : checkingNow
        ? 'check'
        : done
          ? 'done'
          : failed && checkRounds.length > 0
            ? 'failed'
            : 'idle'
    out.push({
      key: 'check',
      label: inReview ? t('viz.step.needsYou') : t('viz.step.check'),
      state: checkState,
      icon: hasShield ? 'shield' : checkState === 'done' ? 'check' : checkState === 'failed' ? 'x' : checkState === 'check' ? 'sparkles' : undefined,
      fact: checkRounds.length > 0 && !inReview
        ? t('viz.check.round', { n: checkRounds[checkRounds.length - 1]!.round })
        : undefined,
    })
    // 5. Deliver
    const deliverState: StepState = done ? 'done' : failed ? 'failed' : 'idle'
    const deliverFact = done
      ? verification === 'verified'
        ? t('viz.step.verified')
        : verification === 'unverified'
          ? t('viz.step.unverified')
          : undefined
      : undefined
    out.push({
      key: 'deliver',
      label: t('viz.step.deliver'),
      fact: deliverFact,
      state: deliverState,
      icon: done ? (verification === 'verified' ? 'shield' : 'check') : failed ? 'x' : undefined,
    })
    return out
  }, [
    classify,
    classifyText,
    route,
    exec,
    done,
    inReview,
    failed,
    running,
    queued,
    checkingNow,
    checkRounds,
    shieldOps.length,
    execLabel,
    verification,
  ])

  const round =
    supervision?.round !== undefined && supervision?.budget !== undefined
      ? t('viz.check.roundOf', { n: String(supervision.round), budget: String(supervision.budget) })
      : ''

  const progress = useMemo(
    () => (done ? 100 : inReview ? 76 : checkingNow ? 86 : running ? progressOf(traces, task.state, supervision) : 0),
    [done, inReview, checkingNow, running, traces, task.state, supervision],
  )

  const hasDetail = Boolean(
    route ||
      classify?.plan_goal ||
      classify?.note ||
      supervision?.judge_summary ||
      supervision?.verdict_status ||
      checkRounds.length > 0 ||
      shieldOps.length > 0 ||
      ctxPct !== null ||
      ctxCompacted,
  )

  return {
    steps,
    round,
    progress,
    live,
    running,
    hasDetail,
    classify,
    route,
    exec,
    supervision,
    checkRounds,
    shieldOps,
    ctxPct,
    ctxCompacted,
    verification,
    classifyEv,
    routeEv,
    execEv,
    execLabel,
  }
}

/** The strip itself: [step] ─ [step] ─ [step], the facts that vary attached to
 *  their step, the live status on the right. This is the half that earns its
 *  place above a fold — the cells below it are reference material, which is
 *  why the detail page keeps the strip in a card's lead and the cells inside
 *  that card's fold. */
export function TraceStrip({
  model,
  label,
  tail,
}: {
  model: TraceModel
  /** Left-hand label. Omitted when the host panel already names the section. */
  label?: string
  /** Extra controls after the live status (the standalone strip's chevron). */
  tail?: ComponentChildren
}) {
  const { steps, live, round, running, progress } = model
  return (
    <>
      <div class="tt-row">
        {label && <span class="tt-label">{label}</span>}

        <ol class="tt-steps">
          {steps.map((s, i) => {
            const prev = i > 0 ? steps[i - 1] : undefined
            const linkClass =
              prev?.state === 'done' && s.state === 'done'
                ? 'is-done'
                : s.state === 'warn'
                  ? 'is-warn'
                  : s.state === 'active' || s.state === 'check'
                    ? 'is-flowing'
                    : ''
            return (
              <li key={s.key} class={`tt-step is-${s.state}`}>
                {i > 0 && <span class={`tt-link${linkClass ? ` ${linkClass}` : ''}`} aria-hidden="true" />}
                <span class="tt-dot" aria-hidden="true">
                  {s.icon ? (
                    <Icon name={s.icon} size={8} />
                  ) : s.state === 'done' ? (
                    <Icon name="check" size={8} />
                  ) : s.state === 'failed' ? (
                    <Icon name="x" size={8} />
                  ) : null}
                </span>
                <span class="tt-name">{s.label}</span>
                {s.agent ? (
                  <AgentTag name={s.agent} />
                ) : (
                  s.fact && (
                    <span class="tt-fact" title={s.hint ?? s.fact}>
                      {s.fact}
                    </span>
                  )
                )}
              </li>
            )
          })}
        </ol>

        <span class="tt-tail">
          {live && (
            <span class="tt-live" role="status">
              <span class="live-dot beating" aria-hidden="true" />
              <span class="tt-live-text">{live}</span>
            </span>
          )}
          {round && <span class="tt-meta">{round}</span>}
          {running && <span class="tt-meta tt-pct">{progress}%</span>}
          {tail}
        </span>
      </div>

      {running && (
        <span
          class="tt-progress"
          role="progressbar"
          aria-valuenow={progress}
          aria-valuemin={0}
          aria-valuemax={100}
          aria-label={t('orbit.summary.progress', { pct: progress })}
        >
          <span class="tt-progress-fill" style={`--prog:${progress}%`} />
        </span>
      )}
    </>
  )
}

/** The cells behind the strip — one per step, every fact the trace carries. */
export function TraceDetail({ model }: { model: TraceModel }) {
  const {
    classify,
    route,
    exec,
    checkRounds,
    shieldOps,
    ctxPct,
    ctxCompacted,
    classifyEv,
    routeEv,
    execEv,
    execLabel,
  } = model
  const classifyText = classify ? classifyFact(classify) : undefined
  return (
    <div class="tt-detail">
      <TraceCell label={t('viz.step.understand')} at={classifyEv?.ts}>
        {classify ? (
          <>
            {classifyText && <span class="tt-lead">{classifyText}</span>}
            <KV k={t('detail.trace.goal')} v={classify.plan_goal} />
            <KV k={t('detail.trace.note')} v={classify.note ?? classify.label} />
            <KV k={t('detail.trace.stages')} v={stagesOf(classify)} />
            {!classifyText &&
              !classify.plan_goal &&
              !classify.note &&
              !classify.label &&
              !stagesOf(classify) && <span class="dim">—</span>}
          </>
        ) : (
          <span class="dim">{t('viz.step.directLocal')}</span>
        )}
      </TraceCell>

      {route && (
        <TraceCell label={t('viz.step.pickDevice')} at={routeEv?.ts}>
          <RouteComparison
            candidates={route.candidates}
            chosenId={routedId(route)}
            action={route.action}
          />
        </TraceCell>
      )}

      <TraceCell label={execLabel} at={execEv?.ts}>
        {exec?.agent && <AgentTag name={exec.agent} />}
        <KV k={t('detail.model')} v={exec?.model} mono />
        <KV k={t('detail.adapter')} v={exec?.adapter} mono />
        <KV k={t('detail.node')} v={exec?.node_name ? `@${exec.node_name}` : ''} mono />
        <KV k={t('detail.trace.tier')} v={tierOf(exec)} />
        <KV k={t('detail.trace.access')} v={accessOf(exec)} />
        <KV k={t('detail.workdir')} v={exec?.workdir} mono />

        {ctxPct !== null && (
          <div class={`vc-ctx${ctxPct >= 80 ? ' is-high' : ''}`}>
            <div class="vc-ctx-head">
              <span>{t('viz.check.ctxTitle')}</span>
              <span class="mono">{ctxPct}%</span>
            </div>
            <div
              class="vc-ctx-track"
              role="progressbar"
              aria-valuenow={ctxPct}
              aria-valuemin={0}
              aria-valuemax={100}
            >
              <div class="vc-ctx-fill" style={{ width: `${ctxPct}%` }} />
            </div>
          </div>
        )}
        {ctxCompacted && (
          <span class="vc-compact-badge">
            <Icon name="sparkles" size={10} />
            {t('viz.check.ctxCompacted')}
          </span>
        )}

        {shieldOps.length > 0 && (
          <div class="vc-shield" role="region" aria-label={t('viz.shield.title')}>
            <div class="vc-shield-head">
              <Icon name="shield" size={13} />
              <span>{t('viz.shield.title')}</span>
            </div>
            <p class="vc-shield-hint">{t('viz.shield.hint')}</p>
            <ul class="vc-shield-ops">
              {shieldOps.map((item, idx) => {
                const riskKey =
                  item.risk === 'high'
                    ? 'viz.shield.riskHigh'
                    : item.risk === 'low'
                      ? 'viz.shield.riskLow'
                      : 'viz.shield.riskMedium'
                return (
                  <li key={`${item.op}-${idx}`} class="vc-shield-op">
                    <span class={`vc-risk${item.risk === 'high' ? ' is-high' : ''}`}>{t(riskKey)}</span>
                    <span class="mono">{item.target ? `${item.op}: ${item.target}` : item.op}</span>
                  </li>
                )
              })}
            </ul>
          </div>
        )}

        {checkRounds.length > 0 && (
          <div class="vc-rounds">
            <span class="vc-rounds-title">{t('viz.check.title')}</span>
            <div class="vc-round-list">
              {checkRounds.map((r, idx) => (
                <div key={`${r.round}-${idx}`} class={`vc-round-pill is-${r.status}`}>
                  <div class="vc-round-head">
                    <span>
                      {r.budget
                        ? t('viz.check.roundOf', { n: r.round, budget: r.budget })
                        : t('viz.check.round', { n: r.round })}
                    </span>
                    <span>
                      {t(
                        r.status === 'running'
                          ? 'viz.check.running'
                          : r.status === 'passed'
                            ? 'viz.check.passed'
                            : r.status === 'review'
                              ? 'viz.check.review'
                              : r.status === 'failed'
                                ? 'viz.check.failed'
                                : 'viz.check.continue',
                      )}
                    </span>
                  </div>
                  {r.note && <span class="vc-round-note">{r.note}</span>}
                </div>
              ))}
            </div>
          </div>
        )}
      </TraceCell>
    </div>
  )
}

/** The strip as one self-contained block, with its own fold — what the chat
 *  card mounts. `bare` is the card's variant: no label, no chevron, detail
 *  always open, because the card's own panel is already the fold. */
export function TaskTrace({
  task,
  defaultOpen,
  bare,
}: {
  task: Task
  defaultOpen?: boolean
  bare?: boolean
}) {
  const model = useTaskTrace(task)
  const [unfolded, setUnfolded] = useState(Boolean(defaultOpen))
  const open = bare || unfolded
  return (
    <section class="tt" aria-label={t('detail.trace')}>
      <TraceStrip
        model={model}
        label={bare ? undefined : t('detail.trace')}
        tail={
          model.hasDetail && !bare ? (
            <button
              type="button"
              class={'tt-toggle' + (open ? ' is-open' : '')}
              aria-expanded={open}
              aria-label={t('detail.trace.detail')}
              title={t('detail.trace.detail')}
              onClick={() => setUnfolded((v) => !v)}
            >
              <Icon name="chevron-down" size={14} />
            </button>
          ) : undefined
        }
      />
      {open && model.hasDetail && <TraceDetail model={model} />}
    </section>
  )
}

function TraceCell({
  label,
  at,
  children,
}: {
  label: string
  /** When this step happened, on the cell's label row. A chain of steps with
   *  no clock on it cannot answer "how long did routing take". */
  at?: number
  children: ComponentChildren
}) {
  return (
    <div class="tt-cell">
      <span class="tt-cell-label">
        {label}
        {at ? <span class="tt-cell-at">{clock(at)}</span> : null}
      </span>
      {children}
    </div>
  )
}

/** One labelled fact inside a cell: label in the muted tier, value beside it.
 *  Renders nothing when there is no value — a row of dashes is not a fact. */
function KV({ k, v, mono }: { k: string; v?: string; mono?: boolean }) {
  if (!v) return null
  return (
    <span class="tt-kv">
      <span class="tt-k">{k}</span>
      <span class={'tt-v' + (mono ? ' mono' : '')} title={v}>
        {v}
      </span>
    </span>
  )
}

/** Clock time of a trace stamp, in the reader's locale. The date is left out
 *  on purpose: every step of one task happens inside one sitting. */
function clock(ts: number): string {
  const d = new Date(ts * 1000)
  if (Number.isNaN(d.getTime())) return ''
  try {
    return d.toLocaleTimeString(locale(), {
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
    })
  } catch {
    return ''
  }
}

/** "1 · agent" — the scheduler tier plus the plan kind it implies. Both come
 *  from the same decision and read as one fact. */
function tierOf(exec: ExecData | null): string {
  const parts: string[] = []
  if (typeof exec?.tier === 'number') parts.push(String(exec.tier))
  if (exec?.plan_kind) parts.push(exec.plan_kind)
  return parts.join(' · ')
}

/** Whether the run was allowed to act, and whether it was confined. Two flags
 *  that read as one line: "已授权 · 未受限" answers "could this have touched
 *  anything" at a glance. */
function accessOf(exec: ExecData | null): string {
  if (!exec) return ''
  const parts: string[] = []
  if (typeof exec.authorized === 'boolean') {
    parts.push(exec.authorized ? t('detail.trace.authorized') : t('detail.trace.unauthorized'))
  }
  if (typeof exec.restricted === 'boolean') {
    parts.push(exec.restricted ? t('detail.trace.restricted') : t('detail.trace.unrestricted'))
  }
  return parts.join(' · ')
}

/** Stage count, when the classifier reported one. */
function stagesOf(c: ClassifyData): string {
  const n = c.stages_count ?? c.stage_count
  return typeof n === 'number' && n > 0 ? String(n) : ''
}

// —---------------------------------------------------------------------------
// Data shapes — the trace payloads this strip reads. Kept local and narrow:
// the orbit has its own copies for the chat card.
// ---------------------------------------------------------------------------

interface ClassifyData {
  kind?: string
  class?: string
  note?: string
  label?: string
  plan_goal?: string
  stages_count?: number
  stage_count?: number
  tool_count?: number
  tools?: unknown[]
}

interface RouteData {
  action?: string
  /** The wire key the scheduler emits (submit.go); `target`/`chosen` stay as
   *  fallbacks for traces written before the name settled. */
  target_node?: string
  target?: string
  chosen?: string
  candidates?: ScoredCandidate[]
}

/** The exec_agent_start payload (submit.go / the adapter's own start frame).
 *  Everything here was already on the wire; the panel used to read only the
 *  first two fields of it. */
interface ExecData {
  prompt_bytes?: number
  loaded_skills?: { name: string }[]
  agent?: string
  node_name?: string
  model?: string
  adapter?: string
  workdir?: string
  /** Scheduler tier: 1 = local-direct, 2 = routed, 3 = plan. */
  tier?: number
  /** "agent" | "plan" — what shape the run was given. */
  plan_kind?: string
  authorized?: boolean
  restricted?: boolean
}

interface SupervisionData {
  round?: number
  budget?: number
  verdict?: string
  verdict_status?: string
  judge_summary?: string
}

function classifyFact(c: ClassifyData): string | undefined {
  switch (c.kind ?? c.class) {
    case 'answer':
      return t('orbit.classify.answer')
    case 'tool':
    case 'tool_call': {
      const n = c.tool_count ?? (Array.isArray(c.tools) ? c.tools.length : 0)
      return n > 0 ? t('orbit.classify.toolN', { n }) : t('orbit.classify.tool')
    }
    case 'task':
      // Deliberately blank — see the classifyText note above.
      return undefined
    case 'plan':
      return t('orbit.classify.plan', { n: c.stages_count ?? c.stage_count ?? 1 })
    default:
      return undefined
  }
}

/** Coarse completion for the strip's hairline bar: the phase ramp the orbit
 *  uses, with the supervision round as partial credit inside execution. */
function progressOf(
  traces: TraceEvent[],
  state: string | undefined,
  sup: SupervisionData | null,
): number {
  const phase = orbitPhaseFromTraces(traces, state)
  if (phase === null) return 0
  if (phase >= 3) return 100
  let p = [10, 35, 60][phase] ?? 0
  if (phase === 2 && sup?.round !== undefined && sup?.budget !== undefined) {
    const budget = Math.max(1, sup.budget)
    p = Math.min(98, p + (sup.round / budget) * (100 - p) * 0.9)
  }
  return Math.max(0, Math.min(100, Math.round(p)))
}

/** The node id the route picked, or undefined when the decision was a
 *  decline or carried no target. */
function routedId(route: RouteData): string | undefined {
  return route.target_node ?? route.target ?? route.chosen
}

/** The picked node as a display name: `target_node` is an id, and the
 *  candidate list maps it to the name the operator chose. A decline resolves
 *  to undefined rather than to the top candidate — naming one anyway would
 *  claim a route that never happened. */
function routedName(route: RouteData): string | undefined {
  const id = routedId(route)
  if (id) return route.candidates?.find((c) => c.node_id === id)?.node_name ?? id
  if (route.action === 'decline') return undefined
  return route.candidates?.[0]?.node_name ?? route.candidates?.[0]?.node_id
}

/** The first frame of a kind — the whole row, not just its payload: the cell
 *  header stamps the step with `ts`, which the data alone does not carry. */
function firstEvent(traces: TraceEvent[], type: TraceEvent['type']): TraceEvent | null {
  for (const e of traces) if (e?.type === type) return e
  return null
}

function lastData<T>(traces: TraceEvent[], type: TraceEvent['type']): T | null {
  for (let i = traces.length - 1; i >= 0; i--) {
    const e = traces[i]
    if (e?.type === type) return (e.data ?? null) as T | null
  }
  return null
}

function lastEvent(traces: TraceEvent[], type: string): TraceEvent | null {
  for (let i = traces.length - 1; i >= 0; i--) { const event = traces[i]; if (event?.type === type) return event }
  return null
}
