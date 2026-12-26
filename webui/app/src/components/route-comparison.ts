// SPDX-License-Identifier: AGPL-3.0-or-later

import type { ScoredCandidate } from '../api/client.ts'

export type RouteFactorKey =
  | 'free'
  | 'localCode'
  | 'lowLatency'
  | 'power'
  | 'shortQueue'
  | 'preferred'
  | 'reliable'
  | 'localBonus'

export interface RouteFactor {
  key: RouteFactorKey
  labelKey: string
  /** Weighted contribution toward the node's raw score (used for stacked bars). */
  weight: number
  /** Share of the bar relative to the winning candidate (0..100). */
  barPct: number
}

export interface RouteCandidateView {
  nodeId: string
  name: string
  chosen: boolean
  total: number
  totalPct: number
  signalBars: 1 | 2 | 3 | 4
  ageKey: string
  ageParam?: number
  factors: RouteFactor[]
  topFactors: RouteFactor[]
}

export interface RouteComparisonModel {
  kind: 'compare' | 'single' | 'empty'
  candidates: RouteCandidateView[]
}

const FACTOR_META: Record<RouteFactorKey, { weight: number; labelKey: string }> = {
  free: { weight: 0.4, labelKey: 'viz.route.factor.free' },
  preferred: { weight: 0.3, labelKey: 'viz.route.factor.preferred' },
  power: { weight: 0.2, labelKey: 'viz.route.factor.power' },
  shortQueue: { weight: 0.1, labelKey: 'viz.route.factor.shortQueue' },
  localCode: { weight: 0.2, labelKey: 'viz.route.factor.localCode' },
  lowLatency: { weight: 0.15, labelKey: 'viz.route.factor.lowLatency' },
  reliable: { weight: 0.1, labelKey: 'viz.route.factor.reliable' },
  localBonus: { weight: 1, labelKey: 'viz.route.factor.localBonus' },
}

export function signalBarsOf(freshness?: number, ageSec?: number): 1 | 2 | 3 | 4 {
  if (typeof freshness === 'number' && freshness > 0) {
    if (freshness >= 0.9) return 4
    if (freshness >= 0.7) return 3
    if (freshness >= 0.4) return 2
    return 1
  }
  if (typeof ageSec === 'number' && ageSec >= 0) {
    if (ageSec <= 60) return 4
    if (ageSec <= 300) return 3
    if (ageSec <= 1800) return 2
    return 1
  }
  return 4
}

export function heartbeatAgeCopy(ageSec?: number): { key: string; n?: number } {
  if (typeof ageSec !== 'number' || !Number.isFinite(ageSec) || ageSec < 15) {
    return { key: 'viz.route.justNow' }
  }
  if (ageSec < 60) return { key: 'viz.route.agoSec', n: Math.round(ageSec) }
  if (ageSec < 3600) return { key: 'viz.route.agoMin', n: Math.round(ageSec / 60) }
  return { key: 'viz.route.agoHour', n: Math.round(ageSec / 3600) }
}

function rawFactorsOf(c: ScoredCandidate): Array<{ key: RouteFactorKey; value: number }> {
  const b = c.score_breakdown
  if (!b) return []
  const items: Array<{ key: RouteFactorKey; value: number }> = [
    { key: 'free', value: Math.max(0, b.resource_efficiency ?? 0) * FACTOR_META.free.weight },
    { key: 'localCode', value: Math.max(0, b.project_residence ?? 0) * FACTOR_META.localCode.weight },
    { key: 'lowLatency', value: Math.max(0, b.link_latency ?? 0) * FACTOR_META.lowLatency.weight },
    { key: 'power', value: Math.max(0, b.scheduler_tier ?? 0) * FACTOR_META.power.weight },
    { key: 'shortQueue', value: Math.max(0, b.wait_time ?? 0) * FACTOR_META.shortQueue.weight },
    { key: 'preferred', value: Math.max(0, b.user_priority ?? 0) * FACTOR_META.preferred.weight },
    { key: 'reliable', value: Math.max(0, b.reputation ?? 0) * FACTOR_META.reliable.weight },
    { key: 'localBonus', value: Math.max(0, b.local_bonus ?? 0) },
  ]
  return items.filter((it) => it.value > 0.005)
}

export function buildRouteComparison(
  candidates: ScoredCandidate[] | undefined,
  chosenId: string | undefined,
  action?: string,
): RouteComparisonModel {
  if (!candidates || candidates.length === 0) {
    return { kind: action === 'local' ? 'single' : 'empty', candidates: [] }
  }
  const totals = candidates.map((c) => Math.max(0, c.score_breakdown?.total ?? c.total_score ?? 0))
  const maxTotal = Math.max(0.01, ...totals)
  const rawSums = candidates.map((c) => rawFactorsOf(c).reduce((sum, f) => sum + f.value, 0))
  const maxRaw = Math.max(0.01, ...rawSums)

  const ranked = candidates
    .map((c, idx) => {
      const total = totals[idx]!
      const totalPct = Math.max(6, Math.min(100, Math.round((total / maxTotal) * 100)))
      const isChosen = chosenId ? c.node_id === chosenId : action !== 'decline' && idx === 0
      const raw = rawFactorsOf(c).sort((a, b) => b.value - a.value)
      const factors: RouteFactor[] = raw.map((f) => ({
        key: f.key,
        labelKey: FACTOR_META[f.key].labelKey,
        weight: f.value,
        barPct: Math.max(2, (f.value / maxRaw) * 100),
      }))
      const age = heartbeatAgeCopy(c.score_breakdown?.heartbeat_age)
      return {
        nodeId: c.node_id,
        name: c.node_name || c.node_id,
        chosen: isChosen,
        total,
        totalPct,
        signalBars: signalBarsOf(c.score_breakdown?.heartbeat_freshness, c.score_breakdown?.heartbeat_age),
        ageKey: age.key,
        ageParam: age.n,
        factors,
        topFactors: factors.slice(0, 3),
      }
    })
    .sort((a, b) => {
      if (a.chosen !== b.chosen) return a.chosen ? -1 : 1
      return b.total - a.total
    })

  return { kind: ranked.length === 1 ? 'single' : 'compare', candidates: ranked }
}
