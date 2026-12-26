// SPDX-License-Identifier: AGPL-3.0-or-later

import type { PlanStage, Task } from '../api/client.ts'
import type { RoundJob, TaskRound } from '../views/sessions/task-round-state.ts'

export type WorkerStatusKind =
  | 'running'
  | 'checking'
  | 'review'
  | 'verified'
  | 'done'
  | 'failed'
  | 'skipped'
  | 'queued'

export type MissionTone = 'active' | 'good' | 'warn' | 'bad' | 'idle'

export interface MissionWorker {
  id: string
  status: WorkerStatusKind
  deviceLabel: string
  isLocal: boolean
  isolated: boolean
  scoped: boolean
  contextPct: number | null
  contextHigh: boolean
  stageId: string
  needs: string[]
  outputArtifact: string
}

export interface MissionSummary {
  total: number
  done: number
  verified: number
  running: number
  checking: number
  review: number
  failed: number
  waiting: number
  pct: number
  devices: number
  parallel: boolean
  hasPlanDeps: boolean
  tone: MissionTone
  summaryKey: string
  summaryParams: Record<string, string | number>
  workers: MissionWorker[]
  stages: PlanStage[]
}

const FAIL_STATES = new Set(['failed', 'cancelled', 'expired'])
const WAIT_STATES = new Set(['submitted', 'queued', 'dispatched', 'waiting_context'])

function parseNeeds(raw?: string): string[] {
  if (!raw) return []
  return raw
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean)
}

export function cleanDeviceName(owner?: string): string {
  if (!owner) return ''
  const trimmed = owner.trim()
  const at = trimmed.lastIndexOf('@')
  return at > 0 ? trimmed.slice(0, at) : trimmed
}

export function contextPercent(task?: Pick<Task, 'context_tokens' | 'context_window'>): number | null {
  const used = task?.context_tokens ?? 0
  const win = task?.context_window ?? 0
  if (used <= 0 || win <= 0) return null
  return Math.max(1, Math.min(100, Math.round((used / win) * 100)))
}

/** The optional named handoff targets are constrained by the task's original
 *  allow_agents envelope. An absent or malformed allowlist leaves automatic
 *  routing as the only handoff choice. */
export function handoffAgents(task: Pick<Task, 'spec'>): string[] {
  if (!task.spec) return []
  try {
    const parsed: unknown = JSON.parse(task.spec)
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return []
    const value = (parsed as Record<string, unknown>).allow_agents
    if (!Array.isArray(value)) return []
    return [...new Set(value.filter((name): name is string => typeof name === 'string')
      .map(name => name.trim().replace(/^agent:/, '')).filter(Boolean))]
  } catch { return [] }
}

export function workerStatusOf(job: RoundJob): WorkerStatusKind {
  const task = job.task
  if (!task) return 'queued'
  if (task.blocked_by) return 'skipped'
  if (task.state === 'review') return 'review'
  if (FAIL_STATES.has(task.state)) return 'failed'
  if (task.state === 'done') return task.verification === 'verified' ? 'verified' : 'done'
  if (task.state === 'running') {
    const lastType = task.last_event?.type
    if (lastType === 'judge_start' || lastType === 'supervision_round') return 'checking'
    return 'running'
  }
  if (WAIT_STATES.has(task.state)) return 'queued'
  return 'queued'
}

export function summarizeMission(round: Pick<TaskRound, 'jobs' | 'settled'>): MissionSummary {
  const workers: MissionWorker[] = []
  const deviceSet = new Set<string>()
  let done = 0
  let verified = 0
  let running = 0
  let checking = 0
  let review = 0
  let failed = 0
  let waiting = 0
  let terminal = 0

  for (const job of round.jobs) {
    const task = job.task
    const status = workerStatusOf(job)
    if (status === 'verified') {
      done++
      verified++
      terminal++
    } else if (status === 'done') {
      done++
      terminal++
    } else if (status === 'checking') {
      running++
      checking++
    } else if (status === 'running') {
      running++
    } else if (status === 'review') {
      review++
    } else if (status === 'failed') {
      failed++
      terminal++
    } else if (status === 'queued') {
      waiting++
    } else if (status === 'skipped') {
      terminal++
    }

    const ownerName = cleanDeviceName(task?.owner)
    const isLocal = !ownerName || Boolean(task?.origin_local && task?.origin_node === task?.owner)
    deviceSet.add(isLocal ? '__local__' : ownerName)

    const ctx = contextPercent(task)
    workers.push({
      id: job.id,
      status,
      deviceLabel: ownerName,
      isLocal: !ownerName,
      isolated: Boolean(task?.isolate),
      scoped: Boolean(!task?.isolate && task?.scope_paths && task.scope_paths.length > 0),
      contextPct: ctx,
      contextHigh: ctx !== null && ctx >= 80,
      stageId: task?.plan_meta?.stage_id || job.id,
      needs: parseNeeds(task?.plan_meta?.needs),
      outputArtifact: task?.plan_meta?.output_artifact || '',
    })
  }

  const total = round.jobs.length
  // Only terminal task outcomes count as progress. A running task has no
  // trustworthy fractional completion signal, so never guess one from state.
  const pct = total === 0 ? 0 : Math.round((terminal / total) * 100)
  const devices = deviceSet.size
  const parallel = running >= 2
  const hasPlanDeps = workers.some((w) => w.needs.length > 0)

  const stages: PlanStage[] = hasPlanDeps
    ? round.jobs.map((job, idx) => {
        const w = workers[idx]!
        const task = job.task
        return {
          stage: w.stageId,
          task_id: job.id,
          title: task?.title || w.stageId,
          state: task?.state || 'submitted',
          blocked_by: task?.blocked_by,
          executor: w.deviceLabel || undefined,
          needs: w.needs,
          output_artifact: w.outputArtifact || undefined,
          created_at: 0,
          updated_at: 0,
        }
      })
    : []

  let tone: MissionTone = 'active'
  let summaryKey = 'viz.mission.running'
  let summaryParams: Record<string, string | number> = { n: running, done, total }

  if (review > 0) {
    tone = 'warn'
    summaryKey = 'viz.mission.review'
    summaryParams = { n: review }
  } else if (round.settled && failed > 0) {
    tone = 'bad'
    summaryKey = 'viz.mission.partialFail'
    summaryParams = { done, total, failed }
  } else if (round.settled && verified === total && total > 0) {
    tone = 'good'
    summaryKey = 'viz.mission.allVerified'
    summaryParams = { total }
  } else if (round.settled && done === total && total > 0) {
    tone = 'good'
    summaryKey = 'viz.mission.allDone'
    summaryParams = { total }
  } else if (parallel && devices > 1) {
    tone = 'active'
    summaryKey = 'viz.mission.parallelDevices'
    summaryParams = { n: running, d: devices }
  } else if (parallel) {
    tone = 'active'
    summaryKey = 'viz.mission.parallel'
    summaryParams = { n: running }
  } else if (running > 0) {
    tone = 'active'
    summaryKey = 'viz.mission.running'
    summaryParams = { n: running, done, total }
  } else if (waiting > 0) {
    tone = 'idle'
    summaryKey = 'viz.mission.waiting'
    summaryParams = { n: waiting, done, total }
  } else if (failed > 0) {
    tone = 'bad'
    summaryKey = 'viz.mission.partialFail'
    summaryParams = { done, total, failed }
  } else {
    tone = 'good'
    summaryKey = 'viz.mission.allDone'
    summaryParams = { total }
  }

  return {
    total,
    done,
    verified,
    running,
    checking,
    review,
    failed,
    waiting,
    pct,
    devices,
    parallel,
    hasPlanDeps,
    tone,
    summaryKey,
    summaryParams,
    workers,
    stages,
  }
}
