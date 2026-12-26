// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type OnboardingPatch, type OnboardingState } from '../api/client'
import { useLocaleRerender } from '../hooks'
import { loadLocale, localeNames, locales, setLocale, t, type Locale } from '../i18n'
import { PandaMark, PandaWordmark } from '../brand/panda'
import { TermsContent } from '../components/terms'
import { ModelStep } from './onboarding'
import { SetupInterview } from './setup-interview'

type Stage = 'language' | 'terms' | 'model' | 'interview'

export function SetupFlow({ state, onState }: { state: OnboardingState; onState(result: OnboardingState): void }) {
  useLocaleRerender()
  const [stage, setStage] = useState<Stage>(() => {
    if (!state.locale || !state.terms_accepted || state.terms_version < state.terms_version_current) return 'language'
    return state.model_configured ? 'interview' : 'model'
  })
  const [animate] = useState(() => {
    try { return !localStorage.getItem('openpanda.welcomeSeen') } catch { return true }
  })
  useEffect(() => {
    if (stage === 'language') {
      try { localStorage.setItem('openpanda.welcomeSeen', '1') } catch { /* private browsing */ }
    }
  }, [stage])
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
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
  return <main class={`setup-flow is-${stage}${animate ? '' : ' visited'}`}>
    <section class="setup-panel">
      {stage === 'language' && <section class="setup-language">
        <div class="setup-logo" aria-hidden="true">
          {animate && <div class="setup-meteors"><i/><i/><i/></div>}
          <PandaMark size={96} />
        </div>
        <div class="setup-choices">
          <div class="setup-name">Open<b>Panda</b></div>
          <h1>{t('setup.welcomeTitle')}</h1>
          <div class="setup-language-stars">
            {locales.map(l => (
              <button type="button" key={l} class="setup-language-star"
                disabled={busy} onClick={() => chooseLanguage(l)}>
                <span aria-hidden="true">✦</span>
                <span lang={l}>{localeNames[l]}</span>
              </button>
            ))}
          </div>
        </div>
      </section>}
      {(stage === 'terms' || stage === 'model') && <PandaWordmark />}
      {stage === 'terms' && <section class="setup-terms">
        <h1>{t('onboarding.termsTitle')}</h1>
        <TermsContent/>
        <div class="setup-actions">
          <button class="btn primary" disabled={busy} onClick={async () => {
            const next = await save({ terms_accepted: true })
            if (next?.terms_accepted && next.terms_version >= next.terms_version_current) {
              setStage(next.model_configured ? 'interview' : 'model')
            }
          }}>{t('onboarding.agree')}</button>
        </div>
      </section>}
      {stage === 'model' && <>
        <section class="setup-model">
          <ModelStep requireConnection onSaved={() => setStage('interview')}/>
        </section>
        <button class="btn ghost small setup-skip" disabled={busy}
          onClick={() => void save({ onboarded: true })}>{t('setup.skip')}</button>
      </>}
      {stage === 'interview' && <SetupInterview onState={onState} />}
      {error && <p class="gate-error" role="alert">{error}</p>}
    </section>
  </main>
}
