// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type PrivacyEgressView } from '../api/client.js'
import { t } from '../i18n/index.ts'
import { useLocaleRerender } from '../hooks.ts'
import { toast, toastError } from '../components/toast.tsx'

/** Personal-agent privacy control: the 30-day per-provider/per-source egress
 *  view, the one-click pause switches, and the per-source privacy tier.
 *
 *  The gate itself lives in internal/security (egress_pauses, source_privacy_tiers)
 *  and every outbound model call consults it; this card is the honest surface
 *  the user needs to see what left the machine and to stop a source or a
 *  provider without rotating a key. */
export function PrivacyEgressCard() {
  useLocaleRerender()
  const [view, setView] = useState<PrivacyEgressView | null>(null)
  const [failed, setFailed] = useState('')
  const [busy, setBusy] = useState('')
  const [sourceInput, setSourceInput] = useState('')
  const [tierPick, setTierPick] = useState('strict')

  async function load() {
    try {
      setView(await api.privacyEgress())
      setFailed('')
    } catch (err) {
      setFailed(err instanceof Error ? err.message : String(err))
    }
  }

  useEffect(() => {
    void load()
  }, [])

  async function togglePause(kind: string, value: string, paused: boolean) {
    setBusy(kind + ':' + value)
    try {
      await api.privacySetPause({ scope_kind: kind, scope_value: value, paused })
      await load()
      toast(t('privacy.saved'), 'success')
    } catch (err) {
      toastError(err)
    } finally {
      setBusy('')
    }
  }

  async function setTier(source: string, tier: string) {
    if (!source.trim()) return
    setBusy('tier:' + source)
    try {
      const res = await api.privacySetTier(source.trim(), tier)
      await load()
      // The backend's capability note is the source of truth for the
      // downgrade: show it rather than paraphrasing it.
      toast(res.note?.text || t('privacy.saved'), 'success')
      setSourceInput('')
    } catch (err) {
      toastError(err)
    } finally {
      setBusy('')
    }
  }

  function isPaused(kind: string, value: string): boolean {
    return !!view?.pauses?.some((p) => p.paused && p.scope_kind === kind && p.scope_value === value)
  }

  if (failed) {
    return (
      <div class="card settings-card">
        <h2 class="block-title">{t('privacy.title')}</h2>
        <p class="gate-error">{failed}</p>
        <button type="button" class="btn small" onClick={() => void load()}>{t('common.retry')}</button>
      </div>
    )
  }
  if (!view) {
    return (
      <div class="card settings-card">
        <h2 class="block-title">{t('privacy.title')}</h2>
        <p class="dim"><span class="spinner spinner-inline" aria-hidden="true" />{t('common.loading')}</p>
      </div>
    )
  }

  const tiers = view.tiers ?? {}
  return (
    <div class="card settings-card">
      <h2 class="block-title">{t('privacy.title')}</h2>
      <p class="hint">{t('privacy.hint', { days: String(view.days) })}</p>

      <div class="privacy-row">
        <strong>{t('privacy.globalPause')}</strong>
        <button
          type="button"
          class={'btn small' + (view.global_paused ? '' : ' danger')}
          disabled={busy === 'global:*'}
          onClick={() => void togglePause('global', '*', !view.global_paused)}
        >
          {view.global_paused ? t('privacy.resume') : t('privacy.pauseAll')}
        </button>
      </div>

      {view.pauses.filter((p) => p.paused).length > 0 && (
        <div>
          <h3 class="block-title">{t('privacy.pausedNow')}</h3>
          <ul style="list-style:none;padding:0;margin:0;display:grid;gap:6px">
            {view.pauses.filter((p) => p.paused).map((p) => (
              <li key={p.scope_kind + ':' + p.scope_value} style="display:flex;gap:8px;align-items:center;justify-content:space-between">
                <span class="mono" style="font-size:12px">
                  {p.scope_kind === 'global' ? t('privacy.globalPause') : p.scope_kind + ' · ' + p.scope_value}
                  {p.reason ? ' — ' + p.reason : ''}
                </span>
                <button
                  type="button"
                  class="btn small"
                  disabled={busy === p.scope_kind + ':' + p.scope_value}
                  onClick={() => void togglePause(p.scope_kind, p.scope_value, false)}
                >
                  {t('privacy.resume')}
                </button>
              </li>
            ))}
          </ul>
        </div>
      )}

      <div>
        <h3 class="block-title">{t('privacy.byProvider')}</h3>
        {view.providers.length === 0 ? (
          <p class="dim">{t('privacy.empty')}</p>
        ) : (
          <table class="table">
            <thead>
              <tr>
                <th>{t('privacy.colName')}</th>
                <th>{t('privacy.colCalls')}</th>
                <th>{t('privacy.colTokens')}</th>
                <th>{t('privacy.colRedacted')}</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {view.providers.map((row) => (
                <tr key={row.name}>
                  <td>{row.name}</td>
                  <td class="mono">{row.rows}</td>
                  <td class="mono">{row.tokens}</td>
                  <td class="mono">{row.redacted_rows}</td>
                  <td>
                    <button
                      type="button"
                      class="btn small"
                      disabled={busy === 'provider:' + row.name}
                      onClick={() => void togglePause('provider', row.name, !isPaused('provider', row.name))}
                    >
                      {isPaused('provider', row.name) ? t('privacy.resume') : t('privacy.pause')}
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>

      <div>
        <h3 class="block-title">{t('privacy.bySource')}</h3>
        {view.sources.length === 0 ? (
          <p class="dim">{t('privacy.empty')}</p>
        ) : (
          <table class="table">
            <thead>
              <tr>
                <th>{t('privacy.colName')}</th>
                <th>{t('privacy.colCalls')}</th>
                <th>{t('privacy.colTokens')}</th>
                <th>{t('privacy.colRedacted')}</th>
                <th>{t('privacy.colTier')}</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {view.sources.map((row) => (
                <tr key={row.name}>
                  <td>{row.name}</td>
                  <td class="mono">{row.rows}</td>
                  <td class="mono">{row.tokens}</td>
                  <td class="mono">{row.redacted_rows}</td>
                  <td>
                    <select
                      class="input"
                      value={tiers[row.name] ?? 'standard'}
                      onChange={(e) => void setTier(row.name, (e.target as HTMLSelectElement).value)}
                    >
                      {view.tier_values.map((tier) => (
                        <option key={tier} value={tier}>{t('privacy.tier.' + tier)}</option>
                      ))}
                    </select>
                  </td>
                  <td>
                    <button
                      type="button"
                      class="btn small"
                      disabled={busy === 'source:' + row.name}
                      onClick={() => void togglePause('source', row.name, !isPaused('source', row.name))}
                    >
                      {isPaused('source', row.name) ? t('privacy.resume') : t('privacy.pause')}
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>

      <div>
        <h3 class="block-title">{t('privacy.setTierTitle')}</h3>
        <div class="privacy-tier-row">
          <label>
            <span class="dim">{t('privacy.sourceLabel')}</span>
            <select
              class="input"
              value={sourceInput}
              onChange={(e) => setSourceInput((e.target as HTMLSelectElement).value)}
            >
              <option value="">{t('privacy.sourcePick')}</option>
              {Array.from(new Set([
                'chat', 'imap_readonly', 'calendar_ics', 'caldav', 'eventkit',
                'rss_macro', 'web_watch', 'obsidian_vault', 'tsync',
                ...view.sources.map((s) => s.name),
              ])).map((src) => (
                <option key={src} value={src}>{src}</option>
              ))}
            </select>
          </label>
          <label>
            <span class="dim">{t('privacy.colTier')}</span>
            <select class="input" value={tierPick} onChange={(e) => setTierPick((e.target as HTMLSelectElement).value)}>
              {view.tier_values.map((tier) => (
                <option key={tier} value={tier}>{t('privacy.tier.' + tier)}</option>
              ))}
            </select>
          </label>
          <button
            type="button"
            class="btn primary small"
            disabled={busy !== '' || !sourceInput.trim()}
            onClick={() => void setTier(sourceInput, tierPick)}
          >
            {t('privacy.applyTier')}
          </button>
        </div>
        <p class="hint">{t('privacy.tierHint')}</p>
      </div>
    </div>
  )
}
