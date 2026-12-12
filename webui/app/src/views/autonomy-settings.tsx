// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type AssistantAutonomy } from '../api/client'
import { t } from '../i18n'
import { toast, toastError } from '../components/toast'
import {
  addSlot,
  downgradeNote,
  levelOptions,
  removeSlot,
  toRequest,
  updateSlot,
  validateSlots,
  type AutonomySlot,
  type AutonomyState,
} from './autonomy-settings'

/** The model schedule of autonomous work: one row per purpose.
 *
 *  The form exposes the six things a row is made of — purpose, model, level,
 *  allowed actions, budget and hours. Grants are not created here: a row that
 *  needs one says so, and runs as a draft until the user grants it on the
 *  authorization page or in the weekly review. */
import {
  defaultTempo,
  tempoHint,
  type AutonomyTempo,
} from './settings/model-pool'

const TEMPO_TIERS: Array<{ id: AutonomyTempo; labelKey: string }> = [
  { id: 'off', labelKey: 'partner.tempoOff' },
  { id: 'light', labelKey: 'partner.tempoLight' },
  { id: 'balanced', labelKey: 'partner.tempoBalanced' },
  { id: 'abundant', labelKey: 'partner.tempoAbundant' },
]

export function AutonomySettingsView() {
  const [meta, setMeta] = useState<AssistantAutonomy | null>(null)
  const [state, setState] = useState<AutonomyState>({ enabled: false, slots: [] })
  const [tempo, setTempo] = useState<AutonomyTempo>(defaultTempo())
  const [newPurpose, setNewPurpose] = useState('')
  const [saving, setSaving] = useState(false)

  useEffect(() => {
    api.assistantAutonomy().then((res) => {
      setMeta(res)
      setState({ enabled: res.enabled, slots: res.slots })
      setNewPurpose(res.purposes.find((p) => !res.slots.some((s) => s.purpose === p)) ?? '')
    }).catch(toastError)
    api.assistantModelPools().then((res) => {
      if (res.tempo) setTempo(res.tempo)
    }).catch(() => {})
  }, [])

  if (!meta) return <section class="memory-page"><p class="dim">{t('common.loading')}</p></section>

  const grants = meta.grants
  const problems = validateSlots(state.slots)
  const freePurposes = meta.purposes.filter((p) => !state.slots.some((s) => s.purpose === p))

  function patch(index: number, values: Partial<AutonomySlot>) {
    setState((s) => ({ ...s, slots: updateSlot(s.slots, index, values) }))
  }

  async function save() {
    setSaving(true)
    try {
      const res = await api.assistantSaveAutonomy(toRequest(state))
      setMeta(res)
      setState({ enabled: res.enabled, slots: res.slots })
      toast(t('autonomy.saved'), 'success')
    } catch (err) {
      toastError(err)
    } finally {
      setSaving(false)
    }
  }

  async function selectTempo(next: AutonomyTempo) {
    setTempo(next)
    setState((s) => ({ ...s, enabled: next !== 'off' }))
    try {
      await api.assistantSaveModelPools({ tempo: next })
      toast(t('autonomy.saved'), 'success')
    } catch (err) {
      toastError(err)
    }
  }

  return (
    <section class="memory-page">
      <header class="memory-head">
        <h1 class="memory-head-title">{t('autonomy.title')}</h1>
        <p class="memory-head-meta">{t('autonomy.subtitle')}</p>
      </header>
      <div class="memory-overview">
        <div class="card memory-card" style="margin-bottom:12px;">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('partner.tempoTitle')}</span>
            <span class="dim" style="font-size:12px;">{tempoHint(tempo)}</span>
          </div>
          <div style="display:flex;flex-wrap:wrap;gap:8px;margin-top:8px;">
            {TEMPO_TIERS.map((tier) => (
              <button
                key={tier.id}
                type="button"
                class={`btn small${tempo === tier.id ? ' primary' : ''}`}
                aria-pressed={tempo === tier.id}
                onClick={() => void selectTempo(tier.id)}
              >
                {t(tier.labelKey)}
              </button>
            ))}
          </div>
        </div>
        <div class="card memory-card">
          <div class="memory-card-head">
            <label class="memory-card-name">
              <input
                type="checkbox"
                checked={state.enabled}
                onChange={(e) => setState((s) => ({ ...s, enabled: (e.target as HTMLInputElement).checked }))}
              />{' '}
              {t('autonomy.enabled')}
            </label>
            <div class="memory-card-tools">
              <button type="button" class="btn small primary" disabled={saving || problems.length > 0} onClick={() => void save()}>
                {saving ? t('memory.saving') : t('common.save')}
              </button>
            </div>
          </div>

          {state.slots.length === 0 ? (
            <p class="dim memory-empty">{t('autonomy.empty')}</p>
          ) : (
            <table class="autonomy-table">
              <thead>
                <tr>
                  <th>{t('autonomy.purpose')}</th>
                  <th>{t('autonomy.model')}</th>
                  <th>{t('autonomy.level')}</th>
                  <th>{t('autonomy.actions')}</th>
                  <th>{t('autonomy.bucket')}</th>
                  <th>{t('autonomy.dailyLimit')}</th>
                  <th>{t('autonomy.activeHours')}</th>
                  <th></th>
                </tr>
              </thead>
              <tbody>
                {state.slots.map((slot, index) => {
                  const options = levelOptions(slot, grants)
                  const note = downgradeNote(slot, grants)
                  return (
                    <tr key={slot.purpose}>
                      <td>{t(`autonomy.purpose.${slot.purpose}`)}</td>
                      <td>
                        <select value={slot.model} onChange={(e) => patch(index, { model: (e.target as HTMLSelectElement).value })}>
                          <option value="">{t('autonomy.modelPrimary')}</option>
                          {meta.models.map((m) => <option key={m} value={m}>{m}</option>)}
                          {slot.model !== '' && !meta.models.includes(slot.model) && (
                            <option value={slot.model}>{slot.model}</option>
                          )}
                        </select>
                      </td>
                      <td>
                        <select value={slot.level} onChange={(e) => patch(index, { level: (e.target as HTMLSelectElement).value })}>
                          {options.map((o) => (
                            <option key={o.level} value={o.level} disabled={!o.enabled}>
                              {t(`autonomy.level.${o.level}`)}{o.reason ? ` — ${t(o.reason)}` : ''}
                            </option>
                          ))}
                        </select>
                        {note && <p class="hint">{t(note)}</p>}
                      </td>
                      <td>
                        <input
                          type="text"
                          value={slot.allowed_actions.join(', ')}
                          placeholder={t('autonomy.actionsHint')}
                          aria-label={t('autonomy.actions')}
                          onInput={(e) => patch(index, {
                            allowed_actions: (e.target as HTMLInputElement).value.split(',').map((a) => a.trim()).filter(Boolean),
                          })}
                        />
                      </td>
                      <td>
                        <select value={slot.bucket} onChange={(e) => patch(index, { bucket: (e.target as HTMLSelectElement).value })}>
                          {meta.buckets.map((b) => <option key={b} value={b}>{b}</option>)}
                        </select>
                      </td>
                      <td>
                        <input
                          type="number"
                          min={0}
                          value={slot.daily_limit_tokens}
                          aria-label={t('autonomy.dailyLimit')}
                          onInput={(e) => patch(index, { daily_limit_tokens: Number((e.target as HTMLInputElement).value) || 0 })}
                        />
                      </td>
                      <td>
                        <input
                          type="text"
                          value={slot.active_hours}
                          placeholder="09:00-23:00"
                          aria-label={t('autonomy.activeHours')}
                          onInput={(e) => patch(index, { active_hours: (e.target as HTMLInputElement).value })}
                        />
                      </td>
                      <td>
                        <button
                          type="button"
                          class="icon-btn memory-entry-del"
                          title={t('autonomy.remove')}
                          aria-label={t('autonomy.remove')}
                          onClick={() => setState((s) => ({ ...s, slots: removeSlot(s.slots, index) }))}
                        >
                          ×
                        </button>
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          )}

          {problems.length > 0 && (
            <ul class="memory-entries">
              {problems.map((p, i) => <li key={i} class="memory-entry"><span class="memory-entry-text">{t(p)}</span></li>)}
            </ul>
          )}

          {freePurposes.length > 0 && (
            <div class="memory-card-tools">
              <select value={newPurpose} aria-label={t('autonomy.addSlot')} onChange={(e) => setNewPurpose((e.target as HTMLSelectElement).value)}>
                {freePurposes.map((p) => <option key={p} value={p}>{t(`autonomy.purpose.${p}`)}</option>)}
              </select>
              <button
                type="button"
                class="btn small"
                onClick={() => {
                  const purpose = newPurpose || freePurposes[0] || ''
                  setState((s) => ({ ...s, slots: addSlot(s.slots, purpose) }))
                  setNewPurpose(freePurposes.find((p) => p !== purpose) ?? '')
                }}
              >
                {t('autonomy.add')}
              </button>
            </div>
          )}
          <p class="hint">{t('autonomy.actionsHint')}: {meta.action_classes.join(', ')}</p>
        </div>
      </div>
    </section>
  )
}
