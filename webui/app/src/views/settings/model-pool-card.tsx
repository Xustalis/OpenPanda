// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import { api, type AssistantAutonomy, type AssistantModelPool, type AssistantModelPoolsResponse, type ModelsResponse, type RegisteredModelView } from '../../api/client'
import { t } from '../../i18n'
import { toast, toastError } from '../../components/toast'
import { notifyModelSaved, onModelSaved } from '../../model-events'
import { SEMANTIC_SLOTS, type SemanticSlot } from './model-pool'

/** The three plain-language roles the default view exposes. Everything else
 *  (the remaining semantic slots, weights, strategies and caps) lives under
 *  the advanced disclosure. */
const ROLES: SemanticSlot[] = ['primary', 'fast', 'background']

function fmtTokens(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(n % 1_000_000 === 0 ? 0 : 1)}M`
  if (n >= 1_000) return `${Math.round(n / 1_000)}k`
  return String(n)
}

/** Models & roles: one place for model routing.
 *
 *  The default model (the active entry model) drives the conversation and is
 *  the fallback for any role left on Automatic. The primary / fast /
 *  background roles map onto `assistant.autonomy.model_pools`, and the
 *  effective preview shows what the router will actually pick. All registered
 *  models come from the server — no free-text model names. */
export function ModelPoolsCard() {
  const [meta, setMeta] = useState<AssistantModelPoolsResponse | null>(null)
  const [autonomy, setAutonomy] = useState<AssistantAutonomy | null>(null)
  const [models, setModels] = useState<ModelsResponse | null>(null)
  const [pools, setPools] = useState<Record<string, AssistantModelPool>>({})
  const [loadError, setLoadError] = useState('')
  const [saving, setSaving] = useState(false)
  const [loaded, setLoaded] = useState(false)
  const aliveRef = useRef(true)

  async function reload() {
    try {
      const [poolRes, autoRes, modelRes] = await Promise.all([
        api.assistantModelPools(),
        api.assistantAutonomy(),
        api.models(),
      ])
      if (!aliveRef.current) return
      setMeta(poolRes)
      setPools(poolRes.model_pools ?? {})
      setAutonomy(autoRes)
      setModels(modelRes)
      setLoadError('')
      setLoaded(true)
    } catch (err) {
      if (!aliveRef.current) return
      setLoadError(err instanceof Error ? err.message : String(err))
      toastError(err)
    }
  }

  useEffect(() => {
    aliveRef.current = true
    void reload()
    const stop = onModelSaved(() => { void reload() })
    return () => {
      aliveRef.current = false
      stop()
    }
  }, [])

  if (loadError && !meta) {
    return (
      <section class="panel-card model-roles">
        <div class="panel-card-head">
          <span class="panel-card-title">{t('modelRoles.title')}</span>
        </div>
        <div class="panel-card-body">
          <p class="dim">{loadError}</p>
          <button type="button" class="btn small" onClick={() => void reload()}>{t('common.retry')}</button>
        </div>
      </section>
    )
  }
  if (!loaded || !meta) {
    return (
      <section class="panel-card model-roles">
        <div class="panel-card-head">
          <span class="panel-card-title">{t('modelRoles.title')}</span>
        </div>
        <div class="panel-card-body">
          <p class="dim">{t('common.loading')}</p>
        </div>
      </section>
    )
  }

  const registered: RegisteredModelView[] = meta.registered_models ?? []
  const options: Array<{ id: string; label: string; local?: boolean }> = registered.map((m) => ({
    id: m.id,
    label: m.name && m.model && m.name !== m.model ? `${m.name} · ${m.model}` : (m.model || m.id),
    local: m.local,
  }))
  const activeAlias = models?.active?.alias ?? ''
  if (activeAlias && !options.some((o) => o.id === activeAlias)) {
    options.unshift({ id: activeAlias, label: activeAlias })
  }
  const effective = meta.effective_models ?? {}
  const dailyCap = autonomy?.policy?.daily_budget ?? 0

  async function setDefaultModel(alias: string) {
    if (!alias || saving) return
    setSaving(true)
    try {
      await api.useModel(alias)
      notifyModelSaved()
      toast(t('models.switched', { alias }), 'success')
    } catch (err) {
      toastError(err)
    } finally {
      setSaving(false)
    }
  }

  async function savePools(
    next: Record<string, AssistantModelPool>,
    successCopy: string,
    savedRole?: SemanticSlot,
  ) {
    setSaving(true)
    const prevPersisted = meta?.model_pools ?? {}
    try {
      const res = await api.assistantSaveModelPools({ model_pools: next })
      if (!aliveRef.current) return
      const resolved = res.model_pools ?? next
      setMeta(res)
      if (savedRole) {
        // Preserve unsaved Advanced edits on other slots instead of wiping `pools`.
        setPools((current) => {
          const merged: Record<string, AssistantModelPool> = { ...resolved }
          for (const slot of SEMANTIC_SLOTS) {
            if (slot === savedRole) continue
            const curSlot = current[slot]
            const oldSlot = prevPersisted[slot]
            if (JSON.stringify(curSlot ?? null) !== JSON.stringify(oldSlot ?? null)) {
              if (curSlot) merged[slot] = curSlot
              else delete merged[slot]
            }
          }
          return merged
        })
      } else {
        setPools(resolved)
      }
      toast(successCopy, 'success')
    } catch (err) {
      if (!aliveRef.current) return
      toastError(err)
      void reload()
    } finally {
      if (aliveRef.current) setSaving(false)
    }
  }

  function setRole(role: SemanticSlot, value: string) {
    if (saving || !meta) return
    // Save against the last persisted model_pools snapshot so changing a simple
    // dropdown never silently commits unrelated Advanced edits, and preserve
    // secondary fallback members/weights when replacing only the primary pick.
    const next: Record<string, AssistantModelPool> = { ...(meta.model_pools ?? {}) }
    if (!value) {
      delete next[role]
    } else {
      const prev = next[role]
      const tail = (prev?.members ?? []).slice(1).filter((m) => m.model !== value)
      const head = prev?.members?.[0]
      next[role] = {
        members: [{ ...(head ?? {}), model: value }, ...tail],
        strategy: prev?.strategy ?? 'priority',
        daily_limit_tokens: prev?.daily_limit_tokens ?? 0,
      }
    }
    void savePools(next, t('autonomy.saved'), role)
  }

  function updatePool(slot: SemanticSlot, patch: Partial<AssistantModelPool>) {
    setPools((prev) => {
      const cur = prev[slot] ?? { members: [], strategy: 'priority', daily_limit_tokens: 0 }
      return { ...prev, [slot]: { ...cur, ...patch } }
    })
  }

  function addMember(slot: SemanticSlot, id: string) {
    if (!id) return
    const cur = pools[slot] ?? { members: [], strategy: 'priority', daily_limit_tokens: 0 }
    if ((cur.members ?? []).some((m) => m.model === id)) return
    updatePool(slot, { members: [...(cur.members ?? []), { model: id, weight: 100 }] })
  }

  function removeMember(slot: SemanticSlot, model: string) {
    const cur = pools[slot]
    if (!cur) return
    updatePool(slot, { members: (cur.members ?? []).filter((m) => m.model !== model) })
  }

  function setWeight(slot: SemanticSlot, model: string, weight: number) {
    const cur = pools[slot]
    if (!cur) return
    updatePool(slot, {
      members: (cur.members ?? []).map((m) => (m.model === model ? { ...m, weight: Math.min(100, Math.max(1, weight)) } : m)),
    })
  }

  return (
    <>
      <section class="card memory-card model-roles">
        <div class="memory-card-head">
          <span class="memory-card-name">{t('modelRoles.title')}</span>
          {dailyCap > 0 && <span class="memory-card-count mono">{t('modelRoles.dailyCap', { tokens: fmtTokens(dailyCap) })}</span>}
        </div>
        <p class="dim model-roles-sub">{t('modelRoles.subtitle')}</p>

        <div class="model-role-row">
          <div class="model-role-head">
            <span class="model-role-name">{t('modelRoles.defaultModel')}</span>
            <span class="dim model-role-desc">{t('modelRoles.defaultModelHint')}</span>
          </div>
          <select
            class="input model-role-select"
            value={activeAlias}
            disabled={saving || options.length === 0}
            aria-label={t('modelRoles.defaultModel')}
            onChange={(e) => void setDefaultModel((e.target as HTMLSelectElement).value)}
          >
            {options.length === 0 && <option value="">{t('modelRoles.noModels')}</option>}
            {activeAlias && !options.some((o) => o.id === activeAlias) && <option value={activeAlias}>{activeAlias}</option>}
            {options.map((o) => (
              <option key={o.id} value={o.id}>{o.label}</option>
            ))}
          </select>
        </div>

        {ROLES.map((role) => {
          const chosen = meta.model_pools?.[role]?.members?.[0]?.model ?? ''
          const effectiveModel = effective[role] || activeAlias
          return (
            <div key={role} class="model-role-row">
              <div class="model-role-head">
                <span class="model-role-name">{t(`modelRoles.role.${role}`)}</span>
                <span class="dim model-role-desc">{t(`modelRoles.role.${role}.desc`)}</span>
              </div>
              <div class="model-role-control">
                <select
                  class="input model-role-select"
                  value={chosen}
                  disabled={saving}
                  aria-label={t(`modelRoles.role.${role}`)}
                  onChange={(e) => setRole(role, (e.target as HTMLSelectElement).value)}
                >
                  <option value="">{t('modelRoles.auto')}</option>
                  {chosen && !options.some((o) => o.id === chosen) && <option value={chosen}>{chosen}</option>}
                  {options.map((o) => (
                    <option key={o.id} value={o.id}>{o.label}</option>
                  ))}
                </select>
                <span class="dim model-role-effective">
                  {t('modelRoles.effectiveNow', { model: effectiveModel || '—' })}
                </span>
              </div>
            </div>
          )
        })}

        <details class="model-roles-advanced">
          <summary>{t('modelRoles.advanced')}</summary>
          <div class="model-role-grid">
            {SEMANTIC_SLOTS.map((slot) => {
              const p = pools[slot] ?? { members: [], strategy: 'priority', daily_limit_tokens: 0 }
              const members = p.members ?? []
              return (
                <div key={slot} class="model-role-row">
                  <div class="model-role-head">
                    <span class="model-role-name">{t(`modelRoles.slot.${slot}`)}</span>
                    <span class="dim model-role-desc">{t(`modelRoles.slotDesc.${slot}`)}</span>
                  </div>
                  <div class="model-role-members">
                    {members.map((m) => (
                      <span key={m.model} class="model-role-chip">
                        <span class="mono">{m.model}</span>
                        <input
                          type="number"
                          class="input model-role-weight"
                          min={1}
                          max={100}
                          disabled={saving}
                          value={m.weight ?? 100}
                          aria-label={t('modelRoles.weight')}
                          onChange={(e) => {
                            const raw = Number((e.target as HTMLInputElement).value)
                            setWeight(slot, m.model, Number.isFinite(raw) ? raw : 100)
                          }}
                        />
                        <button type="button" class="btn small ghost" disabled={saving} aria-label={t('modelRoles.removeMember')} onClick={() => removeMember(slot, m.model)}>
                          ×
                        </button>
                      </span>
                    ))}
                    <select
                      class="input model-role-add"
                      value=""
                      disabled={saving}
                      aria-label={t('modelRoles.addMember')}
                      onChange={(e) => {
                        const el = e.target as HTMLSelectElement
                        addMember(slot, el.value)
                        el.value = ''
                      }}
                    >
                      <option value="">{t('modelRoles.addMember')}</option>
                      {options.filter((o) => !members.some((m) => m.model === o.id)).map((o) => (
                        <option key={o.id} value={o.id}>{o.label}</option>
                      ))}
                    </select>
                  </div>
                  <div class="model-role-controls">
                    <select
                      class="input"
                      disabled={saving}
                      value={p.strategy ?? 'priority'}
                      aria-label={t('modelRoles.strategy')}
                      onChange={(e) => updatePool(slot, { strategy: (e.target as HTMLSelectElement).value as AssistantModelPool['strategy'] })}
                    >
                      <option value="priority">{t('modelRoles.strategy.priority')}</option>
                      <option value="weighted">{t('modelRoles.strategy.weighted')}</option>
                      <option value="quota_aware">{t('modelRoles.strategy.quota_aware')}</option>
                      <option value="capability_match">{t('modelRoles.strategy.capability_match')}</option>
                    </select>
                    <input
                      type="number"
                      class="input model-role-limit"
                      min={0}
                      disabled={saving}
                      value={p.daily_limit_tokens ?? 0}
                      aria-label={t('modelRoles.dailyLimit')}
                      placeholder={t('modelRoles.unlimited')}
                      onInput={(e) => {
                        const raw = Number((e.target as HTMLInputElement).value)
                        updatePool(slot, { daily_limit_tokens: Number.isFinite(raw) && raw > 0 ? Math.round(raw) : 0 })
                      }}
                    />
                  </div>
                </div>
              )
            })}
          </div>
          <div class="model-role-actions">
            <button
              type="button"
              class="btn small primary"
              disabled={saving}
              onClick={() => void savePools(pools, t('autonomy.saved'))}
            >
              {saving ? t('memory.saving') : t('common.save')}
            </button>
          </div>
        </details>
      </section>
    </>
  )
}
