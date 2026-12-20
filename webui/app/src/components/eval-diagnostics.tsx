// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type AssistantBlindEvalSummary } from '../api/client'
import { t } from '../i18n'
import { toast, toastError } from './toast'

/** Internal evaluation tools moved out of the quiet inbox: blind A/B rating
 *  and decision write-back. They stay available for diagnostics and scripts,
 *  collapsed under Settings → System, and never appear in the main flow. */
export function EvalDiagnostics() {
  const [blind, setBlind] = useState<AssistantBlindEvalSummary | null>(null)
  const [blindTask, setBlindTask] = useState('')
  const [blindWinner, setBlindWinner] = useState<'engine' | 'direct' | 'tie'>('engine')
  const [blindNotes, setBlindNotes] = useState('')
  const [chosen, setChosen] = useState('')
  const [rejected, setRejected] = useState('')

  async function refreshBlind() {
    try {
      const res = await api.assistantBlindEvalSummary()
      setBlind(res.summary)
    } catch {
      /* optional diagnostic summary */
    }
  }

  useEffect(() => {
    void refreshBlind()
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
    if (!blindTask.trim()) return
    try {
      await api.assistantRecordBlindEval({ task_summary: blindTask.trim(), winner: blindWinner, notes: blindNotes })
      setBlindTask('')
      setBlindNotes('')
      await refreshBlind()
      toast(t('inbox.saved'), 'success')
    } catch (err) {
      toastError(err)
    }
  }

  async function recordDecision() {
    const a = parseJSON(chosen)
    const b = parseJSON(rejected)
    if (!a || !b || (!a.id && !a.title) || (!b.id && !b.title)) {
      toast(t('inbox.decisionInvalid'), 'error')
      return
    }
    try {
      await api.assistantDecisionOutcome({ chosen: a, rejected: b })
      setChosen('')
      setRejected('')
      toast(t('inbox.saved'), 'success')
    } catch (err) {
      toastError(err)
    }
  }

  return (
    <div class="eval-diagnostics">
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
          placeholder={t('inbox.blindTask')}
          aria-label={t('inbox.blindTask')}
          onInput={(e) => setBlindTask((e.target as HTMLInputElement).value)}
        />
        <select value={blindWinner} aria-label={t('inbox.blindWinner')} onChange={(e) => setBlindWinner((e.target as HTMLSelectElement).value as 'engine' | 'direct' | 'tie')}>
          <option value="engine">{t('inbox.blindWinner.engine')}</option>
          <option value="direct">{t('inbox.blindWinner.direct')}</option>
          <option value="tie">{t('inbox.blindWinner.tie')}</option>
        </select>
        <input
          type="text"
          value={blindNotes}
          placeholder={t('inbox.blindNotes')}
          aria-label={t('inbox.blindNotes')}
          onInput={(e) => setBlindNotes((e.target as HTMLInputElement).value)}
        />
        <button type="button" class="btn small" disabled={!blindTask.trim()} onClick={() => void recordBlind()}>
          {t('inbox.blindRecord')}
        </button>
      </div>

      <div class="memory-card-head">
        <span class="memory-card-name">{t('inbox.decisionTitle')}</span>
      </div>
      <textarea
        rows={4}
        value={chosen}
        placeholder={t('inbox.decisionChosen')}
        aria-label={t('inbox.decisionChosen')}
        onInput={(e) => setChosen((e.target as HTMLTextAreaElement).value)}
      />
      <textarea
        rows={4}
        value={rejected}
        placeholder={t('inbox.decisionRejected')}
        aria-label={t('inbox.decisionRejected')}
        onInput={(e) => setRejected((e.target as HTMLTextAreaElement).value)}
      />
      <button type="button" class="btn small" onClick={() => void recordDecision()}>
        {t('inbox.decisionRecord')}
      </button>
    </div>
  )
}
