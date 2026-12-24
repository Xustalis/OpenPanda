// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import { api, type AgentRoutingStat, type AssistantAdoptionSummary, type AssistantBlindEvalSummary } from '../api/client'
import { t } from '../i18n'
import { toast, toastError } from './toast'

/** Internal evaluation tools moved out of the quiet inbox: blind A/B rating
 *  and decision write-back. They stay available for diagnostics and scripts,
 *  collapsed under Settings → System, and never appear in the main flow. */
export function EvalDiagnostics() {
  const [blind, setBlind] = useState<AssistantBlindEvalSummary | null>(null)
  const [adoption, setAdoption] = useState<AssistantAdoptionSummary | null>(null)
  const [blindTask, setBlindTask] = useState('')
  const [blindWinner, setBlindWinner] = useState<'engine' | 'direct' | 'tie'>('engine')
  const [blindNotes, setBlindNotes] = useState('')
  const [chosen, setChosen] = useState('')
  const [rejected, setRejected] = useState('')
  const [calibration, setCalibration] = useState<{ samples: number; learned_active: boolean; min_samples: number } | null>(null)
  const [routingStats, setRoutingStats] = useState<AgentRoutingStat[]>([])
  const [briefPrefs, setBriefPrefs] = useState<Array<{ fact_id: string; applied: number; done: number; failed: number; success_rate: number }>>([])
  const [blindBusy, setBlindBusy] = useState(false)
  const [decisionBusy, setDecisionBusy] = useState(false)
  const [loadError, setLoadError] = useState('')
  const aliveRef = useRef(true)

  async function refreshBlind() {
    const [blindRes, adoptRes, insightsRes] = await Promise.allSettled([
      api.assistantBlindEvalSummary(),
      api.assistantAdoptionSummary(),
      api.assistantRoutingInsights(),
    ])
    if (!aliveRef.current) return
    if (blindRes.status === 'fulfilled') setBlind(blindRes.value.summary)
    if (adoptRes.status === 'fulfilled') setAdoption(adoptRes.value.summary)
    if (insightsRes.status === 'fulfilled') {
      const insights = insightsRes.value
      setBriefPrefs(insights.brief_prefs ?? [])
      if (insights.decision_calibration) setCalibration(insights.decision_calibration)
      setRoutingStats(insights.agents ?? [])
    }
    if (blindRes.status === 'rejected' && adoptRes.status === 'rejected' && insightsRes.status === 'rejected') {
      const err = insightsRes.reason ?? blindRes.reason ?? adoptRes.reason
      setLoadError(err instanceof Error ? err.message : String(err))
    } else {
      setLoadError('')
    }
  }

  useEffect(() => {
    aliveRef.current = true
    void refreshBlind()
    return () => { aliveRef.current = false }
  }, [])

  function parseJSON(text: string): Record<string, unknown> | null {
    try {
      const value = JSON.parse(text)
      return value && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, unknown>) : null
    } catch {
      return null
    }
  }

  async function recordBlind() {
    if (!blindTask.trim() || blindBusy) return
    setBlindBusy(true)
    try {
      await api.assistantRecordBlindEval({ task_summary: blindTask.trim(), winner: blindWinner, notes: blindNotes })
      if (!aliveRef.current) return
      setBlindTask('')
      setBlindNotes('')
      await refreshBlind()
      if (aliveRef.current) toast(t('inbox.saved'), 'success')
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setBlindBusy(false)
    }
  }

  async function recordDecision() {
    if (decisionBusy) return
    const trimmedA = chosen.trim()
    const trimmedB = rejected.trim()
    const a = trimmedA.startsWith('{') ? parseJSON(trimmedA) : (trimmedA ? { id: 'choice-' + Date.now(), title: trimmedA } : null)
    const b = trimmedB.startsWith('{') ? parseJSON(trimmedB) : (trimmedB ? { id: 'reject-' + Date.now(), title: trimmedB } : null)
    if (!a || !b || (!a.id && !a.title) || (!b.id && !b.title)) {
      toast(t('inbox.decisionInvalid'), 'error')
      return
    }
    setDecisionBusy(true)
    try {
      await api.assistantDecisionOutcome({ chosen: a, rejected: b })
      if (!aliveRef.current) return
      setChosen('')
      setRejected('')
      toast(t('inbox.saved'), 'success')
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setDecisionBusy(false)
    }
  }

  return (
    <div class="eval-diagnostics">
      {loadError && (
        <div class="memory-card-sub">
          <p class="dim">{loadError}</p>
          <button type="button" class="btn small" onClick={() => void refreshBlind()}>{t('common.retry')}</button>
        </div>
      )}
      {adoption && (
        <>
          <div class="memory-card-head">
            <span class="memory-card-name">{t('inbox.adoptionTitle')}</span>
            <span class="memory-card-count mono">
              {adoption.measured
                ? t('inbox.adoptionSummary', {
                    rate: Math.round(adoption.rate * 100),
                    n: adoption.denominator,
                    gate: adoption.gate,
                  })
                : t('inbox.adoptionUnmeasured')}
            </span>
          </div>
          {adoption.measured && <p class="dim">{t('inbox.adoptionCounts', {
            adopted: adoption.adopted,
            edited: adoption.edited,
            dismissed: adoption.dismissed,
          })}</p>}
        </>
      )}
      <div class="memory-card-head">
        <span class="memory-card-name">{t('inbox.blindTitle')}</span>
        {blind && (
          <span class="memory-card-count mono">
            {t('inbox.blindSummary', { total: blind.total_runs, rate: Math.round(blind.engine_win_rate * 100) })}
          </span>
        )}
      </div>
      <div class="memory-search-bar">
        <input
          type="text"
          class="input"
          value={blindTask}
          disabled={blindBusy}
          placeholder={t('inbox.blindTask')}
          aria-label={t('inbox.blindTask')}
          onInput={(e) => setBlindTask((e.target as HTMLInputElement).value)}
        />
        <select class="memory-fact-select" value={blindWinner} disabled={blindBusy} aria-label={t('inbox.blindWinner')} onChange={(e) => setBlindWinner((e.target as HTMLSelectElement).value as 'engine' | 'direct' | 'tie')}>
          <option value="engine">{t('inbox.blindWinner.engine')}</option>
          <option value="direct">{t('inbox.blindWinner.direct')}</option>
          <option value="tie">{t('inbox.blindWinner.tie')}</option>
        </select>
        <input
          type="text"
          class="input"
          value={blindNotes}
          disabled={blindBusy}
          placeholder={t('inbox.blindNotes')}
          aria-label={t('inbox.blindNotes')}
          onInput={(e) => setBlindNotes((e.target as HTMLInputElement).value)}
        />
        <button type="button" class="btn small" disabled={blindBusy || !blindTask.trim()} onClick={() => void recordBlind()}>
          {t('inbox.blindRecord')}
        </button>
      </div>

      {calibration && (
        <div class="memory-card-sub">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('eval.calibrationTitle')}</span>
            <span class="memory-card-count mono">
              {calibration.samples} / {calibration.min_samples}
            </span>
          </div>
          <div class="eval-meter" aria-hidden="true">
            <div class="eval-meter-fill" style={{ transform: `scaleX(${Math.min(1, calibration.samples / Math.max(1, calibration.min_samples))})` }} />
          </div>
          <p class="dim">{t(calibration.learned_active ? 'eval.calibrationActive' : 'eval.calibrationCold')}</p>
        </div>
      )}

      {routingStats.length > 0 && (
        <div class="memory-card-sub">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('eval.routingTitle')}</span>
          </div>
          <table class="table">
            <thead>
              <tr>
                <th>{t('eval.routingAgent')}</th>
                <th>{t('eval.routingRuns')}</th>
                <th>{t('eval.routingRate')}</th>
                <th>{t('eval.routingLatency')}</th>
              </tr>
            </thead>
            <tbody>
              {routingStats.map((r) => (
                <tr key={r.agent}>
                  <td class="mono">{r.agent}</td>
                  <td class="mono">{r.runs}</td>
                  <td class="mono">{Math.round(r.success_rate * 100)}%</td>
                  <td class="mono">{r.avg_latency_ms > 0 ? `${r.avg_latency_ms}ms` : '—'}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {briefPrefs.length > 0 && (
        <div class="memory-card-sub">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('eval.briefPrefsTitle')}</span>
          </div>
          <table class="table">
            <thead>
              <tr>
                <th>{t('eval.briefPrefsTitle')}</th>
                <th>{t('eval.routingRuns')}</th>
                <th>{t('eval.briefPrefsHitRate')}</th>
              </tr>
            </thead>
            <tbody>
              {briefPrefs.map((bp) => (
                <tr key={bp.fact_id}>
                  <td class="mono">{bp.fact_id}</td>
                  <td class="mono">{bp.applied}</td>
                  <td class="mono">{Math.round(bp.success_rate * 100)}% ({bp.done}/{bp.done + bp.failed})</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      <div class="memory-card-head">
        <span class="memory-card-name">{t('inbox.decisionTitle')}</span>
      </div>
      <div class="memory-search-bar">
        <input
          type="text"
          class="input"
          value={chosen}
          disabled={decisionBusy}
          placeholder={t('eval.decisionChosenPlaceholder')}
          aria-label={t('inbox.decisionChosen')}
          onInput={(e) => setChosen((e.target as HTMLInputElement).value)}
        />
        <input
          type="text"
          class="input"
          value={rejected}
          disabled={decisionBusy}
          placeholder={t('eval.decisionRejectedPlaceholder')}
          aria-label={t('inbox.decisionRejected')}
          onInput={(e) => setRejected((e.target as HTMLInputElement).value)}
        />
        <button type="button" class="btn small" disabled={decisionBusy || !chosen.trim() || !rejected.trim()} onClick={() => void recordDecision()}>
          {t('inbox.decisionRecord')}
        </button>
      </div>
    </div>
  )
}
