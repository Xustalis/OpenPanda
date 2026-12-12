// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type AssistantModelPool } from '../../api/client'
import { t } from '../../i18n'
import { toast, toastError } from '../../components/toast'
import { SEMANTIC_SLOTS, budgetCutHint, type SemanticSlot } from './model-pool'

/** Lower section of Settings → Preferences → Models:
 *  6-slot semantic model pools with routing strategy, weights, and daily caps. */
export function ModelPoolsCard() {
  const [pools, setPools] = useState<Record<string, AssistantModelPool>>({})
  const [saving, setSaving] = useState(false)
  const [loaded, setLoaded] = useState(false)

  useEffect(() => {
    api.assistantModelPools()
      .then((res) => {
        setPools(res.model_pools ?? {})
        setLoaded(true)
      })
      .catch(() => setLoaded(true))
  }, [])

  function updatePool(slot: SemanticSlot, patch: Partial<AssistantModelPool>) {
    setPools((prev) => {
      const cur = prev[slot] ?? { members: [], strategy: 'priority', daily_limit_tokens: 0 }
      return { ...prev, [slot]: { ...cur, ...patch } }
    })
  }

  async function savePools() {
    setSaving(true)
    try {
      const res = await api.assistantSaveModelPools({ model_pools: pools })
      setPools(res.model_pools ?? {})
      toast(t('autonomy.saved'), 'success')
    } catch (err) {
      toastError(err)
    } finally {
      setSaving(false)
    }
  }

  if (!loaded) return null

  return (
    <section class="card" style="margin-top: 16px; padding: 16px;">
      <div style="display:flex;align-items:center;justify-content:space-between;gap:12px;margin-bottom:12px;">
        <h3 style="margin:0;font-size:14px;font-weight:600;">{t('partner.modelPoolsTitle')}</h3>
        <button type="button" class="btn small primary" disabled={saving} onClick={() => void savePools()}>
          {saving ? t('memory.saving') : t('common.save')}
        </button>
      </div>
      <div style="display:grid;gap:10px;">
        {SEMANTIC_SLOTS.map((slot) => {
          const p = pools[slot] ?? { members: [], strategy: 'priority', daily_limit_tokens: 0 }
          const modelsText = (p.members ?? []).map((m) => (m.weight ? `${m.model}:${m.weight}` : m.model)).join(', ')
          return (
            <div
              key={slot}
              style="display:grid;grid-template-columns:110px 1fr 130px 120px;gap:8px;align-items:center;padding:8px 0;border-top:1px solid var(--line);"
            >
              <div>
                <div class="mono" style="font-size:12px;font-weight:600;">{slot}</div>
                <div class="dim" style="font-size:11px;margin-top:2px;">
                  {budgetCutHint(slot, {
                    members: p.members ?? [],
                    strategy: p.strategy ?? 'priority',
                    daily_limit_tokens: p.daily_limit_tokens ?? 0,
                  })}
                </div>
              </div>
              <input
                type="text"
                class="input"
                value={modelsText}
                placeholder="modelA:80, modelB:20"
                onInput={(e) => {
                  const raw = (e.target as HTMLInputElement).value
                  const members = raw
                    .split(',')
                    .map((seg) => seg.trim())
                    .filter(Boolean)
                    .map((seg) => {
                      const [m, w] = seg.split(':')
                      const weight = w ? Number(w.trim()) : undefined
                      return { model: (m ?? '').trim(), ...(weight ? { weight } : {}) }
                    })
                    .filter((m) => m.model)
                  updatePool(slot, { members })
                }}
              />
              <select
                class="input"
                value={p.strategy ?? 'priority'}
                onChange={(e) =>
                  updatePool(slot, {
                    strategy: (e.target as HTMLSelectElement).value as AssistantModelPool['strategy'],
                  })
                }
              >
                <option value="priority">priority</option>
                <option value="weighted">weighted</option>
                <option value="quota_aware">quota_aware</option>
                <option value="capability_match">capability_match</option>
              </select>
              <input
                type="number"
                class="input"
                min={0}
                disabled={slot === 'primary'}
                value={p.daily_limit_tokens ?? 0}
                placeholder="0"
                onInput={(e) =>
                  updatePool(slot, { daily_limit_tokens: Number((e.target as HTMLInputElement).value) || 0 })
                }
              />
            </div>
          )
        })}
      </div>
    </section>
  )
}
