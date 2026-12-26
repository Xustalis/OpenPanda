// SPDX-License-Identifier: AGPL-3.0-or-later

import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import { buildRouteComparison, heartbeatAgeCopy, signalBarsOf } from './route-comparison.ts'

describe('route-comparison', () => {
  it('maps freshness and heartbeat age into 1-4 signal bars', () => {
    assert.equal(signalBarsOf(0.95, 10), 4)
    assert.equal(signalBarsOf(0.75, 120), 3)
    assert.equal(signalBarsOf(0.5, 900), 2)
    assert.equal(signalBarsOf(0.2, 5000), 1)
    assert.equal(signalBarsOf(undefined, 20), 4)
    assert.equal(signalBarsOf(undefined, 600), 2)
  })

  it('formats heartbeat age into plain-language keys', () => {
    assert.deepEqual(heartbeatAgeCopy(5), { key: 'viz.route.justNow' })
    assert.deepEqual(heartbeatAgeCopy(42), { key: 'viz.route.agoSec', n: 42 })
    assert.deepEqual(heartbeatAgeCopy(180), { key: 'viz.route.agoMin', n: 3 })
    assert.deepEqual(heartbeatAgeCopy(7200), { key: 'viz.route.agoHour', n: 2 })
  })

  it('ranks chosen device first and extracts top plain-language advantages', () => {
    const model = buildRouteComparison(
      [
        {
          node_id: 'remote-a',
          node_name: 'Linux Box',
          total_score: 0.62,
          score_breakdown: {
            resource_efficiency: 0.9,
            scheduler_tier: 0.5,
            wait_time: 1.0,
            link_latency: 0.4,
            heartbeat_age: 180,
            heartbeat_freshness: 0.85,
            total: 0.62,
          },
        },
        {
          node_id: 'self',
          node_name: 'MacBook',
          total_score: 0.88,
          score_breakdown: {
            resource_efficiency: 0.8,
            project_residence: 1.0,
            link_latency: 1.0,
            scheduler_tier: 0.8,
            wait_time: 0.5,
            heartbeat_age: 2,
            heartbeat_freshness: 1.0,
            total: 0.88,
          },
        },
      ],
      'self',
    )
    assert.equal(model.kind, 'compare')
    assert.equal(model.candidates[0]?.nodeId, 'self')
    assert.equal(model.candidates[0]?.chosen, true)
    assert.equal(model.candidates[0]?.totalPct, 100)
    assert.deepEqual(
      model.candidates[0]?.topFactors.map((f) => f.key),
      ['free', 'localCode', 'power'],
    )
    assert.equal(model.candidates[1]?.signalBars, 3)
  })

  it('handles single-node and empty payloads gracefully', () => {
    assert.equal(buildRouteComparison([], undefined, 'local').kind, 'single')
    assert.equal(buildRouteComparison([], undefined, 'decline').kind, 'empty')
  })
})
