// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import { api } from '../api/client'
import { t } from '../i18n'
import { useLocaleRerender } from '../hooks'
import { navigate } from '../nav'
import { toast, toastError } from '../components/toast'
import { Icon } from '../components/icons'

import { availableActions, directionLabel, statusLabel, type CommitmentView } from './commitments.ts'

const STATUS_FILTERS = ['all', 'proposed', 'draft', 'confirmed', 'waiting', 'overdue', 'terminal'] as const

export function CommitmentLedgerView() {
  useLocaleRerender()
  const [rows, setRows] = useState<CommitmentView[]>([])
  const [counts, setCounts] = useState<Record<string, number>>({})
  const [filter, setFilter] = useState<string>('all')
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState('')
  const alive = useRef(true)

  async function load(status: string = filter) {
    try {
      const res = await api.assistantCommitments(status)
      if (!alive.current) return
      setError('')
      setRows(res.commitments ?? [])
      setCounts(res.counts ?? {})
    } catch (err) {
      if (!alive.current) return
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      if (alive.current) setLoading(false)
    }
  }

  useEffect(() => {
    alive.current = true
    void load('all')
    return () => { alive.current = false }
  }, [])

  function pickFilter(next: string) {
    setFilter(next)
    setLoading(true)
    void load(next)
  }

  async function act(c: CommitmentView, action: string) {
    if (busy) return
    setBusy(c.commitment_id + ':' + action)
    try {
      const res = await api.assistantCommitmentAction(c.commitment_id, action)
      if (!alive.current) return
      if (!res.ok) {
        toastError(new Error(t('commitments.actionFailed')))
        return
      }
      toast(t('commitments.saved'), 'success')
      await load(filter)
    } catch (err) {
      if (alive.current) toastError(err)
    } finally {
      if (alive.current) setBusy('')
    }
  }

  return (
    <section class="memory-page commitments-page">
      <header class="memory-head">
        <Icon name="check" size={16} class="memory-head-icon" />
        <h1 class="memory-head-title">{t('commitments.title')}</h1>
        <p class="memory-head-meta">{t('commitments.subtitle')}</p>
        <div class="memory-head-tools">
          <button class="icon-btn" title={t('commitments.refresh')} aria-label={t('commitments.refresh')} onClick={() => { setLoading(true); void load(filter) }}>
            <Icon name="refresh" />
          </button>
        </div>
      </header>

      <div class="commitments-summary">
        <span class="commitment-chip">{t('commitments.countProposed')}: {counts.proposed ?? 0}</span>
        <span class="commitment-chip">{t('commitments.countConfirmed')}: {counts.confirmed ?? 0}</span>
        <span class="commitment-chip">{t('commitments.countWaiting')}: {counts.waiting_other ?? counts.waiting ?? 0}</span>
        <span class="commitment-chip">{t('commitments.countOverdue')}: {counts.overdue ?? 0}</span>
      </div>

      <div class="commitments-filters" role="tablist" aria-label={t('commitments.title')}>
        {STATUS_FILTERS.map((f) => (
          <button
            key={f}
            type="button"
            role="tab"
            aria-selected={filter === f}
            class={`autonomy-seg-btn${filter === f ? ' active' : ''}`}
            onClick={() => pickFilter(f)}
          >
            {t(`commitments.filter.${f}`)}
          </button>
        ))}
      </div>

      {error && (
        <div class="card memory-card" role="alert">
          <p class="gate-error">{error}</p>
          <button type="button" class="btn small" onClick={() => { setLoading(true); void load(filter) }}>{t('common.retry')}</button>
        </div>
      )}
      {loading && <p class="dim">{t('common.loading')}</p>}
      {!loading && !error && rows.length === 0 && (
        <div class="card memory-card">
          <p class="dim">{t('commitments.empty')}</p>
        </div>
      )}

      {!loading && rows.length > 0 && (
        <div class="commitments-list">
          {rows.map((c) => {
            const actions = availableActions(c)
            return (
              <article key={c.commitment_id} class={`card memory-card commitment-card${c.overdue ? ' overdue' : ''}`}>
                <div class="commitment-card-head">
                  <span class="commitment-counterparty">{c.counterparty || t('commitments.unknownParty')}</span>
                  <span class={`commitment-dir ${c.direction_label === 'they_owe' ? ' they' : ' i'}`}>{t(directionLabel(c.direction_label ?? c.direction))}</span>
                  <span class={`commitment-status status-${c.status}`}>{t(statusLabel(c.status))}</span>
                  {c.waiting && (
                    <span class="commitment-waiting">
                      {t('commitments.waitingBadge')}{c.waiting_days ? ` · ${c.waiting_days}d` : ''}
                    </span>
                  )}
                  {c.overdue && <span class="commitment-overdue">{t('commitments.overdueBadge')}</span>}
                </div>
                <p class="commitment-summary">{c.summary}</p>
                <div class="commitment-meta">
                  {c.due_at ? <span>{t('commitments.due')}: {new Date(c.due_at * 1000).toLocaleString()}</span> : null}
                  {c.source_kind ? <span>{t('commitments.source')}: {c.source_kind}</span> : null}
                  {typeof c.confidence === 'number' && c.confidence > 0
                    ? <span>{t('commitments.confidence')}: {Math.round(c.confidence * 100)}%</span>
                    : null}
                </div>
                {actions.length > 0 && (
                  <div class="commitment-actions">
                    {actions.map((action) => (
                      <button
                        key={action}
                        type="button"
                        class={`btn small${action === 'confirm' ? ' primary' : ''}`}
                        disabled={busy !== ''}
                        onClick={() => void act(c, action)}
                      >
                        {t(`commitments.action.${action}`)}
                      </button>
                    ))}
                  </div>
                )}
              </article>
            )
          })}
        </div>
      )}

      <div class="commitment-plan-link">
        <button type="button" class="btn small" onClick={() => navigate({ view: 'autonomy' })}>
          {t('commitments.openAutonomy')}
        </button>
      </div>
    </section>
  )
}
