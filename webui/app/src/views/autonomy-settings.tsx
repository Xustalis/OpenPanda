// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import {
  api,
  type AssistantAutonomy,
  type AssistantProtectedRelationship,
  type AutonomyCapabilities,
  type AutonomyInterpretResponse,
  type AutonomyPolicy,
  type ProactiveDiagnosticsResponse,
  type ProactiveSilenceReason,
} from '../api/client'
import { t } from '../i18n'
import { useLocaleRerender } from '../hooks'
import { navigate } from '../nav'
import { Icon } from '../components/icons'
import { toast, toastError } from '../components/toast'
import { silenceReasonText } from '../components/proactive-reasons'
import { defaultTempo, type AutonomyTempo } from './settings/model-pool'

const TEMPO_TIERS: Array<{ id: AutonomyTempo; labelKey: string }> = [
  { id: 'off', labelKey: 'partner.tempoOff' },
  { id: 'light', labelKey: 'partner.tempoLight' },
  { id: 'balanced', labelKey: 'partner.tempoBalanced' },
  { id: 'abundant', labelKey: 'partner.tempoAbundant' },
]

interface CapabilityItem {
  key: keyof AutonomyCapabilities
}

const CAPABILITY_ITEMS: CapabilityItem[] = [
  { key: 'sensing' },
  { key: 'thinking' },
  { key: 'sandbox' },
  { key: 'research' },
]

const BUDGET_PRESETS = [
  { tier: 'low', tokens: 50_000, key: 'autonomy.budgetLow' },
  { tier: 'standard', tokens: 200_000, key: 'autonomy.budgetStandard' },
  { tier: 'high', tokens: 800_000, key: 'autonomy.budgetHigh' },
] as const

const HOURS_PRESETS = [
  { value: '09:00-23:00', label: '09:00–23:00' },
  { value: '08:00-20:00', label: '08:00–20:00' },
  { value: '', label: '' },
] as const

function fallbackPolicy(meta: AssistantAutonomy): AutonomyPolicy {
  if (meta.policy) return meta.policy
  return {
    tempo: meta.tempo ?? defaultTempo(),
    capabilities: { sensing: true, thinking: true, sandbox: false, research: false },
    active_hours: '',
    daily_budget_tier: 'standard',
    daily_budget: 200_000,
    model_strategy: 'auto',
    external_actions: false,
  }
}

function defaultCapsForTempo(tempo: AutonomyTempo): AutonomyCapabilities {
  if (tempo === 'light') return { sensing: true, thinking: false, sandbox: false, research: false }
  if (tempo === 'balanced') return { sensing: true, thinking: true, sandbox: false, research: true }
  if (tempo === 'abundant') return { sensing: true, thinking: true, sandbox: true, research: true }
  return { sensing: true, thinking: true, sandbox: false, research: false }
}

/** Intent-driven Autonomy Settings:
 *  Users express high-level intent (plain language, tempo, 4 capability
 *  switches, and 3 global guardrails); the server automatically synthesizes
 *  optimal per-purpose slots, models, budgets, and safety boundaries. */
export function AutonomySettingsView() {
  const [meta, setMeta] = useState<AssistantAutonomy | null>(null)
  const [policy, setPolicy] = useState<AutonomyPolicy | null>(null)
  const [nlInput, setNlInput] = useState('')
  const [interpreting, setInterpreting] = useState(false)
  const [preview, setPreview] = useState<AutonomyInterpretResponse | null>(null)
  const [customHours, setCustomHours] = useState('')
  const [customBudgetK, setCustomBudgetK] = useState('')
  const [saving, setSaving] = useState(false)
  const savingRef = useRef(false)
  const [diag, setDiag] = useState<ProactiveDiagnosticsResponse | null>(null)
  const [pauseBusy, setPauseBusy] = useState(false)
  const [reaching, setReaching] = useState(false)
  const [lastReachSession, setLastReachSession] = useState('')
  const [pushBusy, setPushBusy] = useState(false)
  const [pushEndpoint, setPushEndpoint] = useState('')
  const [grantClass, setGrantClass] = useState('')
  const [grantTTL, setGrantTTL] = useState(168)
  const [grantScope, setGrantScope] = useState('')
  const [grantBusy, setGrantBusy] = useState(false)
  const [loadError, setLoadError] = useState('')
  const [relationships, setRelationships] = useState<AssistantProtectedRelationship[]>([])
  const [relInput, setRelInput] = useState('')
  const [relBusy, setRelBusy] = useState(false)
  const aliveRef = useRef(true)

  useLocaleRerender()

  async function reloadAll() {
    try {
      const res = await api.assistantAutonomy()
      if (!aliveRef.current) return
      const pol = fallbackPolicy(res)
      setLoadError('')
      setMeta(res)
      setPolicy(pol)
      setCustomHours(pol.active_hours || '')
      setCustomBudgetK(pol.daily_budget > 0 ? String(Math.round(pol.daily_budget / 1000)) : '')
      setGrantClass((cur) => cur || res.action_classes?.[0] || '')
    } catch (err) {
      if (!aliveRef.current) return
      setLoadError(err instanceof Error ? err.message : t('autonomy.loadError'))
      toastError(err)
    }
  }

  async function loadRelationships() {
    try {
      const res = await api.assistantProtectedRelationships()
      if (aliveRef.current) setRelationships(res.relationships ?? [])
    } catch {
      /* additive panel */
    }
  }

  async function loadDiagnostics() {
    try {
      const res = await api.assistantProactiveDiagnostics()
      if (aliveRef.current) setDiag(res)
    } catch {
      /* diagnostics are additive: a failure leaves the panel hidden */
    }
  }

  useEffect(() => {
    aliveRef.current = true
    void reloadAll()
    void loadDiagnostics()
    void loadRelationships()
    if (typeof navigator !== 'undefined' && 'serviceWorker' in navigator && 'PushManager' in window) {
      navigator.serviceWorker.getRegistration().then((reg) => {
        if (!aliveRef.current || !reg) return
        void reg.pushManager.getSubscription().then((sub) => {
          if (aliveRef.current && sub?.endpoint) setPushEndpoint(sub.endpoint)
        }).catch(() => {})
      }).catch(() => {})
    }
    return () => { aliveRef.current = false }
  }, [])

  if (loadError && (!meta || !policy)) {
    return (
      <section class="memory-page autonomy-page" role="alert">
        <p class="gate-error">{loadError}</p>
        <button type="button" class="btn small" onClick={() => { setLoadError(''); void reloadAll(); void loadDiagnostics() }}>
          {t('common.retry')}
        </button>
      </section>
    )
  }
  if (!meta || !policy) {
    return <section class="memory-page autonomy-page"><p class="dim">{t('common.loading')}</p></section>
  }

  const registeredCount = (meta.registered_models ?? meta.models ?? []).length
  const zeroModels = registeredCount === 0
  const actionLabel = (ac: string) => t(`autonomy.action.${ac}`, ac)
  const bucketLabel = (bucket: string) => t(`autonomy.bucket.${bucket}`, bucket)

  async function applyPolicy(next: AutonomyPolicy): Promise<boolean> {
    if (savingRef.current) return false
    savingRef.current = true
    setSaving(true)
    try {
      const res = await api.assistantSaveAutonomy({ policy: next })
      const resolved = fallbackPolicy(res)
      setMeta(res)
      setPolicy(resolved)
      setCustomHours(resolved.active_hours || '')
      setCustomBudgetK(resolved.daily_budget > 0 ? String(Math.round(resolved.daily_budget / 1000)) : '')
      setPreview(null)
      toast(t('autonomy.saved'), 'success')
      void loadDiagnostics()
      return true
    } catch (err) {
      toastError(err)
      return false
    } finally {
      savingRef.current = false
      setSaving(false)
    }
  }

  async function handleInterpret(e?: Event) {
    e?.preventDefault()
    const text = nlInput.trim()
    if (!text || interpreting) return
    setInterpreting(true)
    try {
      const res = await api.assistantInterpretAutonomy(text)
      setPreview(res)
    } catch (err) {
      toastError(err)
    } finally {
      setInterpreting(false)
    }
  }

  function handleTempoClick(nextTempo: AutonomyTempo) {
    if (!policy || saving || policy.tempo === nextTempo) return
    if (meta?.simple_mode && nextTempo !== 'off' && nextTempo !== 'light') {
      toast(t(zeroModels ? 'autonomy.zeroModelNotice' : 'autonomy.singleModelOnlyLight'), 'info')
      return
    }
    const hadAnyCap = Object.values(policy.capabilities).some(Boolean)
    const nextCaps = !hadAnyCap || policy.tempo === 'off'
      ? defaultCapsForTempo(nextTempo)
      : policy.capabilities
    void applyPolicy({ ...policy, tempo: nextTempo, capabilities: nextCaps })
  }

  function capabilityAllowed(key: keyof AutonomyCapabilities, tempo: AutonomyTempo): boolean {
    if (tempo === 'off') return true
    if (key === 'sensing') return true
    if (key === 'thinking' || key === 'research') return tempo === 'balanced' || tempo === 'abundant'
    if (key === 'sandbox') return tempo === 'abundant'
    return true
  }

  function handleCapabilityToggle(key: keyof AutonomyCapabilities) {
    if (!policy || saving) return
    const nextEnabled = !policy.capabilities[key]
    const nextTempo: AutonomyTempo = nextEnabled && policy.tempo === 'off'
      ? (meta?.simple_mode ? 'light' : 'balanced')
      : policy.tempo
    if (nextEnabled && !capabilityAllowed(key, nextTempo)) {
      toast(t(meta?.simple_mode ? (zeroModels ? 'autonomy.zeroModelNotice' : 'autonomy.singleModelOnlyLight') : 'autonomy.capLockedHint'), 'info')
      return
    }
    void applyPolicy({
      ...policy,
      tempo: nextTempo,
      capabilities: { ...policy.capabilities, [key]: nextEnabled },
    })
  }

  const summaryLines = meta.summary ?? []
  const recommendedModel = meta.recommended_model || ''
  const localModel = meta.local_model || ''
  const customHoursValid = customHours.trim() === '' || /^([01]\d|2[0-3]):([0-5]\d)-([01]\d|2[0-3]):([0-5]\d)$/.test(customHours.trim())
  const blockingReasons: ProactiveSilenceReason[] = (diag?.diagnostics.reasons ?? []).filter((r) => r.blocking)

  const activePools = Object.entries(meta.model_pools ?? {}).filter(([k, p]) => k !== 'embedding' && (p.members?.length ?? 0) > 0)
  const activeGrants = meta.grants_detail ?? []
  const paused = diag?.diagnostics.paused ?? meta.paused ?? false

  async function togglePause() {
    if (pauseBusy) return
    setPauseBusy(true)
    try {
      await api.assistantSetPaused(!paused)
      await Promise.all([reloadAll(), loadDiagnostics()])
    } catch (err) {
      toastError(err)
    } finally {
      setPauseBusy(false)
    }
  }

  async function addGrant(e: Event) {
    e.preventDefault()
    if (!grantClass || grantBusy) return
    const scope = grantScope.trim()
    if (scope) {
      try {
        JSON.parse(scope)
      } catch {
        toast(t('autonomy.grantInvalidScope'), 'error')
        return
      }
    }
    setGrantBusy(true)
    try {
      await api.assistantCreateGrant(grantClass, scope || '{}', grantTTL)
      setGrantScope('')
      toast(t('autonomy.grantCreated'), 'success')
      await reloadAll()
    } catch (err) {
      toastError(err)
    } finally {
      setGrantBusy(false)
    }
  }

  async function revokeGrant(id: string) {
    if (grantBusy) return
    setGrantBusy(true)
    try {
      await api.assistantDeleteGrant(id)
      toast(t('autonomy.grantRevoked'), 'success')
      await reloadAll()
    } catch (err) {
      toastError(err)
    } finally {
      setGrantBusy(false)
    }
  }

  async function reachNow() {
    if (reaching) return
    setReaching(true)
    try {
      const res = await api.assistantProactiveReachNow()
      setLastReachSession(res.session_id || '')
      toast(t('autonomy.reachNowSent'), 'success')
      await loadDiagnostics()
    } catch (err) {
      toastError(err)
    } finally {
      setReaching(false)
    }
  }

  async function enablePush() {
    if (pushBusy) return
    setPushBusy(true)
    try {
      if (!('serviceWorker' in navigator) || !('PushManager' in window)) {
        toast(t('autonomy.pushUnsupported'), 'error')
        return
      }
      const status = await api.pushStatus()
      if (!status.enabled) {
        toast(t('autonomy.pushDisabled'), 'info')
        return
      }
      const permission = await Notification.requestPermission()
      if (permission !== 'granted') {
        toast(t('autonomy.pushDenied'), 'error')
        return
      }
      const reg = await Promise.race([
        navigator.serviceWorker.ready,
        new Promise<never>((_, reject) => setTimeout(() => reject(new Error(t('autonomy.pushUnsupported'))), 5000)),
      ])
      const { key } = await api.pushKey()
      const padded = key.replace(/-/g, '+').replace(/_/g, '/')
      const raw = atob(padded + '='.repeat((4 - (padded.length % 4)) % 4))
      const applicationServerKey = new Uint8Array(raw.length)
      for (let i = 0; i < raw.length; i++) applicationServerKey[i] = raw.charCodeAt(i)
      const sub = await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey })
      const json = sub.toJSON()
      if (!json.endpoint || !json.keys?.p256dh || !json.keys?.auth) {
        toast(t('autonomy.pushUnsupported'), 'error')
        return
      }
      await api.pushSubscribe({ endpoint: json.endpoint, keys: { p256dh: json.keys.p256dh, auth: json.keys.auth } })
      setPushEndpoint(json.endpoint)
      toast(t('autonomy.pushSubscribed'), 'success')
      await loadDiagnostics()
    } catch (err) {
      toastError(err)
    } finally {
      setPushBusy(false)
    }
  }

  async function confirmRelationship(personId: string) {
    const clean = personId.trim()
    if (!clean || relBusy) return
    setRelBusy(true)
    try {
      await api.assistantConfirmProtectedRelationship(clean)
      if (aliveRef.current) {
        setRelInput('')
        toast(t('autonomy.relationshipsConfirmed'), 'success')
      }
      await loadRelationships()
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setRelBusy(false)
    }
  }

  async function disablePush() {
    if (pushBusy || !pushEndpoint) return
    setPushBusy(true)
    try {
      await api.pushUnsubscribe(pushEndpoint)
      if (typeof navigator !== 'undefined' && 'serviceWorker' in navigator) {
        const reg = await navigator.serviceWorker.getRegistration().catch(() => undefined)
        const sub = await reg?.pushManager.getSubscription().catch(() => null)
        if (sub) await sub.unsubscribe().catch(() => {})
      }
      if (!aliveRef.current) return
      setPushEndpoint('')
      toast(t('autonomy.pushUnsubscribed'), 'success')
      await loadDiagnostics()
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setPushBusy(false)
    }
  }

  return (
    <section class="memory-page autonomy-page">
      <header class="memory-head">
        <p class="memory-head-meta">
          {t('autonomy.smartSubtitle')}
        </p>
      </header>

      <div class="memory-overview autonomy-stack">
        {(zeroModels || meta.simple_mode) && (
          <div class="card memory-card autonomy-simple-notice" role="status">
            <p>{t(zeroModels ? 'autonomy.zeroModelNotice' : 'autonomy.simpleModeNotice')}</p>
            <button type="button" class="btn small primary" onClick={() => navigate({ view: 'settings', tab: 'models' })}>
              {t('autonomy.simpleModeAction')}
            </button>
          </div>
        )}
        {/* 1. Natural-language smart policy bar */}
        <form class="card memory-card autonomy-nl-card" onSubmit={(e) => void handleInterpret(e)}>
          <div class="autonomy-nl-row">
            <input
              type="text"
              class="input autonomy-nl-input"
              value={nlInput}
              disabled={interpreting || saving}
              placeholder={t('autonomy.nlPlaceholder')}
              onInput={(e) => setNlInput((e.target as HTMLInputElement).value)}
            />
            <button
              type="submit"
              class="btn small primary autonomy-nl-btn"
              disabled={interpreting || saving || nlInput.trim() === ''}
            >
              {interpreting ? t('autonomy.nlParsing') : t('autonomy.nlInterpret')}
            </button>
          </div>

          {preview && (
            <div class="autonomy-preview-box">
              <div class="autonomy-preview-head">
                <span class="autonomy-preview-title">
                  {t('autonomy.previewTitle')}
                </span>
                <div class="autonomy-preview-actions">
                  <button
                    type="button"
                    class="btn small"
                    disabled={saving}
                    onClick={() => setPreview(null)}
                  >
                    {t('common.cancel')}
                  </button>
                  <button
                    type="button"
                    class="btn small primary"
                    disabled={saving}
                    onClick={() => {
                      void applyPolicy(preview.policy).then((ok) => {
                        if (ok) setNlInput('')
                      })
                    }}
                  >
                    {t('autonomy.previewApply')}
                  </button>
                </div>
              </div>
              {preview.changes.length > 0 ? (
                <ul class="autonomy-preview-changes">
                  {preview.changes.map((c, i) => <li key={i}>{c}</li>)}
                </ul>
              ) : (
                <p class="dim autonomy-preview-empty">
                  {t('autonomy.previewEmpty')}
                </p>
              )}
            </div>
          )}
        </form>

        {/* 2. Real-time plain-language summary */}
        {summaryLines.length > 0 && (
          <div class={`autonomy-summary-banner${policy.tempo === 'off' ? ' off' : ''}`}>
            <span class={`autonomy-summary-dot${policy.tempo !== 'off' ? ' active' : ''}`} aria-hidden="true" />
            <ul class="autonomy-summary-list">
              {summaryLines.map((line, i) => <li key={i}>{line}</li>)}
            </ul>
          </div>
        )}

        {/* 3. Global Tempo cadence */}
        <div class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('partner.tempoTitle')}</span>
          </div>
          <div class="autonomy-tempo-grid" role="radiogroup" aria-label={t('partner.tempoTitle')}>
            {TEMPO_TIERS.map((tier) => {
              const active = policy.tempo === tier.id
              return (
                <button
                  key={tier.id}
                  type="button"
                  role="radio"
                  aria-checked={active}
                  class={`autonomy-tempo-option${active ? ' active' : ''}`}
                  disabled={saving}
                  onClick={() => handleTempoClick(tier.id)}
                >
                  <span class="autonomy-tempo-option-head">
                    <span class={`autonomy-tempo-dot${active ? ' active' : ''}`} aria-hidden="true" />
                    <span class="autonomy-tempo-label">{t(tier.labelKey)}</span>
                  </span>
                  <span class="autonomy-tempo-desc">{t('partner.hint.' + tier.id)}</span>
                </button>
              )
            })}
          </div>
        </div>

        {/* 3b. Why isn't it talking to me? — diagnostics + pause + reach-now */}
        <div class="card memory-card autonomy-diagnostics">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('autonomy.diagnosticsTitle')}</span>
            <div class="memory-card-tools autonomy-diag-actions">
              <button
                type="button"
                class={`btn small${paused ? ' primary' : ''}`}
                disabled={pauseBusy}
                onClick={() => void togglePause()}
              >
                {paused ? t('inbox.paused') : t('inbox.pause')}
              </button>
              <button
                type="button"
                class="btn small primary"
                disabled={reaching || paused}
                onClick={() => void reachNow()}
              >
                {reaching ? t('autonomy.reachNowSending') : t('autonomy.reachNow')}
              </button>
            </div>
          </div>
          {diag ? (
            <>
              <p class={diag.diagnostics.can_speak && !paused ? 'inbox-status ready' : 'inbox-status'}>
                {paused ? t('autonomy.reason.paused') : diag.diagnostics.can_speak ? t('autonomy.diagReady') : t('autonomy.diagSilent')}
              </p>
              {diag.delivery.runner_active === false && (
                <p class="autonomy-runner-warn" role="status">
                  <Icon name="alert" size={13} />
                  <span>{t('autonomy.diagNoRunner')}</span>
                </p>
              )}
              {blockingReasons.length > 0 && (
                <ul class="inbox-reasons">
                  {blockingReasons.map((reason, i) => (
                    <li key={`${reason.code}-${i}`}>{silenceReasonText(reason)}</li>
                  ))}
                </ul>
              )}
              <p class="dim autonomy-diagnostics-meta">
                {t('autonomy.diagMaterial', {
                  calendar: diag.diagnostics.material.calendar_upcoming,
                  commitments: diag.diagnostics.material.commitments_due,
                  ephemeral: diag.diagnostics.material.ephemeral_due,
                  peer: diag.diagnostics.material.peer_notes,
                  cards: diag.diagnostics.material.pending_cards,
                  stage: t(`autonomy.stage.${diag.diagnostics.relationship_stage}`, diag.diagnostics.relationship_stage),
                })}
              </p>
              <div class="autonomy-diagnostics-delivery">
                <span class="dim">
                  {diag.delivery.os_notify ? t('autonomy.diagOsNotify') : t('autonomy.diagNoOsNotify')}
                  {' · '}
                  {diag.delivery.push_enabled
                    ? t('autonomy.diagPushCount', { n: diag.delivery.push_subscriptions })
                    : t('autonomy.diagPushOff')}
                </span>
                <div class="autonomy-diag-actions">
                  {lastReachSession && (
                    <button type="button" class="btn small ghost" onClick={() => navigate({ view: 'sessions', id: lastReachSession })}>
                      {t('autonomy.openPartnerChat')}
                    </button>
                  )}
                  {diag.delivery.push_enabled && (
                    pushEndpoint ? (
                      <button type="button" class="btn small" disabled={pushBusy} onClick={() => void disablePush()}>
                        {pushBusy ? t('autonomy.pushBusy') : t('autonomy.pushUnsubscribe')}
                      </button>
                    ) : (
                      <button type="button" class="btn small" disabled={pushBusy} onClick={() => void enablePush()}>
                        {pushBusy ? t('autonomy.pushBusy') : t('autonomy.pushSubscribe')}
                      </button>
                    )
                  )}
                </div>
              </div>
            </>
          ) : (
            <p class="dim">{t('inbox.statusUnknown')}</p>
          )}
        </div>

        {/* 4. Four human-friendly capability switches */}
        <div class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('autonomy.capsTitle')}</span>
          </div>
          <div class="autonomy-cap-grid">
            {CAPABILITY_ITEMS.map((item) => {
              const on = policy.capabilities[item.key]
              return (
                <button
                  key={item.key}
                  type="button"
                  role="switch"
                  aria-checked={on}
                  class={`autonomy-cap-card${on ? ' on' : ''}`}
                  disabled={saving}
                  onClick={() => handleCapabilityToggle(item.key)}
                >
                  <div class="autonomy-cap-head">
                    <span class="autonomy-cap-title">{t(`autonomy.cap.${item.key}.title`)}</span>
                    <span class={`autonomy-switch-pill${on ? ' on' : ''}`} aria-hidden="true">
                      <span class="autonomy-switch-knob" />
                    </span>
                  </div>
                  <span class="autonomy-cap-desc">{t(`autonomy.cap.${item.key}.desc`)}</span>
                </button>
              )
            })}
          </div>
        </div>

        {/* 5. Global Guardrails (set once, applied everywhere) */}
        <div class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('autonomy.guardrailsTitle')}</span>
          </div>
          <div class="autonomy-guardrails-body">
            {/* Active Hours */}
            <div class="autonomy-guardrail-row">
              <span class="autonomy-field-label">{t('autonomy.activeHours')}</span>
              <div class="autonomy-guardrail-controls">
                <div class="autonomy-pill-group">
                  {HOURS_PRESETS.map((p) => {
                    const active = (policy.active_hours || '') === p.value
                    return (
                      <button
                        key={p.value || 'all'}
                        type="button"
                        class={`autonomy-seg-btn${active ? ' active' : ''}`}
                        disabled={saving}
                        onClick={() => void applyPolicy({ ...policy, active_hours: p.value })}
                      >
                        {p.value === '' ? t('autonomy.hoursAllDay') : p.label}
                      </button>
                    )
                  })}
                </div>
                <input
                  type="text"
                  class={`input autonomy-hours-input autonomy-num${!customHoursValid ? ' invalid' : ''}`}
                  value={customHours}
                  placeholder="09:00-23:00"
                  aria-label={t('autonomy.activeHours')}
                  aria-invalid={!customHoursValid}
                  onInput={(e) => setCustomHours((e.target as HTMLInputElement).value)}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter' && customHoursValid) {
                      e.preventDefault()
                      const clean = customHours.trim()
                      if (clean !== (policy.active_hours || '')) {
                        void applyPolicy({ ...policy, active_hours: clean })
                      }
                    }
                  }}
                  onBlur={() => {
                    const clean = customHours.trim()
                    if (!customHoursValid) {
                      setCustomHours(policy.active_hours || '')
                      return
                    }
                    if (clean !== (policy.active_hours || '')) {
                      void applyPolicy({ ...policy, active_hours: clean })
                    }
                  }}
                />
              </div>
            </div>

            {/* Daily Budget */}
            <div class="autonomy-guardrail-row">
              <span class="autonomy-field-label">
                {t('autonomy.budgetTitle')}
              </span>
              <div class="autonomy-guardrail-controls">
                <div class="autonomy-pill-group">
                  {BUDGET_PRESETS.map((b) => {
                    const active = policy.daily_budget_tier === b.tier || Math.abs(policy.daily_budget - b.tokens) <= Math.max(8_000, b.tokens * 0.15)
                    return (
                      <button
                        key={b.tier}
                        type="button"
                        class={`autonomy-seg-btn${active ? ' active' : ''}`}
                        disabled={saving}
                        onClick={() => void applyPolicy({
                          ...policy,
                          daily_budget_tier: b.tier,
                          daily_budget: b.tokens,
                        })}
                      >
                        {t(b.key)}
                      </button>
                    )
                  })}
                </div>
                <label class="autonomy-budget-custom">
                  <input
                    type="number"
                    min={5}
                    max={10000}
                    step={10}
                    class="input autonomy-hours-input autonomy-num"
                    value={customBudgetK}
                    aria-label={t('autonomy.budgetCustomLabel')}
                    placeholder="200"
                    onInput={(e) => setCustomBudgetK((e.target as HTMLInputElement).value)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') {
                        e.preventDefault()
                        const k = Number(customBudgetK)
                        if (Number.isFinite(k) && k >= 5 && k <= 10000) {
                          void applyPolicy({ ...policy, daily_budget_tier: 'custom', daily_budget: Math.round(k) * 1000 })
                        } else {
                          toast(t('autonomy.budgetCustomInvalid'), 'error')
                          setCustomBudgetK(policy.daily_budget > 0 ? String(Math.round(policy.daily_budget / 1000)) : '')
                        }
                      }
                    }}
                    onBlur={() => {
                      const k = Number(customBudgetK)
                      if (!Number.isFinite(k) || k < 5 || k > 10000) {
                        if (customBudgetK.trim() !== '') toast(t('autonomy.budgetCustomInvalid'), 'error')
                        setCustomBudgetK(policy.daily_budget > 0 ? String(Math.round(policy.daily_budget / 1000)) : '')
                        return
                      }
                      if (Math.round(k) * 1000 !== policy.daily_budget) {
                        void applyPolicy({ ...policy, daily_budget_tier: 'custom', daily_budget: Math.round(k) * 1000 })
                      }
                    }}
                  />
                  <span class="dim">{t('autonomy.budgetUnit')}</span>
                </label>
              </div>
            </div>

            {/* Model Strategy */}
            <div class="autonomy-guardrail-row">
              <span class="autonomy-field-label">{t('autonomy.strategyTitle')}</span>
              <div class="autonomy-strategy-stack">
                <select
                  class="input autonomy-control autonomy-model-select"
                  value={policy.model_strategy || 'auto'}
                  disabled={saving}
                  onChange={(e) => void applyPolicy({
                    ...policy,
                    model_strategy: (e.target as HTMLSelectElement).value,
                  })}
                >
                  <option value="auto">
                    {t('autonomy.strategyAuto', { model: recommendedModel || t('autonomy.modelPrimary') })}
                  </option>
                  <option value="local_only" disabled={!localModel}>
                    {t('autonomy.strategyLocalOnly', { model: localModel || t('autonomy.strategyLocalNone') })}
                  </option>
                  {meta.models.map((m) => (
                    <option key={m} value={`custom:${m}`}>
                      {t('autonomy.strategyPinned', { model: m })}
                    </option>
                  ))}
                </select>
                {activePools.length > 0 && (
                  <p class="dim autonomy-pool-note">
                    <span>{t('autonomy.poolOverrideNote', { slots: activePools.map(([k]) => k).join(', ') })}</span>
                    {' '}
                    <button type="button" class="link-btn" onClick={() => navigate({ view: 'settings', tab: 'models' })}>
                      {t('autonomy.managePools')}
                    </button>
                  </p>
                )}
              </div>
            </div>
          </div>
        </div>

        {/* 5b. Capability Grants — manage execution permissions */}
        <div class="card memory-card autonomy-grants-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('autonomy.grantsTitle')}</span>
            <span class="autonomy-count-pill">{activeGrants.length}</span>
          </div>
          <div class="autonomy-grants-body">
            <p class="dim autonomy-grants-desc">{t('autonomy.grantsDesc')}</p>
            {activeGrants.length === 0 ? (
              <p class="dim autonomy-empty">{t('autonomy.grantsEmpty')}</p>
            ) : (
              <ul class="autonomy-grants-list">
                {activeGrants.map((g) => (
                  <li key={g.grant_id} class="autonomy-grant-row">
                    <div class="autonomy-grant-info">
                      <span class="autonomy-grant-class" title={g.action_class}>{actionLabel(g.action_class)}</span>
                      <span class="dim autonomy-grant-meta">
                        {g.expires_at > 0
                          ? t('autonomy.grantExpires', { date: new Date(g.expires_at * 1000).toLocaleDateString() })
                          : t('autonomy.grantNoExpiry')}
                        {g.scope_json && g.scope_json !== '{}' ? ` · ${g.scope_json}` : ''}
                      </span>
                    </div>
                    <button type="button" class="btn small" disabled={grantBusy} onClick={() => void revokeGrant(g.grant_id)}>
                      {t('autonomy.grantRevoke')}
                    </button>
                  </li>
                ))}
              </ul>
            )}
            {meta.action_classes.length > 0 && (
              <form class="autonomy-grant-form" onSubmit={(e) => void addGrant(e)}>
                <select
                  class="input autonomy-grant-select"
                  value={grantClass}
                  aria-label={t('autonomy.grantsTitle')}
                  onChange={(e) => setGrantClass((e.target as HTMLSelectElement).value)}
                >
                  {meta.action_classes.map((ac) => (
                    <option key={ac} value={ac}>{actionLabel(ac)}</option>
                  ))}
                </select>
                <select
                  class="input autonomy-grant-ttl"
                  value={grantTTL}
                  aria-label={t('autonomy.grantTTL')}
                  onChange={(e) => setGrantTTL(Number((e.target as HTMLSelectElement).value))}
                >
                  <option value={24}>{t('autonomy.grantTTL.24h')}</option>
                  <option value={168}>{t('autonomy.grantTTL.7d')}</option>
                  <option value={720}>{t('autonomy.grantTTL.30d')}</option>
                  <option value={0}>{t('autonomy.grantNoExpiry')}</option>
                </select>
                <input
                  type="text"
                  class="input autonomy-grant-scope mono"
                  value={grantScope}
                  placeholder="{}"
                  aria-label={t('autonomy.grantScope')}
                  onInput={(e) => setGrantScope((e.target as HTMLInputElement).value)}
                />
                <button type="submit" class="btn small primary" disabled={grantBusy || !grantClass}>
                  {t('autonomy.grantAdd')}
                </button>
              </form>
            )}
          </div>
        </div>

        {/* 5c. Protected relationships confirmation */}
        <div class="card memory-card autonomy-grants-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('autonomy.relationshipsTitle')}</span>
            <span class="autonomy-count-pill">{relationships.length}</span>
          </div>
          <div class="autonomy-grants-body">
            <p class="dim autonomy-grants-desc">{t('autonomy.relationshipsDesc')}</p>
            {relationships.length === 0 ? (
              <p class="dim autonomy-empty">{t('autonomy.relationshipsEmpty')}</p>
            ) : (
              <ul class="autonomy-grants-list">
                {relationships.map((rel) => (
                  <li key={rel.person_id} class="autonomy-grant-row">
                    <div class="autonomy-grant-info">
                      <span class="autonomy-grant-class">{rel.name || rel.person_id}</span>
                      <span class="dim autonomy-grant-meta">
                        {rel.relation} · {t(rel.status === 'confirmed' ? 'autonomy.relationshipsConfirmed' : 'autonomy.relationshipsProposed')}
                        {rel.note ? ` · ${rel.note}` : ''}
                      </span>
                    </div>
                    {rel.status !== 'confirmed' && (
                      <button type="button" class="btn small primary" disabled={relBusy} onClick={() => void confirmRelationship(rel.person_id)}>
                        {t('autonomy.relationshipsConfirm')}
                      </button>
                    )}
                  </li>
                ))}
              </ul>
            )}
            <form
              class="autonomy-grant-form"
              onSubmit={(e) => {
                e.preventDefault()
                void confirmRelationship(relInput)
              }}
            >
              <input
                type="text"
                class="input autonomy-grant-scope mono"
                value={relInput}
                placeholder={t('autonomy.relationshipsAddId')}
                aria-label={t('autonomy.relationshipsAddId')}
                onInput={(e) => setRelInput((e.target as HTMLInputElement).value)}
              />
              <button type="submit" class="btn small" disabled={relBusy || !relInput.trim()}>
                {t('autonomy.relationshipsAdd')}
              </button>
            </form>
          </div>
        </div>

        {/* 6. Quiet collapsed developer schedule details (read-only transparency) */}
        <details class="card memory-card autonomy-advanced">
          <summary class="memory-card-head autonomy-advanced-head">
            <span class="autonomy-advanced-title">
              <span class="autonomy-chevron" aria-hidden="true"><Icon name="chevron-right" size={13} /></span>
              <span class="memory-card-name">
                {t('autonomy.detailsTitle')}
              </span>
              <span class="autonomy-count-pill">{meta.slots.length}</span>
            </span>
          </summary>

          <div class="autonomy-advanced-body">
            {meta.slots.length === 0 ? (
              <p class="dim autonomy-empty">{t('autonomy.empty')}</p>
            ) : (
              <div class="autonomy-debug-list">
                {meta.slots.map((slot) => (
                  <div key={slot.purpose} class="autonomy-debug-row">
                    <div class="autonomy-debug-main">
                      <span class="autonomy-debug-purpose">{t(`autonomy.purpose.${slot.purpose}`)}</span>
                      <span class={`autonomy-level-badge level-${slot.effective_level || slot.level}`}>
                        {t(`autonomy.level.${slot.effective_level || slot.level}`)}
                      </span>
                    </div>
                    <div class="autonomy-debug-meta">
                      <span>{slot.model || t('autonomy.modelPrimary')}</span>
                      <span>·</span>
                      <span>{bucketLabel(slot.bucket)}</span>
                      <span>·</span>
                      <span class="autonomy-num">{slot.daily_limit_tokens.toLocaleString()} tok</span>
                      {slot.active_hours && (
                        <>
                          <span>·</span>
                          <span class="autonomy-num">{slot.active_hours}</span>
                        </>
                      )}
                      {slot.missing_grants && slot.missing_grants.length > 0 && (
                        <span class="autonomy-missing-grant">
                          {t('autonomy.missingGrantPill', { grants: slot.missing_grants.map(actionLabel).join(', ') })}
                        </span>
                      )}
                    </div>
                  </div>
                ))}
              </div>
            )}
          </div>
        </details>
      </div>
    </section>
  )
}
