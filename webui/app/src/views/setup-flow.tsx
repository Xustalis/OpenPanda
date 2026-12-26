// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type OnboardingPatch, type OnboardingState } from '../api/client'
import { useLocaleRerender } from '../hooks'
import { loadLocale, localeNames, locales, setLocale, t, type Locale } from '../i18n'
import { PandaMark, PandaWordmark } from '../brand/panda'
import { TermsContent } from '../components/terms'
import { Icon } from '../components/icons'
import { ModelStep } from './onboarding'
import { SetupInterview } from './setup-interview'

type Stage = 'language' | 'terms' | 'model' | 'interview'

const STAGES: Array<{ id: Stage; labelKey: string }> = [
  { id: 'language', labelKey: 'setup.step.welcome' },
  { id: 'terms', labelKey: 'onboarding.step.terms' },
  { id: 'model', labelKey: 'setup.step.model' },
  { id: 'interview', labelKey: 'setup.step.chat' },
]

function shouldShowSplash(initialStage: Stage): boolean {
  if (initialStage !== 'language') return false
  try {
    if (sessionStorage.getItem('openpanda.splashSeen')) return false
  } catch {
    return false
  }
  try {
    if (window.matchMedia?.('(prefers-reduced-motion: reduce)').matches) return false
  } catch {
    /* ignore */
  }
  return true
}

export function SetupFlow({ state, onState }: { state: OnboardingState; onState(result: OnboardingState): void }) {
  useLocaleRerender()
  const [stage, setStage] = useState<Stage>(() => {
    if (!state.locale || !state.terms_accepted || state.terms_version < state.terms_version_current) return 'language'
    return state.model_configured ? 'interview' : 'model'
  })
  const [splashing, setSplashing] = useState(() => shouldShowSplash(stage))
  const [splashExiting, setSplashExiting] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  useEffect(() => {
    if (!splashing) return
    try {
      sessionStorage.setItem('openpanda.splashSeen', '1')
      localStorage.removeItem('openpanda.welcomeSeen')
    } catch { /* private browsing */ }
    const exitTimer = window.setTimeout(() => setSplashExiting(true), 3050)
    const doneTimer = window.setTimeout(() => setSplashing(false), 3600)
    return () => {
      window.clearTimeout(exitTimer)
      window.clearTimeout(doneTimer)
    }
  }, [splashing])

  function dismissSplash() {
    if (!splashing || splashExiting) return
    setSplashExiting(true)
    window.setTimeout(() => setSplashing(false), 320)
  }

  useEffect(() => {
    if (!splashing) return
    const onKey = () => dismissSplash()
    window.addEventListener('keydown', onKey, { once: true })
    return () => window.removeEventListener('keydown', onKey)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [splashing, splashExiting])

  async function save(patch: OnboardingPatch) {
    setBusy(true); setError('')
    try {
      const result = await api.postOnboarding(patch)
      onState(result)
      return result
    }
    catch (e) { setError(e instanceof Error ? e.message : String(e)); return null }
    finally { setBusy(false) }
  }

  async function chooseLanguage(language: Locale) {
    setBusy(true); setError('')
    try {
      await loadLocale(language)
      await setLocale(language)
      const next = await api.postOnboarding({ locale: language })
      onState(next)
      if (!next.terms_accepted || next.terms_version < next.terms_version_current) setStage('terms')
      else setStage(next.model_configured ? 'interview' : 'model')
    }
    catch (e) { setError(e instanceof Error ? e.message : String(e)) }
    finally { setBusy(false) }
  }

  const stageIndex = STAGES.findIndex(s => s.id === stage)

  return (
    <main class={`setup-flow is-${stage}${splashing ? ' is-splashing' : ''}`}>
      <div class="setup-ambient" aria-hidden="true" />

      {splashing && (
        <button
          type="button"
          class={`setup-splash${splashExiting ? ' is-exiting' : ''}`}
          aria-label={t('setup.skipSplash')}
          onClick={dismissSplash}
        >
          <div class="setup-splash-aura" aria-hidden="true" />
          <div class="setup-splash-mark" aria-hidden="true">
            <div class="setup-meteors"><i /><i /><i /><i /></div>
            <span class="setup-splash-ring" />
            <PandaMark size={108} />
          </div>
          <div class="setup-splash-title">
            <span class="setup-name">Open<b>Panda</b></span>
            <span class="setup-splash-tag">{t('setup.splashTagline')}</span>
          </div>
          <span class="setup-splash-skip">{t('setup.skipSplash')}</span>
        </button>
      )}

      <header class="setup-topbar">
        <div class="setup-topbar-brand">
          <PandaWordmark size={24} />
        </div>
        <ol class="setup-stepper" aria-label={t('onboarding.title')}>
          {STAGES.map((item, idx) => {
            const status = idx < stageIndex ? 'done' : idx === stageIndex ? 'current' : 'upcoming'
            return (
              <li key={item.id} class={`setup-step is-${status}`} aria-current={status === 'current' ? 'step' : undefined}>
                <span class="setup-step-dot" aria-hidden="true">
                  {status === 'done' && <Icon name="check" size={11} />}
                </span>
                <span class="setup-step-label">{t(item.labelKey)}</span>
              </li>
            )
          })}
        </ol>
        <div class="setup-topbar-end">
          {stage === 'model' && (
            <button
              class="btn ghost small setup-topbar-skip"
              type="button"
              disabled={busy}
              onClick={() => void save({ onboarded: true })}
            >
              {t('setup.skip')}
            </button>
          )}
        </div>
      </header>

      <div class="setup-stage-wrap">
        <section class={`setup-panel is-${stage}`} key={stage}>
          {stage === 'language' && (
            <section class="setup-language">
              <div class="setup-hero-mark" aria-hidden="true">
                <span class="setup-hero-halo" />
                <PandaMark size={78} />
              </div>
              <div class="setup-name">Open<b>Panda</b></div>
              <h1>{t('setup.welcomeTitle')}</h1>
              <p class="setup-lead">{t('setup.welcomeLead')}</p>
              <div class="setup-lang-grid" role="group" aria-label={t('setup.welcomeTitle')}>
                {locales.map((l, idx) => (
                  <button
                    type="button"
                    key={l}
                    class="setup-lang-card"
                    style={{ '--stagger': `${idx * 45}ms` } as Record<string, string>}
                    disabled={busy}
                    onClick={() => chooseLanguage(l)}
                  >
                    <span class="setup-lang-star" aria-hidden="true">✦</span>
                    <span class="setup-lang-name" lang={l}>{localeNames[l]}</span>
                    <span class="setup-lang-arrow" aria-hidden="true"><Icon name="arrow-right" size={15} /></span>
                  </button>
                ))}
              </div>
            </section>
          )}

          {stage === 'terms' && (
            <section class="setup-card setup-terms">
              <div class="setup-card-head">
                <div class="setup-card-icon" aria-hidden="true"><Icon name="shield" size={20} /></div>
                <div>
                  <h1>{t('onboarding.termsTitle')}</h1>
                </div>
              </div>
              <TermsContent />
              <div class="setup-actions">
                <button
                  class="btn primary"
                  disabled={busy}
                  onClick={async () => {
                    const next = await save({ terms_accepted: true })
                    if (next?.terms_accepted && next.terms_version >= next.terms_version_current) {
                      setStage(next.model_configured ? 'interview' : 'model')
                    }
                  }}
                >
                  {t('onboarding.agree')}
                </button>
              </div>
            </section>
          )}

          {stage === 'model' && (
            <section class="setup-card setup-model">
              <ModelStep requireConnection onSaved={() => setStage('interview')} />
            </section>
          )}

          {stage === 'interview' && <SetupInterview state={state} onState={onState} />}

          {error && <p class="gate-error" role="alert">{error}</p>}
        </section>
      </div>
    </main>
  )
}
