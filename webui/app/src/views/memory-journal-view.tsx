// SPDX-License-Identifier: AGPL-3.0-or-later

import { useCallback, useEffect, useRef, useState } from 'preact/hooks'
import { api, type AssistantJournalResponse, type LocalJournalItem } from '../api/client'
import { useLocaleRerender } from '../hooks'
import { t } from '../i18n'
import { Markdown } from '../md/render'
import { confirmDialog } from '../components/confirm'
import { toast, toastError } from '../components/toast'

type Granularity = 'daily' | 'monthly' | 'yearly'
const PROMOTED_PREVIEW_LIMIT = 8

/** Two-column local journal viewer (data/journal/{yearly,monthly,daily}) with
 *  first-person prose reading, edit/delete corrections, manual promotion,
 *  revocable long-term promotions, and isolation audit strip. */
export function MemoryJournalView({ refreshKey = 0 }: { refreshKey?: number }) {
  useLocaleRerender()
  const [data, setData] = useState<AssistantJournalResponse | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [gran, setGran] = useState<Granularity>('daily')
  const [selected, setSelected] = useState<LocalJournalItem | null>(null)
  const [editing, setEditing] = useState(false)
  const [draft, setDraft] = useState('')
  const [saving, setSaving] = useState(false)
  const [deleting, setDeleting] = useState(false)
  const [revokingId, setRevokingId] = useState('')
  const [promoteText, setPromoteText] = useState('')
  const [promoting, setPromoting] = useState(false)
  const [showAllPromoted, setShowAllPromoted] = useState(false)
  const aliveRef = useRef(true)
  const granRef = useRef<Granularity>(gran)
  granRef.current = gran

  const load = useCallback(() => {
    setLoading(true)
    api.assistantJournal()
      .then((res) => {
        if (!aliveRef.current) return
        setError('')
        setData(res)
        const list = res[granRef.current] ?? []
        setSelected((cur) => list.find((x) => x.period_key === cur?.period_key) ?? list[0] ?? null)
      })
      .catch((err) => {
        if (!aliveRef.current) return
        setError(err instanceof Error ? err.message : String(err))
      })
      .finally(() => {
        if (aliveRef.current) setLoading(false)
      })
  }, [])

  useEffect(() => {
    aliveRef.current = true
    load()
    return () => { aliveRef.current = false }
  }, [load, refreshKey])

  const items: LocalJournalItem[] = data ? (data[gran] ?? []) : []
  const promoted = data?.promoted ?? []
  const visiblePromoted = showAllPromoted ? promoted : promoted.slice(0, PROMOTED_PREVIEW_LIMIT)

  function switchGran(next: Granularity) {
    setGran(next)
    setEditing(false)
    const list = data ? (data[next] ?? []) : []
    setSelected(list[0] ?? null)
  }

  async function saveEdit() {
    if (!selected || saving) return
    setSaving(true)
    try {
      await api.assistantUpdateJournal({
        granularity: gran,
        period_key: selected.period_key,
        content: draft,
      })
      if (!aliveRef.current) return
      setEditing(false)
      toast(t('inbox.saved'), 'success')
      load()
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setSaving(false)
    }
  }

  async function removeEntry() {
    if (!selected || deleting) return
    const ok = await confirmDialog({
      title: t('partner.journalDeleteConfirmTitle'),
      message: t('partner.journalDeleteConfirmMsg', { period: selected.period_key }),
      confirmLabel: t('partner.journalDelete'),
      danger: true,
    })
    if (!ok) return
    setDeleting(true)
    try {
      await api.assistantDeleteJournal({ granularity: gran, period_key: selected.period_key })
      if (!aliveRef.current) return
      setEditing(false)
      setSelected(null)
      toast(t('inbox.saved'), 'success')
      load()
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setDeleting(false)
    }
  }

  async function promoteHighlight(e: Event) {
    e.preventDefault()
    const content = promoteText.trim()
    if (!content || promoting) return
    setPromoting(true)
    try {
      await api.assistantPromoteJournal({ content })
      if (!aliveRef.current) return
      setPromoteText('')
      toast(t('inbox.saved'), 'success')
      load()
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setPromoting(false)
    }
  }

  async function revoke(entryId: string) {
    if (revokingId) return
    const ok = await confirmDialog({
      title: t('partner.journalRevokeConfirmTitle'),
      message: t('partner.journalRevokeConfirmMsg'),
      confirmLabel: t('partner.journalRevoke'),
      danger: true,
    })
    if (!ok) return
    setRevokingId(entryId)
    try {
      await api.assistantRevokeJournalPromotion(entryId)
      if (!aliveRef.current) return
      toast(t('inbox.saved'), 'success')
      load()
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setRevokingId('')
    }
  }

  if (error && !data) {
    return (
      <section class="journal-card" role="alert">
        <p class="journal-quiet">{error}</p>
        <button type="button" class="btn small" onClick={load}>{t('common.retry')}</button>
      </section>
    )
  }
  if (loading && !data) {
    return (
      <section class="journal-card">
        <p class="journal-quiet">{t('common.loading')}</p>
      </section>
    )
  }
  if (!data) return null

  const retentionLabel = t(`partner.journalRetentionMode.${data.retention}`, data.retention)

  return (
    <section class="journal-card">
      <div class="journal-grid">
        <aside class="journal-rail">
          <div class="journal-gran">
            {(['yearly', 'monthly', 'daily'] as Granularity[]).map((g) => (
              <button
                key={g}
                type="button"
                class={`btn small${gran === g ? ' primary' : ''}`}
                onClick={() => switchGran(g)}
              >
                {t(g === 'yearly' ? 'partner.journalYearly' : g === 'monthly' ? 'partner.journalMonthly' : 'partner.journalDaily')}
              </button>
            ))}
          </div>
          <div class="journal-retention">{t('partner.journalRetention', { retention: retentionLabel })}</div>
          <div class="journal-list">
            {items.length === 0 ? (
              <span class="journal-empty-dash">{t('common.none')}</span>
            ) : (
              items.map((it) => (
                <button
                  key={it.period_key}
                  type="button"
                  class={`btn small journal-entry-btn${selected?.period_key === it.period_key ? ' primary' : ''}`}
                  onClick={() => { setEditing(false); setSelected(it) }}
                >
                  {it.period_key}
                </button>
              ))
            )}
          </div>
        </aside>

        <article class="journal-reader">
          {selected ? (
            <>
              <div class="journal-reader-head">
                <span class="journal-date mono">{selected.period_key}</span>
                <div class="journal-reader-actions">
                  {editing ? (
                    <>
                      <button type="button" class="btn small primary" disabled={saving} onClick={() => void saveEdit()}>
                        {saving ? t('memory.saving') : t('common.save')}
                      </button>
                      <button type="button" class="btn small ghost" disabled={saving} onClick={() => setEditing(false)}>
                        {t('common.cancel')}
                      </button>
                    </>
                  ) : (
                    <>
                      <button
                        type="button"
                        class="btn small"
                        disabled={deleting}
                        onClick={() => { setDraft(selected.content); setEditing(true) }}
                      >
                        {t('partner.journalEdit')}
                      </button>
                      <button type="button" class="btn small danger" disabled={deleting} onClick={() => void removeEntry()}>
                        {t('partner.journalDelete')}
                      </button>
                    </>
                  )}
                </div>
              </div>
              {editing ? (
                <textarea
                  class="input journal-editor"
                  rows={12}
                  value={draft}
                  disabled={saving}
                  aria-label={selected.period_key}
                  onInput={(e) => setDraft((e.target as HTMLTextAreaElement).value)}
                />
              ) : (
                <div class="journal-body"><Markdown text={selected.content} /></div>
              )}
              <form class="journal-promote-form" onSubmit={(e) => void promoteHighlight(e)}>
                <input
                  type="text"
                  class="input"
                  value={promoteText}
                  disabled={promoting}
                  placeholder={t('partner.journalPromotePlaceholder')}
                  aria-label={t('partner.journalPromote')}
                  onInput={(e) => setPromoteText((e.target as HTMLInputElement).value)}
                />
                <button type="submit" class="btn small primary" disabled={promoting || !promoteText.trim()}>
                  {t('partner.journalPromote')}
                </button>
              </form>
            </>
          ) : (
            <p class="journal-quiet">{t('partner.quietLine')}</p>
          )}
        </article>
      </div>

      <div class="journal-promoted">
        {promoted.length > 0 && (
          <>
            <div class="journal-promoted-head">
              <span>{t('partner.journalPromoted')} ({promoted.length})</span>
              {promoted.length > PROMOTED_PREVIEW_LIMIT && (
                <button type="button" class="btn small ghost" onClick={() => setShowAllPromoted((v) => !v)}>
                  {showAllPromoted
                    ? t('partner.journalShowLess')
                    : t('partner.journalShowAll', { n: promoted.length })}
                </button>
              )}
            </div>
            <div class="journal-promoted-list">
              {visiblePromoted.map((p) => (
                <span key={p.entry_id} class="journal-promoted-chip">
                  <span>{p.content.slice(0, 48)}</span>
                  <button
                    type="button"
                    class="btn small journal-revoke-btn"
                    disabled={revokingId !== ''}
                    onClick={() => void revoke(p.entry_id)}
                  >
                    {t('partner.journalRevoke')}
                  </button>
                </span>
              ))}
            </div>
          </>
        )}
        <div class="journal-security">{t('partner.journalSecurity')}</div>
      </div>
    </section>
  )
}
