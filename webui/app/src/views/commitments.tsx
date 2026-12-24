// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import { ApiError, api } from '../api/client'
import { t } from '../i18n'
import { useAssistantChange, useLocaleRerender } from '../hooks'
import { confirmDialog } from '../components/confirm'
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
  const [adding, setAdding] = useState(false)
  const [newSummary, setNewSummary] = useState('')
  const [newCounterparty, setNewCounterparty] = useState('')
  const [newDir, setNewDir] = useState<'i_owe' | 'they_owe'>('i_owe')
  const [newDue, setNewDue] = useState('')
  const alive = useRef(true)
  const reqSeq = useRef(0)

  async function refreshCounts() {
    try {
      const res = await api.assistantCommitments('all')
      if (alive.current) setCounts(res.counts ?? {})
    } catch {
      // Keep the last known summary counts when a background refresh fails.
    }
  }

  async function load(status: string = filter) {
    const seq = ++reqSeq.current
    try {
      const res = await api.assistantCommitments(status)
      if (!alive.current || seq !== reqSeq.current) return
      setError('')
      setRows(res.commitments ?? [])
      // The endpoint counts only the returned slice, so keep the top summary
      // anchored to the unfiltered total instead of zeroing sibling tiles.
      if (status === 'all') setCounts(res.counts ?? {})
    } catch (err) {
      if (!alive.current || seq !== reqSeq.current) return
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      if (alive.current && seq === reqSeq.current) setLoading(false)
    }
  }

  function refresh() {
    setLoading(true)
    void load(filter)
    if (filter !== 'all') void refreshCounts()
  }

  const filterRef = useRef(filter)
  filterRef.current = filter

  useEffect(() => {
    alive.current = true
    void load('all')
    return () => {
      alive.current = false
    }
  }, [])

  useAssistantChange(() => {
    void load(filterRef.current)
    if (filterRef.current !== 'all') void refreshCounts()
  })

  function pickFilter(next: string) {
    setFilter(next)
    setLoading(true)
    void load(next)
  }

  async function act(c: CommitmentView, action: string, confirmAndGrant = false) {
    if (busy) return
    setBusy(c.commitment_id + ':' + action)
    try {
      const res = await api.assistantCommitmentAction(
        c.commitment_id,
        action,
        confirmAndGrant ? { confirm_and_grant: true } : undefined,
      )
      if (!alive.current) return
      if (!res.ok) {
        toastError(new Error(t('commitments.actionFailed')))
        return
      }
      toast(t('commitments.saved'), 'success')
      await Promise.all([
        load(filter),
        filter !== 'all' ? refreshCounts() : Promise.resolve(),
      ])
    } catch (err) {
      if (!alive.current) return
      if (action === 'confirm' && !confirmAndGrant && err instanceof ApiError && err.status === 409 && (err.code === 'grant_required' || /grant/i.test(err.message))) {
        setBusy('')
        const ok = await confirmDialog({
          title: t('commitments.grantPromptTitle'),
          message: t('commitments.grantPromptBody'),
          confirmLabel: t('commitments.grantAndConfirm'),
          danger: false,
        })
        if (ok && alive.current) {
          await act(c, action, true)
        }
        return
      }
      toastError(err)
    } finally {
      if (alive.current) setBusy('')
    }
  }

  async function addCommitment(e: Event) {
    e.preventDefault()
    const summary = newSummary.trim()
    if (!summary || busy) return
    setBusy('create')
    try {
      const dueAt = newDue ? Math.floor(new Date(newDue).getTime() / 1000) : 0
      await api.assistantCreateCommitment({
        counterparty: newCounterparty.trim() || undefined,
        summary,
        direction: newDir,
        due_at: Number.isFinite(dueAt) && dueAt > 0 ? dueAt : undefined,
      })
      if (!alive.current) return
      setNewSummary('')
      setNewCounterparty('')
      setNewDue('')
      setAdding(false)
      toast(t('commitments.saved'), 'success')
      await Promise.all([load(filter), filter !== 'all' ? refreshCounts() : Promise.resolve()])
    } catch (err) {
      if (alive.current) toastError(err)
    } finally {
      if (alive.current) setBusy('')
    }
  }

  const summaryItems = [
    { key: 'proposed', label: t('commitments.countProposed'), value: counts.proposed ?? 0, tone: 'neutral' },
    { key: 'confirmed', label: t('commitments.countConfirmed'), value: counts.confirmed ?? 0, tone: 'neutral' },
    { key: 'waiting', label: t('commitments.countWaiting'), value: counts.waiting_other ?? counts.waiting ?? 0, tone: 'waiting' },
    { key: 'overdue', label: t('commitments.countOverdue'), value: counts.overdue ?? 0, tone: 'overdue' },
  ] as const

  return (
    <div class="commitments-panel">
      <div class="commitments-summary">
        {summaryItems.map((item) => {
          const active = filter === item.key
          const alert = item.tone === 'overdue' && item.value > 0
          return (
            <button
              key={item.key}
              type="button"
              class={`commitment-stat${active ? ' active' : ''}${alert ? ' is-overdue' : ''}${item.value === 0 ? ' is-zero' : ''}`}
              aria-pressed={active}
              onClick={() => pickFilter(active ? 'all' : item.key)}
            >
              <span class="commitment-stat-label">{item.label}</span>
              <span class="commitment-stat-value">{item.value}</span>
            </button>
          )
        })}
      </div>

      <div class="card memory-card commitments-card">
        <div class="memory-card-head commitments-card-head">
          <p class="commitments-subtitle">{t('commitments.subtitle')}</p>
          <div class="memory-card-tools">
            <button
              type="button"
              class="btn small"
              onClick={() => setAdding((v) => !v)}
            >
              <Icon name="plus" size={13} />
              {t('commitments.add')}
            </button>
            <button
              type="button"
              class="icon-btn"
              title={t('commitments.refresh')}
              aria-label={t('commitments.refresh')}
              onClick={refresh}
            >
              <Icon name="refresh" size={14} />
            </button>
          </div>
        </div>

        {adding && (
          <form class="commitments-create-form" onSubmit={(e) => void addCommitment(e)}>
            <input
              type="text"
              class="input"
              placeholder={t('commitments.summaryPlaceholder')}
              value={newSummary}
              onInput={(e) => setNewSummary((e.target as HTMLInputElement).value)}
              required
            />
            <div class="commitments-create-row">
              <input
                type="text"
                class="input"
                placeholder={t('commitments.counterpartyPlaceholder')}
                value={newCounterparty}
                onInput={(e) => setNewCounterparty((e.target as HTMLInputElement).value)}
              />
              <select
                class="input"
                value={newDir}
                onChange={(e) => setNewDir((e.target as HTMLSelectElement).value as 'i_owe' | 'they_owe')}
              >
                <option value="i_owe">{t('commitments.directionIOwe')}</option>
                <option value="they_owe">{t('commitments.directionTheyOwe')}</option>
              </select>
              <input
                type="datetime-local"
                class="input"
                value={newDue}
                onInput={(e) => setNewDue((e.target as HTMLInputElement).value)}
              />
              <button type="submit" class="btn small primary" disabled={busy !== '' || !newSummary.trim()}>
                {t('common.save')}
              </button>
            </div>
          </form>
        )}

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
          <div class="commitments-state" role="alert">
            <p class="gate-error">{error}</p>
            <button type="button" class="btn small" onClick={refresh}>
              {t('common.retry')}
            </button>
          </div>
        )}

        {loading && (
          <div class="commitments-state">
            <p class="dim">{t('common.loading')}</p>
          </div>
        )}

        {!loading && !error && rows.length === 0 && (
          <div class="commitments-empty">
            <span class="commitments-empty-mark" aria-hidden="true">
              <Icon name="check" size={16} />
            </span>
            <p class="dim">{t('commitments.empty')}</p>
          </div>
        )}

        {!loading && !error && rows.length > 0 && (
          <ul class="commitments-list">
            {rows.map((c) => {
              const actions = availableActions(c)
              return (
                <li key={c.commitment_id} class={`commitment-row${c.overdue ? ' overdue' : ''}`}>
                  <div class="commitment-row-head">
                    <span class="commitment-counterparty">{c.counterparty || t('commitments.unknownParty')}</span>
                    <span class={`commitment-dir ${c.direction_label === 'they_owe' ? 'they' : 'i'}`}>
                      {t(directionLabel(c.direction_label ?? c.direction))}
                    </span>
                    <span class={`commitment-status status-${c.status}`}>{t(statusLabel(c.status))}</span>
                    {c.waiting && (
                      <span class="commitment-waiting">
                        {t('commitments.waitingBadge')}{c.waiting_days ? ` · ${c.waiting_days}d` : ''}
                      </span>
                    )}
                    {c.overdue && <span class="commitment-overdue">{t('commitments.overdueBadge')}</span>}
                  </div>
                  <p class="commitment-summary">{c.summary}</p>
                  <div class="commitment-row-foot">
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
                  </div>
                </li>
              )
            })}
          </ul>
        )}
      </div>
    </div>
  )
}
