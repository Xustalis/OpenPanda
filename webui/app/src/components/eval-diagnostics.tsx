// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import { api, type AssistantAdoptionSummary, type AssistantBlindEvalSummary } from '../api/client'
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
  const [blindBusy, setBlindBusy] = useState(false)
  const [decisionBusy, setDecisionBusy] = useState(false)
  const aliveRef = useRef(true)

  async function refreshBlind() {
    try {
      const res = await api.assistantBlindEvalSummary()
      if (aliveRef.current) setBlind(res.summary)
    } catch {
      /* optional diagnostic summary */
    }
    try {
      const res = await api.assistantAdoptionSummary()
      if (aliveRef.current) setAdoption(res.summary)
    } catch {
      /* optional diagnostic summary */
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
    const a = parseJSON(chosen)
    const b = parseJSON(rejected)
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
          value={blindTask}
          disabled={blindBusy}
          placeholder={t('inbox.blindTask')}
          aria-label={t('inbox.blindTask')}
          onInput={(e) => setBlindTask((e.target as HTMLInputElement).value)}
        />
        <select value={blindWinner} disabled={blindBusy} aria-label={t('inbox.blindWinner')} onChange={(e) => setBlindWinner((e.target as HTMLSelectElement).value as 'engine' | 'direct' | 'tie')}>
          <option value="engine">{t('inbox.blindWinner.engine')}</option>
          <option value="direct">{t('inbox.blindWinner.direct')}</option>
          <option value="tie">{t('inbox.blindWinner.tie')}</option>
        </select>
        <input
          type="text"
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

      <div class="memory-card-head">
        <span class="memory-card-name">{t('inbox.decisionTitle')}</span>
      </div>
      <textarea
        rows={4}
        value={chosen}
        disabled={decisionBusy}
        placeholder={t('inbox.decisionChosen')}
        aria-label={t('inbox.decisionChosen')}
        onInput={(e) => setChosen((e.target as HTMLTextAreaElement).value)}
      />
      <textarea
        rows={4}
        value={rejected}
        disabled={decisionBusy}
        placeholder={t('inbox.decisionRejected')}
        aria-label={t('inbox.decisionRejected')}
        onInput={(e) => setRejected((e.target as HTMLTextAreaElement).value)}
      />
      <button type="button" class="btn small" disabled={decisionBusy} onClick={() => void recordDecision()}>
        {t('inbox.decisionRecord')}
      </button>
    </div>
  )
}
