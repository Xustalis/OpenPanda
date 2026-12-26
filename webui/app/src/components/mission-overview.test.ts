// SPDX-License-Identifier: AGPL-3.0-or-later

import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import type { Task } from '../api/client.ts'
import { cleanDeviceName, contextPercent, handoffAgents, summarizeMission } from './mission-overview.ts'

function task(id: string, extra: Partial<Task> = {}): Task {
  return {
    id,
    parent_id: '',
    project: 'demo',
    title: `Task ${id}`,
    state: 'running',
    owner: 'macbook@abc',
    attempt_id: 'a1',
    created_at: '2026-12-25T10:00:00Z',
    updated_at: '2026-12-25T10:01:00Z',
    ...extra,
  }
}

describe('mission-overview', () => {
  it('cleans runtime node IDs into readable device labels', () => {
    assert.equal(cleanDeviceName('macbook@ed25519key'), 'macbook')
    assert.equal(cleanDeviceName('linux-box'), 'linux-box')
    assert.equal(cleanDeviceName(''), '')
  })

  it('computes bounded context window percentages', () => {
    assert.equal(contextPercent(undefined), null)
    assert.equal(contextPercent({ context_tokens: 0, context_window: 100000 }), null)
    assert.equal(contextPercent({ context_tokens: 85000, context_window: 100000 }), 85)
    assert.equal(contextPercent({ context_tokens: 150000, context_window: 100000 }), 100)
  })

  it('reports only completed tasks as mission progress', () => {
    const sum = summarizeMission({
      settled: false,
      jobs: [
        { id: 't1', reports: [], task: task('t1', { state: 'running' }) },
        { id: 't2', reports: [], task: task('t2', { state: 'queued' }) },
      ],
    })
    assert.equal(sum.pct, 0)
    const partial = summarizeMission({
      settled: false,
      jobs: [
        { id: 't1', reports: [], task: task('t1', { state: 'done' }) },
        { id: 't2', reports: [], task: task('t2', { state: 'running' }) },
      ],
    })
    assert.equal(partial.pct, 50)
  })

  it('limits named handoff choices to allow_agents', () => {
    assert.deepEqual(handoffAgents({ spec: '{"allow_agents":["agent:codex","opencode","codex",4]}' }), ['codex', 'opencode'])
    assert.deepEqual(handoffAgents({ spec: '{"allow_agents":"codex"}' }), [])
    assert.deepEqual(handoffAgents({ spec: 'not json' }), [])
  })

  it('summarizes parallel multi-device execution', () => {
    const sum = summarizeMission({
      settled: false,
      jobs: [
        { id: 't1', reports: [], task: task('t1', { owner: 'mac@1', isolate: true, context_tokens: 82000, context_window: 100000 }) },
        { id: 't2', reports: [], task: task('t2', { owner: 'linux@2', last_event: { id: 9, ts: 1, type: 'judge_start' } }) },
      ],
    })
    assert.equal(sum.parallel, true)
    assert.equal(sum.devices, 2)
    assert.equal(sum.checking, 1)
    assert.equal(sum.summaryKey, 'viz.mission.parallelDevices')
    assert.equal(sum.tone, 'active')
    assert.equal(sum.workers[0]?.isolated, true)
    assert.equal(sum.workers[0]?.contextHigh, true)
    assert.equal(sum.workers[1]?.status, 'checking')
  })

  it('prioritizes human approval alerts over active parallel summary', () => {
    const sum = summarizeMission({
      settled: false,
      jobs: [
        { id: 't1', reports: [], task: task('t1', { state: 'review' }) },
        { id: 't2', reports: [], task: task('t2', { state: 'running' }) },
      ],
    })
    assert.equal(sum.tone, 'warn')
    assert.equal(sum.summaryKey, 'viz.mission.review')
    assert.equal(sum.summaryParams.n, 1)
  })

  it('detects verified completion and plan dependency flow', () => {
    const sum = summarizeMission({
      settled: true,
      jobs: [
        { id: 't1', reports: [], task: task('t1', { state: 'done', verification: 'verified', plan_meta: { stage_id: 's1' } }) },
        { id: 't2', reports: [], task: task('t2', { state: 'done', verification: 'verified', plan_meta: { stage_id: 's2', needs: 's1' } }) },
      ],
    })
    assert.equal(sum.tone, 'good')
    assert.equal(sum.pct, 100)
    assert.equal(sum.hasPlanDeps, true)
    assert.equal(sum.summaryKey, 'viz.mission.allVerified')
    assert.equal(sum.stages.length, 2)
    assert.deepEqual(sum.stages[1]?.needs, ['s1'])
  })
})
