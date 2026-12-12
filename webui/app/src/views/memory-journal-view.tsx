// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type AssistantJournalResponse, type LocalJournalItem } from '../api/client'
import { t } from '../i18n'
import { toast, toastError } from '../components/toast'

type Granularity = 'daily' | 'monthly' | 'yearly'

/** Two-column local journal viewer (data/journal/{yearly,monthly,daily}) with
 *  first-person prose reading, revocable long-term promotions, and isolation audit strip. */
export function MemoryJournalView() {
  const [data, setData] = useState<AssistantJournalResponse | null>(null)
  const [gran, setGran] = useState<Granularity>('daily')
  const [selected, setSelected] = useState<LocalJournalItem | null>(null)

  const load = () => {
    api.assistantJournal()
      .then((res) => {
        setData(res)
        const list = res[gran] ?? []
        setSelected((cur) => list.find((x) => x.period_key === cur?.period_key) ?? list[0] ?? null)
      })
      .catch(() => {})
  }

  useEffect(load, [])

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

  if (!data) return null

  return (
    <section class="card" style="padding:16px;margin-bottom:16px;">
      <div style="display:grid;grid-template-columns:220px 1fr;gap:16px;min-height:220px;">
        <aside style="border-right:1px solid var(--line);padding-right:12px;display:flex;flex-direction:column;gap:8px;">
          <div style="display:flex;gap:4px;flex-wrap:wrap;">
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
          <div class="dim mono" style="font-size:11px;">retention: {data.retention}</div>
          <div style="display:flex;flex-direction:column;gap:4px;overflow:auto;max-height:260px;">
            {items.length === 0 ? (
              <span class="dim" style="font-size:12px;">—</span>
            ) : (
              items.map((it) => (
                <button
                  key={it.period_key}
                  type="button"
                  class={`btn small${selected?.period_key === it.period_key ? ' primary' : ''}`}
                  style="justify-content:flex-start;text-align:left;"
                  onClick={() => setSelected(it)}
                >
                  {it.period_key}
                </button>
              ))
            )}
          </div>
        </aside>

        <article style="display:flex;flex-direction:column;gap:12px;">
          {selected ? (
            <>
              <div class="mono dim" style="font-size:12px;">{selected.period_key}</div>
              <div style="font-size:14px;line-height:1.8;white-space:pre-wrap;">{selected.content}</div>
            </>
          ) : (
            <p class="dim" style="font-size:13px;margin:0;">{t('partner.quietLine')}</p>
          )}
        </article>
      </div>

      <div style="margin-top:14px;padding-top:12px;border-top:1px solid var(--line);display:grid;gap:8px;">
        <div style="font-size:12px;font-weight:600;">{t('partner.journalPromoted')}</div>
        <div style="display:flex;flex-wrap:wrap;gap:6px;">
          {(data.promoted ?? []).slice(0, 8).map((p) => (
            <span
              key={p.entry_id}
              style="display:inline-flex;align-items:center;gap:6px;padding:4px 8px;border:1px solid var(--line);border-radius:999px;font-size:12px;"
            >
              <span>{p.content.slice(0, 48)}</span>
              <button
                type="button"
                class="btn small"
                style="padding:1px 6px;font-size:11px;"
                onClick={() => void revoke(p.entry_id)}
              >
                {t('partner.journalRevoke')}
              </button>
            </span>
          ))}
        </div>
        <div class="dim" style="font-size:11px;">{t('partner.journalSecurity')}</div>
      </div>
    </section>
  )
}
