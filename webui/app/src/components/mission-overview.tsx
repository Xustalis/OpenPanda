// SPDX-License-Identifier: AGPL-3.0-or-later

import { useMemo, useState } from 'preact/hooks'
import { api, type PlanStage, type Task } from '../api/client'
import { t } from '../i18n'
import { dispatchAgent, prettyAgent, stripRefId } from './chat-speaker'
import { AgentFace } from './team-picker'
import { planLayout } from './plan-layout'
import { handoffAgents, summarizeMission, type MissionWorker, type WorkerStatusKind } from './mission-overview'
import type { RoundJob, TaskRound } from '../views/sessions/task-round-state'
import { Icon } from './icons'
import { toast } from './toast'

const RING_RADIUS = 16
const RING_CIRC = 2 * Math.PI * RING_RADIUS

function jobDisplayName(job: RoundJob): string {
  return job.task?.call_name || (job.task && dispatchAgent(job.task)) || ''
}

function jobTitle(job: RoundJob): string {
  return job.task?.title || stripRefId(job.receipt?.text ?? '', job.id) || job.id
}

/** Antigravity /swarm-inspired live coordination overview rendered inside
 *  multi-task or in-flight conversation rounds. Translates backend execution
 *  state into plain language: overall progress ring, worker cards across
 *  devices, context focus bars, and an optional embedded dependency flow. */
export function MissionOverview({
  round,
  onSelectJob,
}: {
  round: TaskRound
  onSelectJob(id: string): void
}) {
  const summary = useMemo(() => summarizeMission(round), [round])
  const [mode, setMode] = useState<'cards' | 'flow'>('cards')
  const showFlow = summary.hasPlanDeps && mode === 'flow'
  const offset = RING_CIRC * (1 - summary.pct / 100)

  return (
    <section
      class={`mo-card is-${summary.tone}`}
      aria-label={t('viz.mission.label')}
      data-testid="mission-overview"
    >
      <div class="mo-head">
        <div
          class="mo-ring-wrap"
          role="progressbar"
          aria-valuenow={summary.pct}
          aria-valuemin={0}
          aria-valuemax={100}
          aria-label={t('viz.mission.progressAria', { pct: summary.pct })}
        >
          <svg class="mo-ring" viewBox="0 0 40 40" aria-hidden="true">
            <circle class="mo-ring-track" cx={20} cy={20} r={RING_RADIUS} />
            <circle
              class="mo-ring-fill"
              cx={20}
              cy={20}
              r={RING_RADIUS}
              stroke-dasharray={RING_CIRC}
              stroke-dashoffset={offset}
            />
          </svg>
          <span class="mo-ring-pct">{summary.pct}%</span>
        </div>

        <div class="mo-head-text">
          <span class="mo-eyebrow">
            <span class="mo-live-dot" aria-hidden="true" />
            {t('viz.mission.label')}
          </span>
          <p class="mo-summary">{t(summary.summaryKey, summary.summaryParams)}</p>
        </div>

        {summary.hasPlanDeps && (
          <div class="mo-toggle" role="group" aria-label={t('viz.mission.label')}>
            <button
              type="button"
              class={`mo-toggle-btn${mode === 'cards' ? ' is-on' : ''}`}
              aria-pressed={mode === 'cards'}
              onClick={() => setMode('cards')}
            >
              {t('viz.mission.viewCards')}
            </button>
            <button
              type="button"
              class={`mo-toggle-btn${mode === 'flow' ? ' is-on' : ''}`}
              aria-pressed={mode === 'flow'}
              onClick={() => setMode('flow')}
            >
              {t('viz.mission.viewFlow')}
            </button>
          </div>
        )}
      </div>

      {showFlow ? (
        <MiniStageFlow stages={summary.stages} workers={summary.workers} onSelect={onSelectJob} />
      ) : (
        <div class="mo-grid">
          {round.jobs.map((job, idx) => {
            const w = summary.workers[idx]!
            const agent = jobDisplayName(job)
            const device = w.isLocal ? t('viz.mission.localDevice') : `@${w.deviceLabel}`
            return (
              <div key={job.id} class="mo-worker-cell">
              <button
                type="button"
                class={`mo-worker is-${w.status}`}
                onClick={() => onSelectJob(job.id)}
              >
                <span class="mo-worker-top">
                  <span class="mo-worker-dot" aria-hidden="true" />
                  {agent && <AgentFace name={agent} label={prettyAgent(agent)} mini />}
                  <span class="mo-worker-name">
                    {agent ? prettyAgent(agent) : t('sessions.speakerPanda')}
                  </span>
                  <span class="mo-worker-state">{t(`viz.mission.status.${w.status}`)}</span>
                </span>
                <span class="mo-worker-title">{jobTitle(job)}</span>
                <span class="mo-worker-tags">
                  <span class="mo-chip">{device}</span>
                  {w.isolated && <span class="mo-chip is-isolated">{t('viz.mission.isolated')}</span>}
                  {!w.isolated && w.scoped && <span class="mo-chip">{t('viz.mission.scoped')}</span>}
                </span>
                {w.contextPct !== null && (
                  <span
                    class={`mo-ctx${w.contextHigh ? ' is-high' : ''}`}
                    role="progressbar"
                    aria-valuenow={w.contextPct}
                    aria-valuemin={0}
                    aria-valuemax={100}
                    aria-label={t('viz.mission.ctxAria', { pct: w.contextPct })}
                  >
                    <span class="mo-ctx-bar">
                      <span class="mo-ctx-fill" style={{ width: `${w.contextPct}%` }} />
                    </span>
                    <span class="mo-ctx-label">{t('viz.mission.ctxLabel', { pct: w.contextPct })}</span>
                  </span>
                )}
              </button>
              {job.task?.state === 'running' && !round.settled && <TaskHandoff task={job.task} />}
              </div>
            )
          })}
        </div>
      )}
    </section>
  )
}

function TaskHandoff({ task }: { task: Task }) {
  const [busy, setBusy] = useState(false)
  const [open, setOpen] = useState(false)
  const allowed = handoffAgents(task).filter(agent => agent !== task.agent)

  async function handoff(agent?: string, device = false) {
    if (busy) return
    setBusy(true)
    try {
      await api.handoffTask(task.id, task.attempt_id, agent, device)
      toast(t('viz.mission.handoffSent'), 'success')
      setOpen(false)
    } catch (error) {
      toast(error instanceof Error ? error.message : t('viz.mission.handoffFailed'), 'error')
    } finally {
      setBusy(false)
    }
  }

  return <details class="mo-handoff" open={open} onToggle={event => setOpen(event.currentTarget.open)}>
    <summary class="mo-handoff-trigger" aria-label={t('viz.mission.handoff')} title={t('viz.mission.handoff')} onClick={event => event.stopPropagation()}>
      <Icon name="more-horizontal" size={16} />
    </summary>
    <div class="mo-handoff-menu" role="menu" aria-label={t('viz.mission.handoff')}>
      <button type="button" role="menuitem" disabled={busy} onClick={() => void handoff()}>{t('viz.mission.handoffAuto')}</button>
      <button type="button" role="menuitem" disabled={busy} onClick={() => void handoff('', true)}>{t('viz.mission.handoffDevice')}</button>
      {allowed.map(agent => <button key={agent} type="button" role="menuitem" disabled={busy} onClick={() => void handoff(agent)}>{t('viz.mission.handoffAgent', { agent: prettyAgent(agent) })}</button>)}
    </div>
  </details>
}


function edgeTone(fromStatus: WorkerStatusKind, toStatus: WorkerStatusKind): string {
  if (toStatus === 'review') return 'is-review'
  if (fromStatus === 'done' || fromStatus === 'verified') {
    if (toStatus === 'running' || toStatus === 'checking') return 'is-active'
    if (toStatus === 'done' || toStatus === 'verified') return 'is-done'
  }
  return ''
}

function MiniStageFlow({
  stages,
  workers,
  onSelect,
}: {
  stages: PlanStage[]
  workers: MissionWorker[]
  onSelect(id: string): void
}) {
  const layout = useMemo(() => planLayout(stages), [stages])
  const statusByTask = useMemo(() => new Map(workers.map((w) => [w.id, w.status])), [workers])
  const sx = 180 / 276
  const sy = 76 / 130
  const width = Math.max(196, Math.round(layout.width * sx) + 12)
  const height = Math.max(84, Math.round(layout.height * sy) + 8)

  return (
    <div class="mo-flow-scroll">
      <div class="mo-flow" style={{ width, height }}>
        <svg width={width} height={height} aria-hidden="true">
          {layout.edges.map(({ from, to }) => {
            const x1 = from.x * sx + 152
            const y1 = from.y * sy + 29
            const x2 = to.x * sx
            const y2 = to.y * sy + 29
            const mx = (x1 + x2) / 2
            const fs = statusByTask.get(from.stage.task_id) ?? 'queued'
            const ts = statusByTask.get(to.stage.task_id) ?? 'queued'
            return (
              <path
                key={`${from.stage.stage}:${to.stage.stage}`}
                class={`mo-flow-edge ${edgeTone(fs, ts)}`}
                d={`M ${x1} ${y1} C ${mx} ${y1}, ${mx} ${y2}, ${x2} ${y2}`}
              />
            )
          })}
        </svg>
        {layout.nodes.map(({ stage, x, y }) => {
          const st = statusByTask.get(stage.task_id) ?? 'queued'
          return (
            <button
              key={stage.stage}
              type="button"
              class={`mo-flow-node is-${st}`}
              style={{ left: Math.round(x * sx), top: Math.round(y * sy) }}
              onClick={() => onSelect(stage.task_id)}
            >
              <strong>{stage.title || stage.stage}</strong>
              <span>{t(`viz.mission.status.${st}`)}</span>
            </button>
          )
        })}
      </div>
    </div>
  )
}
