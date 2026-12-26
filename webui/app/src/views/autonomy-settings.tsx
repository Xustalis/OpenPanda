// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import {
  api,
  type AssistantAutonomy,
  type AssistantProtectedRelationship,
  type AutonomyCapabilities,
  type AutonomyInterpretResponse,
  type AutonomyPolicy,
  type OutreachConfig,
  type ProactiveDiagnosticsResponse,
  type ProactiveSilenceReason,
} from '../api/client'
import { t } from '../i18n'
import { useLocaleRerender } from '../hooks'
import { navigate } from '../nav'
import { Icon } from '../components/icons'
import { toast, toastError } from '../components/toast'
import { silenceReasonText } from '../components/proactive-reasons'
import { type AutonomyTempo } from './settings/model-pool'
import {
  mergePendingGuardrails,
  normalizeAutonomyInterpretation,
  normalizeAutonomyPolicy,
  normalizeProactiveDiagnostics,
} from './autonomy-settings.ts'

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
  const [outreachBusy, setOutreachBusy] = useState(false)
  const aliveRef = useRef(true)
  const suppressBlurSaveRef = useRef(false)

  useLocaleRerender()

  async function reloadAll() {
    try {
      const res = await api.assistantAutonomy()
      if (!aliveRef.current) return
      const pol = normalizeAutonomyPolicy(res)
      setLoadError('')
      setMeta(res)
      setPolicy(pol)
      setCustomHours(pol.active_hours || '')
      setCustomBudgetK(pol.daily_budget > 0 ? String(Math.round(pol.daily_budget / 1000)) : '')
      setGrantClass((cur) => {
        const classes = res.action_classes ?? []
        return cur && classes.includes(cur) ? cur : classes[0] ?? ''
      })
    } catch (err) {
      if (!aliveRef.current) return
      setLoadError(err instanceof Error ? err.message : t('autonomy.loadError'))
      toastError(err)
    }
  }

  async function loadRelationships() {
    try {
      const res = await api.assistantProtectedRelationships()
      if (aliveRef.current) {
        setRelationships((res.relationships ?? []).filter((r) => r && r.status !== 'removed'))
      }
    } catch {
      /* additive panel */
    }
  }

  async function loadDiagnostics() {
    try {
      const res = await api.assistantProactiveDiagnostics()
      if (aliveRef.current) setDiag(normalizeProactiveDiagnostics(res))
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
        <button type="button" class="btn small" onClick={() => { setLoadError(''); void reloadAll(); void loadDiagnostics(); void loadRelationships() }}>
          {t('common.retry')}
        </button>
      </section>
    )
  }
  if (!meta || !policy) {
    return <section class="memory-page autonomy-page"><p class="dim">{t('common.loading')}</p></section>
  }

  const slots = meta.slots ?? []
  const actionClasses = meta.action_classes ?? []
  const modelNames = meta.models?.length
    ? meta.models
    : (meta.registered_models ?? []).map((m) => m.id || m.name || m.model).filter(Boolean)
  const registeredCount = Math.max(meta.registered_models?.length ?? 0, meta.models?.length ?? 0)
  const zeroModels = registeredCount === 0
  const simpleMode = meta.simple_mode ?? registeredCount <= 1
  const summaryLines = meta.summary ?? []
  const recommendedModel = meta.recommended_model || ''
  const localModel = meta.local_model || ''
  const customHoursValid = customHours.trim() === '' || /^([01]\d|2[0-3]):([0-5]\d)-([01]\d|2[0-3]):([0-5]\d)$/.test(customHours.trim())
  const diagData = diag?.diagnostics
  const diagDelivery = diag?.delivery
  const blockingReasons: ProactiveSilenceReason[] = [
    ...(diagData?.reasons ?? []).filter((r) => r?.blocking),
    ...((diag?.autonomy?.blockers ?? []).map((b) => ({ code: b.code, blocking: true, params: {} }))),
  ].filter((r, i, all) => all.findIndex((x) => x.code === r.code) === i)
  const activePools = Object.entries(meta.model_pools ?? {}).filter(([k, p]) => k !== 'embedding' && (p?.members?.length ?? 0) > 0)
  const activeGrants = meta.grants_detail ?? []
  const paused = meta.paused ?? diagData?.paused ?? false
  const previewChanges = preview?.changes ?? []
  const pinnedCustom = policy.model_strategy?.startsWith('custom:') ? policy.model_strategy.slice('custom:'.length) : ''
  const showPinnedCustom = pinnedCustom !== '' && !modelNames.includes(pinnedCustom)
  const actionLabel = (ac: string) => t(`autonomy.action.${ac}`, ac)
  const bucketLabel = (bucket: string) => t(`autonomy.bucket.${bucket}`, bucket)

  async function applyPolicy(
    next: AutonomyPolicy,
    opts: { toastSaved?: boolean; explicit?: Array<'hours' | 'budget'> } = {},
  ): Promise<boolean> {
    // A pointer moving focus to another control suppresses the custom input's
    // blur save so that control stays clickable. Fold still-pending valid
    // custom values into this save unless the action itself owns that field.
    const payload = mergePendingGuardrails(
      next,
      policy,
      { hours: customHours, hoursValid: customHoursValid, budgetK: customBudgetK },
      opts.explicit,
    )
    if (zeroModels && payload.tempo !== 'off') {
      toast(t('autonomy.zeroModelNotice'), 'info')
      return false
    }
    if (simpleMode && !zeroModels && payload.tempo !== 'off' && payload.tempo !== 'light') {
      toast(t('autonomy.singleModelOnlyLight'), 'info')
      return false
    }
    if (savingRef.current) return false
    savingRef.current = true
    setSaving(true)
    try {
      const res = await api.assistantSaveAutonomy({ policy: payload })
      if (!aliveRef.current) return false
      const resolved = normalizeAutonomyPolicy(res)
      setMeta(res)
      setPolicy(resolved)
      setCustomHours(resolved.active_hours || '')
      setCustomBudgetK(resolved.daily_budget > 0 ? String(Math.round(resolved.daily_budget / 1000)) : '')
      setGrantClass((cur) => {
        const classes = res.action_classes ?? []
        return cur && classes.includes(cur) ? cur : classes[0] ?? ''
      })
      setPreview(null)
      if (opts.toastSaved !== false) toast(t('autonomy.saved'), 'success')
      void loadDiagnostics()
      return true
    } catch (err) {
      if (aliveRef.current) {
        toastError(err)
        setCustomHours(policy?.active_hours || '')
        setCustomBudgetK(policy && policy.daily_budget > 0 ? String(Math.round(policy.daily_budget / 1000)) : '')
      }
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
      if (!aliveRef.current) return
      setPreview(normalizeAutonomyInterpretation(res))
    } catch (err) {
      toastError(err)
    } finally {
      setInterpreting(false)
    }
  }

  function handleTempoClick(nextTempo: AutonomyTempo) {
    if (!policy || saving || policy.tempo === nextTempo) return
    if (simpleMode && nextTempo !== 'off' && nextTempo !== 'light') {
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
      ? (simpleMode ? 'light' : 'balanced')
      : policy.tempo
    if (nextEnabled && !capabilityAllowed(key, nextTempo)) {
      toast(t(simpleMode ? (zeroModels ? 'autonomy.zeroModelNotice' : 'autonomy.singleModelOnlyLight') : 'autonomy.capLockedHint'), 'info')
      return
    }
    void applyPolicy({
      ...policy,
      tempo: nextTempo,
      capabilities: { ...policy.capabilities, [key]: nextEnabled },
    })
  }

  async function togglePause() {
    if (pauseBusy) return
    setPauseBusy(true)
    const nextPaused = !paused
    try {
      await api.assistantSetPaused(nextPaused)
      if (aliveRef.current) {
        setMeta((cur) => (cur ? { ...cur, paused: nextPaused } : cur))
        setDiag((cur) => (cur ? { ...cur, diagnostics: { ...cur.diagnostics, paused: nextPaused } } : cur))
      }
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
      // Re-apply the current policy so a code_fix slot synthesized as draft
      // before the grant existed can upgrade to execute now that it is granted.
      if (policy) {
        const resaved = await applyPolicy(policy, { toastSaved: false })
        if (!resaved && aliveRef.current) await reloadAll()
      } else if (aliveRef.current) {
        await reloadAll()
      }
      if (aliveRef.current) toast(t('autonomy.grantCreated'), 'success')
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
      if (!('serviceWorker' in navigator) || !('PushManager' in window) || typeof Notification === 'undefined') {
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

  async function saveOutreach(patch: Partial<OutreachConfig>) {
    if (!meta || outreachBusy) return
    const current: OutreachConfig = meta.outreach ?? {
      im_enabled: false,
      im_min_urgency: 'gentle',
      im_platforms: [],
      morning_briefing: true,
      evening_review: true,
      idle_check_in: true,
      quiet_start_hour: 23,
      quiet_end_hour: 7,
    }
    const next: OutreachConfig = { ...current, ...patch }
    setOutreachBusy(true)
    try {
      const res = await api.assistantSaveAutonomy({ outreach: next })
      if (!aliveRef.current) return
      setMeta(res)
      toast(t('autonomy.saved'), 'success')
      void loadDiagnostics()
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setOutreachBusy(false)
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

  function handlePointerDown(e: Event) {
    const target = e.target as HTMLElement | null
    if (!target?.closest('button, select, a, summary')) return
    // A pointer moving focus to an interactive control must let that control's
    // own action win instead of a blur-triggered save disabling it mid-click.
    suppressBlurSaveRef.current = true
    window.setTimeout(() => { suppressBlurSaveRef.current = false }, 0)
  }

  return (
    <section class="memory-page autonomy-page" onPointerDown={handlePointerDown}>
      <header class="memory-head">
        <p class="memory-head-meta">
          {t('autonomy.smartSubtitle')}
        </p>
      </header>

      <div class="memory-overview autonomy-stack">
        {(zeroModels || simpleMode) && (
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
                    disabled={saving || previewChanges.length === 0 || !preview?.policy}
                    onClick={() => {
                      if (!preview?.policy) return
                      void applyPolicy(preview.policy).then((ok) => {
                        if (ok) setNlInput('')
                      })
                    }}
                  >
                    {t('autonomy.previewApply')}
                  </button>
                </div>
              </div>
              {previewChanges.length > 0 ? (
                <ul class="autonomy-preview-changes">
                  {previewChanges.map((c, i) => <li key={i}>{c}</li>)}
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
                {paused ? t('assistant.resumeProactive') : t('inbox.pause')}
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
          {diagData ? (
            <>
              <p class={diagData.can_speak && !paused ? 'inbox-status ready' : 'inbox-status'}>
                {paused ? t('autonomy.reason.paused') : diagData.can_speak ? t('autonomy.diagReady') : t('autonomy.diagSilent')}
              </p>
              {diagDelivery?.runner_active === false && (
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
                  calendar: diagData.material.calendar_upcoming,
                  commitments: diagData.material.commitments_due,
                  ephemeral: diagData.material.ephemeral_due,
                  peer: diagData.material.peer_notes,
                  cards: diagData.material.pending_cards,
                  stage: t(`autonomy.stage.${diagData.relationship_stage}`, diagData.relationship_stage),
                })}
              </p>
              <div class="autonomy-diagnostics-delivery">
                <span class="dim">
                  {diagDelivery?.os_notify ? t('autonomy.diagOsNotify') : t('autonomy.diagNoOsNotify')}
                  {' · '}
                  {diagDelivery?.push_enabled
                    ? t('autonomy.diagPushCount', { n: diagDelivery.push_subscriptions ?? 0 })
                    : t('autonomy.diagPushOff')}
                </span>
                <div class="autonomy-diag-actions">
                  {lastReachSession && (
                    <button type="button" class="btn small ghost" onClick={() => navigate({ view: 'sessions', id: lastReachSession })}>
                      {t('autonomy.openPartnerChat')}
                    </button>
                  )}
                  {diagDelivery?.push_enabled && (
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
            {/* Execution mode: draft-only inbox vs queue directly */}
            <div class="autonomy-guardrail-row">
              <span class="autonomy-field-label">{t('autonomy.autoEnqueue')}</span>
              <div class="autonomy-pill-group">
                <button
                  type="button"
                  class={`autonomy-seg-btn${!policy.auto_enqueue ? ' active' : ''}`}
                  disabled={saving}
                  onClick={() => void applyPolicy({ ...policy, auto_enqueue: false })}
                >
                  {t('autonomy.autoEnqueueDraft')}
                </button>
                <button
                  type="button"
                  class={`autonomy-seg-btn${policy.auto_enqueue ? ' active' : ''}`}
                  disabled={saving}
                  onClick={() => void applyPolicy({ ...policy, auto_enqueue: true })}
                >
                  {t('autonomy.autoEnqueueQueue')}
                </button>
              </div>
              <span class="autonomy-cap-desc">{t('autonomy.autoEnqueueDesc')}</span>
            </div>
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
                        onClick={() => void applyPolicy({ ...policy, active_hours: p.value }, { explicit: ['hours'] })}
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
                        void applyPolicy({ ...policy, active_hours: clean }, { explicit: ['hours'] })
                      }
                    }
                  }}
                  onBlur={() => {
                    const clean = customHours.trim()
                    if (!customHoursValid) {
                      setCustomHours(policy.active_hours || '')
                      return
                    }
                    if (suppressBlurSaveRef.current) return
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
                    const active = Math.abs(policy.daily_budget - b.tokens) <= Math.max(8_000, b.tokens * 0.15)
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
                        }, { explicit: ['budget'] })}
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
                          void applyPolicy({ ...policy, daily_budget_tier: 'custom', daily_budget: Math.round(k) * 1000 }, { explicit: ['budget'] })
                        } else {
                          toast(t('autonomy.budgetCustomInvalid'), 'error')
                          setCustomBudgetK(policy.daily_budget > 0 ? String(Math.round(policy.daily_budget / 1000)) : '')
                        }
                      }
                    }}
                    onBlur={() => {
                      if (suppressBlurSaveRef.current) return
                      const k = Number(customBudgetK)
                      if (!Number.isFinite(k) || k < 5 || k > 10000) {
                        if (customBudgetK.trim() !== '') toast(t('autonomy.budgetCustomInvalid'), 'error')
                        setCustomBudgetK(policy.daily_budget > 0 ? String(Math.round(policy.daily_budget / 1000)) : '')
                        return
                      }
                      if (Math.round(k) * 1000 !== policy.daily_budget) {
                        void applyPolicy({ ...policy, daily_budget_tier: 'custom', daily_budget: Math.round(k) * 1000 }, { explicit: ['budget'] })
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
                  {showPinnedCustom && (
                    <option value={`custom:${pinnedCustom}`}>
                      {t('autonomy.strategyPinned', { model: pinnedCustom })}
                    </option>
                  )}
                  {modelNames.map((m) => (
                    <option key={m} value={`custom:${m}`}>
                      {t('autonomy.strategyPinned', { model: m })}
                    </option>
                  ))}
                </select>
                {activePools.length > 0 && (
                  <p class="dim autonomy-pool-note">
                    <span>{t('autonomy.poolOverrideNote', { slots: activePools.map(([k]) => t(`modelRoles.slot.${k}`, k)).join(', ') })}</span>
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
            {actionClasses.length > 0 && (
              <form class="autonomy-grant-form" onSubmit={(e) => void addGrant(e)}>
                <select
                  class="input autonomy-grant-select"
                  value={grantClass}
                  aria-label={t('autonomy.grantsTitle')}
                  onChange={(e) => setGrantClass((e.target as HTMLSelectElement).value)}
                >
                  {actionClasses.map((ac) => (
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
                <select
                  class="input autonomy-grant-scope"
                  value={grantScope === '{}' || grantScope === '' ? '{}' : '__custom__'}
                  aria-label={t('autonomy.grantScope')}
                  onChange={(e) => {
                    const v = (e.target as HTMLSelectElement).value
                    setGrantScope(v === '{}' ? '{}' : grantScope === '{}' || grantScope === '' ? '{"scope":""}' : grantScope)
                  }}
                >
                  <option value="{}">{t('autonomy.grantScopeAll')}</option>
                  <option value="__custom__">{t('autonomy.grantScopeCustom')}</option>
                </select>
                {grantScope !== '{}' && grantScope !== '' && (
                  <input
                    type="text"
                    class="input autonomy-grant-scope mono"
                    value={grantScope}
                    placeholder="{}"
                    aria-label={t('autonomy.grantScope')}
                    onInput={(e) => setGrantScope((e.target as HTMLInputElement).value)}
                  />
                )}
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

        {/* 5d. Proactive outreach preferences & multi-source status */}
        {meta?.outreach && (() => {
          const out = meta.outreach!
          const src = meta.sources
          const pairedPlatforms = src?.im_platforms ?? []
          return (
            <div class="card memory-card autonomy-grants-card">
              <div class="memory-card-head">
                <span class="memory-card-name">{t('autonomy.outreach.title')}</span>
                <span class="autonomy-count-pill">{t(out.im_enabled ? 'autonomy.outreach.imOn' : 'autonomy.outreach.imOff')}</span>
              </div>
              <div class="autonomy-grants-body">
                <p class="dim autonomy-grants-desc">{t('autonomy.outreach.desc')}</p>
                <div class="outreach-grid">
                  <label class="outreach-toggle">
                    <input
                      type="checkbox"
                      checked={out.morning_briefing}
                      disabled={outreachBusy}
                      onChange={(e) => void saveOutreach({ morning_briefing: (e.currentTarget as HTMLInputElement).checked })}
                    />
                    <span>
                      <strong>{t('autonomy.outreach.morning')}</strong>
                      <small>{t('autonomy.outreach.morningHint')}</small>
                    </span>
                  </label>
                  <label class="outreach-toggle">
                    <input
                      type="checkbox"
                      checked={out.evening_review}
                      disabled={outreachBusy}
                      onChange={(e) => void saveOutreach({ evening_review: (e.currentTarget as HTMLInputElement).checked })}
                    />
                    <span>
                      <strong>{t('autonomy.outreach.evening')}</strong>
                      <small>{t('autonomy.outreach.eveningHint')}</small>
                    </span>
                  </label>
                  <label class="outreach-toggle">
                    <input
                      type="checkbox"
                      checked={out.idle_check_in}
                      disabled={outreachBusy}
                      onChange={(e) => void saveOutreach({ idle_check_in: (e.currentTarget as HTMLInputElement).checked })}
                    />
                    <span>
                      <strong>{t('autonomy.outreach.checkin')}</strong>
                      <small>{t('autonomy.outreach.checkinHint')}</small>
                    </span>
                  </label>
                  <label class="outreach-toggle">
                    <input
                      type="checkbox"
                      checked={out.im_enabled}
                      disabled={outreachBusy}
                      onChange={(e) => void saveOutreach({ im_enabled: (e.currentTarget as HTMLInputElement).checked })}
                    />
                    <span>
                      <strong>{t('autonomy.outreach.imEnable')}</strong>
                      <small>{t('autonomy.outreach.imHint')}</small>
                    </span>
                  </label>
                </div>

                {out.im_enabled && (
                  <div class="outreach-row">
                    <span class="dim">{t('autonomy.outreach.imLevel')}</span>
                    <div class="outreach-seg">
                      {(['urgent', 'gentle', 'all'] as const).map((lvl) => (
                        <button
                          key={lvl}
                          type="button"
                          disabled={outreachBusy}
                          class={`btn small${out.im_min_urgency === lvl ? ' primary' : ''}`}
                          onClick={() => void saveOutreach({ im_min_urgency: lvl })}
                        >
                          {t(`autonomy.outreach.level.${lvl}`)}
                        </button>
                      ))}
                    </div>
                    {pairedPlatforms.length > 0 && (
                      <div class="outreach-platforms">
                        {pairedPlatforms.map((plat) => {
                          const selected = out.im_platforms.length === 0 || out.im_platforms.includes(plat)
                          return (
                            <button
                              key={plat}
                              type="button"
                              disabled={outreachBusy}
                              class={`btn small${selected ? ' primary' : ''}`}
                              onClick={() => {
                                const base = out.im_platforms.length === 0 ? [...pairedPlatforms] : [...out.im_platforms]
                                const next = base.includes(plat) ? base.filter((p) => p !== plat) : [...base, plat]
                                void saveOutreach({ im_platforms: next })
                              }}
                            >
                              {plat}
                            </button>
                          )
                        })}
                      </div>
                    )}
                  </div>
                )}

                <div class="outreach-row">
                  <span class="dim">{t('autonomy.outreach.quietHours')}</span>
                  <div class="outreach-hours">
                    <select
                      class="input"
                      aria-label={t('autonomy.outreach.quietStart')}
                      value={out.quiet_start_hour}
                      disabled={outreachBusy}
                      onChange={(e) => void saveOutreach({ quiet_start_hour: Number((e.currentTarget as HTMLSelectElement).value) })}
                    >
                      {Array.from({ length: 24 }, (_, h) => (
                        <option key={h} value={h}>{String(h).padStart(2, '0')}:00</option>
                      ))}
                    </select>
                    <span class="dim">–</span>
                    <select
                      class="input"
                      aria-label={t('autonomy.outreach.quietEnd')}
                      value={out.quiet_end_hour}
                      disabled={outreachBusy}
                      onChange={(e) => void saveOutreach({ quiet_end_hour: Number((e.currentTarget as HTMLSelectElement).value) })}
                    >
                      {Array.from({ length: 24 }, (_, h) => (
                        <option key={h} value={h}>{String(h).padStart(2, '0')}:00</option>
                      ))}
                    </select>
                  </div>
                </div>
              </div>
            </div>
          )
        })()}

        {meta?.sources && (
          <div class="card memory-card autonomy-grants-card">
            <div class="memory-card-head">
              <span class="memory-card-name">{t('autonomy.sources.title')}</span>
              <button type="button" class="btn small ghost" onClick={() => navigate({ view: 'settings', tab: 'system' })}>
                {t('autonomy.sources.privacyLink')}
              </button>
            </div>
            <div class="autonomy-grants-body">
              <p class="dim autonomy-grants-desc">{t('autonomy.sources.desc')}</p>
              <div class="outreach-sources-grid">
                <div class="outreach-src-item">
                  <span>{t('autonomy.sources.imap')}</span>
                  <strong>{meta.sources.imap_count}</strong>
                </div>
                <div class="outreach-src-item">
                  <span>{t('autonomy.sources.calendar')}</span>
                  <strong>{meta.sources.calendar_dir ? t('autonomy.sources.on') : '0'}</strong>
                </div>
                <div class="outreach-src-item">
                  <span>{t('autonomy.sources.web')}</span>
                  <strong>{meta.sources.watch_url_count}</strong>
                </div>
                <div class="outreach-src-item">
                  <span>{t('autonomy.sources.rss')}</span>
                  <strong>{meta.sources.rss_count}</strong>
                </div>
                <div class="outreach-src-item">
                  <span>{t('autonomy.sources.vault')}</span>
                  <strong>{meta.sources.vault_count}</strong>
                </div>
                <div class="outreach-src-item">
                  <span>{t('autonomy.sources.dirs')}</span>
                  <strong>{meta.sources.watch_dir_count}</strong>
                </div>
                <div class="outreach-src-item">
                  <span>{t('autonomy.sources.im')}</span>
                  <strong>{meta.sources.im_bindings}</strong>
                </div>
              </div>
            </div>
          </div>
        )}

        {/* 6. Quiet collapsed developer schedule details (read-only transparency) */}
        <details class="card memory-card autonomy-advanced">
          <summary class="memory-card-head autonomy-advanced-head">
            <span class="autonomy-advanced-title">
              <span class="autonomy-chevron" aria-hidden="true"><Icon name="chevron-right" size={13} /></span>
              <span class="memory-card-name">
                {t('autonomy.detailsTitle')}
              </span>
              <span class="autonomy-count-pill">{slots.length}</span>
            </span>
          </summary>

          <div class="autonomy-advanced-body">
            {slots.length === 0 ? (
              <p class="dim autonomy-empty">{t('autonomy.empty')}</p>
            ) : (
              <div class="autonomy-debug-list">
                {slots.map((slot) => (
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
                      <span class="autonomy-num">{(slot.daily_limit_tokens ?? 0).toLocaleString()} tok</span>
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
