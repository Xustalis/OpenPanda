// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type AssistantJournalResponse, type LocalJournalItem } from '../api/client'
import { useLocaleRerender } from '../hooks'
import { t } from '../i18n'
import { Markdown } from '../md/render'
import { toast, toastError } from '../components/toast'

type Granularity = 'daily' | 'monthly' | 'yearly'

/** Two-column local journal viewer (data/journal/{yearly,monthly,daily}) with
 *  first-person prose reading, revocable long-term promotions, and isolation audit strip. */
export function MemoryJournalView({ refreshKey = 0 }: { refreshKey?: number }) {
  useLocaleRerender()
  const [data, setData] = useState<AssistantJournalResponse | null>(null)
  const [error, setError] = useState('')
  const [gran, setGran] = useState<Granularity>('daily')
  const [selected, setSelected] = useState<LocalJournalItem | null>(null)

  const load = () => {
    api.assistantJournal()
      .then((res) => {
        setError('')
        setData(res)
        const list = res[gran] ?? []
        setSelected((cur) => list.find((x) => x.period_key === cur?.period_key) ?? list[0] ?? null)
      })
      .catch((err) => {
        setError(err instanceof Error ? err.message : String(err))
      })
  }

  useEffect(load, [refreshKey])

  const items: LocalJournalItem[] = data ? (data[gran] ?? []) : []

  function switchGran(next: Granularity) {
    setGran(next)
    const list = data ? (data[next] ?? []) : []
    setSelected(list[0] ?? null)
  }

  async function revoke(entryId: string) {
    try {
      await api.assistantRevokeJournalPromotion(entryId)
      toast(t('inbox.saved'), 'success')
      load()
    } catch (err) {
      toastError(err)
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
  if (!data) return null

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
          <div class="journal-retention mono">{t('partner.journalRetention', { retention: data.retention })}</div>
          <div class="journal-list">
            {items.length === 0 ? (
              <span class="journal-empty-dash">{t('common.none')}</span>
            ) : (
              items.map((it) => (
                <button
                  key={it.period_key}
                  type="button"
                  class={`btn small journal-entry-btn${selected?.period_key === it.period_key ? ' primary' : ''}`}
                  onClick={() => setSelected(it)}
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
              <div class="journal-date mono">{selected.period_key}</div>
              <div class="journal-body"><Markdown text={selected.content} /></div>
            </>
          ) : (
            <p class="journal-quiet">{t('partner.quietLine')}</p>
          )}
        </article>
      </div>

      <div class="journal-promoted">
        {(data.promoted ?? []).length > 0 && (
          <>
            <div class="journal-promoted-head">{t('partner.journalPromoted')}</div>
            <div class="journal-promoted-list">
              {(data.promoted ?? []).slice(0, 8).map((p) => (
                <span key={p.entry_id} class="journal-promoted-chip">
                  <span>{p.content.slice(0, 48)}</span>
                  <button
                    type="button"
                    class="btn small journal-revoke-btn"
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
