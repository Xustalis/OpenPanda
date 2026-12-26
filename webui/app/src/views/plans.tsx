// SPDX-License-Identifier: AGPL-3.0-or-later

import { useState } from 'preact/hooks'
import { api, type PlanStage, type PlanSummary } from '../api/client'
import { useAsync, useChangeSignal, useLocaleRerender } from '../hooks'
import { t } from '../i18n'
import { navigate } from '../nav'
import { Icon } from '../components/icons'
import { planLayout } from '../components/plan-layout'

/** Plans are a second lens on the task centre, not a separate destination.
 *  The optional id set comes from the same project/device-filtered task list
 *  as the kanban, so switching lenses never silently drops the active scope. */
export function PlansView({
  head = true,
  planIds,
  filtered = false,
}: {
  head?: boolean
  planIds?: Set<string>
  filtered?: boolean
}) {
  useLocaleRerender()
  const change = useChangeSignal()
  const { data: plans, error } = useAsync(() => api.plans(), [], change)
  const [openId, setOpenId] = useState<string | null>(null)
  const visible = planIds ? plans?.filter((p) => planIds.has(p.plan_id)) : plans

  return (
    <section class="plans-section">
      {head && (
        <>
          <h1 class="page-title">{t('plans.title')}</h1>
          <p class="page-sub">{t('plans.subtitle')}</p>
        </>
      )}

      {error && <p class="gate-error">{error}</p>}
      {!error && !visible && <p class="dim">{t('common.loading')}</p>}
      {visible && visible.length === 0 && (
        <div class="plan-empty">
          <Icon name="route" size={22} />
          <p>{filtered ? t('plans.emptyFiltered') : t('plans.empty')}</p>
        </div>
      )}

      <div class="plan-list">
        {visible?.map((p) => (
          <PlanCard
            key={p.plan_id}
            plan={p}
            open={openId === p.plan_id}
            onToggle={() => setOpenId(openId === p.plan_id ? null : p.plan_id)}
          />
        ))}
      </div>
    </section>
  )
}

function PlanCard(props: { plan: PlanSummary; open: boolean; onToggle: () => void }) {
  const { plan: p } = props
  const remainingScope = p.stages - (p.withdrawn ?? 0)
  const pct = remainingScope > 0 ? Math.round((p.done / remainingScope) * 100) : 0
  return (
    <div class={`card plan-card${props.open ? ' open' : ''}`}>
      <button class="plan-card-head" onClick={props.onToggle} aria-expanded={props.open}>
        <div class="plan-card-main">
          <div class="plan-goal">{p.goal || p.plan_id}</div>
          <div class="plan-meta dim">
            <span class="mono">{p.plan_id.slice(0, 12)}</span>
            {' · '}
            {t('plans.stageCount', { n: p.stages })}
            {' · '}
            {fmtAgo(p.updated_at)}
          </div>
        </div>
        <div class="plan-stats">
          {p.running > 0 && <span class="badge blue">{p.running} {t('plans.running')}</span>}
          {p.review > 0 && <span class="badge yellow">{p.review} {t('plans.review')}</span>}
          {p.failed > 0 && <span class="badge red">{p.failed} {t('plans.failed')}</span>}
          {(p.withdrawn ?? 0) > 0 && <span class="badge">{p.withdrawn} {t('plans.withdrawn')}</span>}
          <span class="badge green">{p.done}/{remainingScope}</span>
        </div>
        <div class="plan-progress" aria-hidden="true">
          <div class="plan-progress-fill" style={{ width: `${pct}%` }} />
        </div>
      </button>
      {props.open && <PlanStages id={p.plan_id} />}
    </div>
  )
}

function PlanStages(props: { id: string }) {
  const change = useChangeSignal()
  const { data: detail, error } = useAsync(() => api.plan(props.id), [props.id], change)
  if (error) return <p class="gate-error plan-stage-err">{error}</p>
  if (!detail) return <p class="dim plan-stage-err">{t('common.loading')}</p>
  return (
    <>
    <PlanGraph stages={detail.stages} />
    <ol class="plan-stages">
      {detail.stages.map((s) => (
        <StageRow key={s.stage} stage={s} />
      ))}
    </ol>
    </>
  )
}

function lineageOf(stages: PlanStage[], rootId: string | null): Set<string> {
  const lit = new Set<string>()
  if (!rootId) return lit
  const byId = new Map(stages.map((s) => [s.stage, s]))
  lit.add(rootId)
  // Upstream walk
  const upQueue = [rootId]
  while (upQueue.length > 0) {
    const cur = byId.get(upQueue.pop()!)
    for (const need of cur?.needs ?? []) {
      if (!lit.has(need)) {
        lit.add(need)
        upQueue.push(need)
      }
    }
  }
  // Downstream walk
  const downQueue = [rootId]
  while (downQueue.length > 0) {
    const curId = downQueue.pop()!
    for (const s of stages) {
      if ((s.needs ?? []).includes(curId) && !lit.has(s.stage)) {
        lit.add(s.stage)
        downQueue.push(s.stage)
      }
    }
  }
  return lit
}

function edgeStateClass(fromState: string, toState: string): 'done' | 'active' | 'review' | 'idle' {
  if (toState === 'review') return 'review'
  if (fromState === 'done' && (toState === 'running' || toState === 'dispatched')) return 'active'
  if (fromState === 'done' && toState === 'done') return 'done'
  return 'idle'
}

function PlanGraph({ stages }: { stages: PlanStage[] }) {
  const graph = planLayout(stages)
  const [focusId, setFocusId] = useState<string | null>(null)
  const lit = lineageOf(stages, focusId)
  const hasFocus = focusId !== null

  return (
    <div class="plan-graph-wrap">
      <p class="dim">{t('viz.plan.lineageHint')}</p>
      {graph.incomplete && <p role="status">{t('plans.flowIncomplete')}</p>}
      <div class="plan-graph-scroll" role="region" tabIndex={0} aria-label={t('plans.flow')}>
        <div class="plan-graph" style={{ width: graph.width, height: graph.height }}>
          <svg width={graph.width} height={graph.height} aria-hidden="true">
            {graph.edges.map(({ from, to }) => {
              const x = from.x + 232
              const y = from.y + 50
              const endX = to.x
              const endY = to.y + 50
              const d = `M ${x} ${y} C ${x + 22} ${y}, ${endX - 22} ${endY}, ${endX} ${endY}`
              const kind = edgeStateClass(from.stage.state, to.stage.state)
              const edgeLit = hasFocus && lit.has(from.stage.stage) && lit.has(to.stage.stage)
              const edgeDim = hasFocus && !edgeLit
              const hasArtifact = Boolean(
                from.stage.output_artifact &&
                  to.stage.inputs?.some((inp) => inp.hash === from.stage.output_artifact || inp.stage === from.stage.stage),
              )
              const mx = (x + endX) / 2
              const my = (y + endY) / 2
              return (
                <g
                  key={from.stage.stage + ':' + to.stage.stage}
                  class={`plan-edge-g is-${kind}${edgeDim ? ' is-dim' : ''}${edgeLit ? ' is-lit' : ''}`}
                >
                  <path class={`plan-edge is-${kind}`} d={d} />
                  {kind === 'active' && !edgeDim && (
                    <circle class="plan-edge-packet" r={3.5}>
                      <animateMotion dur="1.8s" repeatCount="indefinite" {...({ path: d } as Record<string, string>)} />
                    </circle>
                  )}
                  {hasArtifact && (
                    <g class="plan-artifact-pill" transform={`translate(${mx}, ${my})`}>
                      <rect x={-11} y={-8} width={22} height={16} rx={8} />
                      <text text-anchor="middle" y={3.5} aria-label={t('viz.plan.artifactHandoff')}>
                        ●
                      </text>
                      <title>{t('viz.plan.artifactHandoff')}</title>
                    </g>
                  )}
                </g>
              )
            })}
          </svg>
          {graph.nodes.map(({ stage: s, x, y }) => {
            const nodeDim = hasFocus && !lit.has(s.stage)
            const nodeLit = hasFocus && lit.has(s.stage)
            return (
              <button
                key={s.stage}
                class={`plan-graph-node state-${s.state}${nodeDim ? ' is-dim' : ''}${nodeLit ? ' is-lit' : ''}`}
                style={{ left: x, top: y }}
                onMouseEnter={() => setFocusId(s.stage)}
                onMouseLeave={() => setFocusId((cur) => (cur === s.stage ? null : cur))}
                onFocus={() => setFocusId(s.stage)}
                onBlur={() => setFocusId((cur) => (cur === s.stage ? null : cur))}
                onClick={() => navigate({ view: 'detail', id: s.task_id })}
              >
                <span class="plan-graph-status">
                  <span class={`badge state-${s.state}`}>{t(`state.${s.state}`, s.state)}</span>
                  {s.final && <span>{t('plans.final')}</span>}
                </span>
                <strong>{s.title || s.stage}</strong>
                <span class="dim mono" title={stageDevice(s)}>{stageDevice(s)}</span>
              </button>
            )
          })}
        </div>
      </div>
    </div>
  )
}

function StageRow(props: { stage: PlanStage }) {
  const s = props.stage
  return (
    <li class={`plan-stage state-${s.state}`}>
      <div class="plan-stage-head">
        <span class={`badge state-${s.state}`}>{t(`state.${s.state}`, s.state)}</span>
        <span class="stage-name">{s.title || s.stage}</span>
        {s.final && <span class="badge accent">{t('plans.final')}</span>}
        {(s.executor || s.target) && <span class="stage-owner mono" title={stageDevice(s)}><Icon name="network" size={11} /> {stageDevice(s)}</span>}
        <button
          class="btn small ghost"
          onClick={() => navigate({ view: 'detail', id: s.task_id })}
        >
          {t('plans.openTask')}
        </button>
      </div>
      {(s.needs?.length || s.output_artifact || s.inputs?.length) && (
        <div class="plan-stage-detail dim">
          {s.needs && s.needs.length > 0 && (
            <span>
              {t('plans.needs')}: <span class="mono">{s.needs.join(', ')}</span>
            </span>
          )}
          {s.inputs && s.inputs.length > 0 && (
            <span>
              {t('plans.inputs')}:{' '}
              <span class="mono">
                {s.inputs.map((i) => `${i.stage ?? '?'}:${i.hash.slice(0, 8)}`).join(', ')}
              </span>
            </span>
          )}
          {s.output_artifact && (
            <span>
              {t('plans.output')}: <span class="mono">{s.output_artifact.slice(0, 12)}</span>
            </span>
          )}
        </div>
      )}
    </li>
  )
}

function stageDevice(s: PlanStage): string {
  if (s.executor) return t('plans.executorDevice', { node: s.executor })
  if (s.target) return t('plans.targetDevice', { node: s.target })
  return t('plans.routingPending')
}

function fmtAgo(ts: number): string {
  if (!ts) return ''
  const s = Math.max(0, Math.floor(Date.now() / 1000 - ts))
  const d =
    s < 60
      ? `${s}${t('time.unit.s')}`
      : s < 3600
        ? `${Math.floor(s / 60)}${t('time.unit.m')}`
        : s < 86400
          ? `${Math.floor(s / 3600)}${t('time.unit.h')}`
          : `${Math.floor(s / 86400)}${t('time.unit.d')}`
  return t('time.ago', { d })
}
