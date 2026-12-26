// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import { api, type InterviewChange, type InterviewFocus, type OnboardingState } from '../api/client'
import { PandaMark } from '../brand/panda'
import { Icon } from '../components/icons'
import { toast } from '../components/toast'
import { t } from '../i18n'
import { navigate } from '../nav'
import { loadPartnerSession } from '../utils/partner-session'
import { interviewFollowUp } from '../utils/onboarding'

const labels = {
  user_name: 'setup.userName',
  panda_name: 'setup.pandaName',
  preference: 'setup.preference',
  routine: 'setup.routine',
  interest: 'setup.interest',
}

async function applyChange({ kind, value }: InterviewChange) {
  const text = value.trim()
  if (kind === 'panda_name') {
    const current = await api.nodeProfile()
    const result = await api.saveNodeProfile({ display_name: text, bio: current.profile.bio ?? '' })
    if (!result.ok || result.profile.display_name !== text) throw new Error('profile')
    return
  }
  const name = kind === 'user_name'
  const result = await api.assistantCreateFact(
    name ? t('setup.address', { name: text }) : text,
    kind === 'routine' ? 'about' : kind === 'interest' ? 'interest' : 'preferences',
    { visibility: 'private', attr_key: name ? 'user.preferred_name' : undefined },
  )
  if (!result.ok || !result.fact?.fact_id) throw new Error('memory')
}

const prompts = {
  intro: ['setup.interviewTitle', 'setup.interviewPlaceholder'],
  routine: ['setup.routineTitle', 'setup.routineHint'],
  preference: ['setup.styleTitle', 'setup.styleHint'],
} as const

export function SetupInterview({ onState }: { onState(next: OnboardingState): void }) {
  const [focus, setFocus] = useState<InterviewFocus>('intro')
  const [followUp, setFollowUp] = useState<ReturnType<typeof interviewFollowUp>>(null)
  const [draft, setDraft] = useState('')
  const [message, setMessage] = useState('')
  const [sending, setSending] = useState(false)
  const [reply, setReply] = useState('')
  const [changes, setChanges] = useState<InterviewChange[]>([])
  const [saved, setSaved] = useState(0)
  const [name, setName] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [finishing, setFinishing] = useState(false)
  const lock = useRef(false)
  const read = useRef<AbortController | null>(null)
  const pending = changes.length > 0

  useEffect(() => () => read.current?.abort(), [])

  async function send() {
    const content = draft.trim()
    if (!content || message || lock.current || read.current) return
    const controller = new AbortController()
    read.current = controller
    setError('')
    setSending(true)
    try {
      const result = await api.onboardingInterview(content, focus, controller.signal)
      if (controller.signal.aborted) return
      setFollowUp(interviewFollowUp(focus, result.changes))
      setMessage(content)
      setReply(result.reply)
      setChanges(result.changes)
      setDraft('')
    } catch {
      if (!controller.signal.aborted) setError(t('setup.readError'))
    } finally {
      read.current = null
      setSending(false)
    }
  }

  async function enter() {
    setFinishing(true)
    const next = await api.postOnboarding({ onboarded: true })
    if (!next.onboarded) throw new Error('onboarding')
    onState(next)
    // The shell opens the partner on the root route. Avoid racing it, or
    // taking the user back if they navigated elsewhere while it loaded.
    const hash = location.hash
    if (!hash || hash === '#/' || hash === '#') return
    const partner = await loadPartnerSession().catch(() => null)
    if (partner?.id && location.hash === hash) navigate({ view: 'sessions', id: partner.id }, true)
  }

  async function proceed(action: 'skip' | 'confirm' | 'more') {
    const more = action === 'more'
    if (lock.current || (more && !followUp)) return
    lock.current = true
    read.current?.abort()
    setBusy(true)
    setError('')
    try {
      if (action !== 'skip' && pending) {
        // Retire each suggestion only after a durable write. Retry only the remainder.
        for (const change of changes) {
          await applyChange(change)
          if (change.kind === 'user_name') setName(change.value.trim())
          setChanges(previous => previous.slice(1))
          setSaved(n => n + 1)
        }
        if (changes.some(c => c.kind !== 'panda_name')) toast(t('memory.inlineAdded'), 'memory')
        else toast(t('setup.saved', { count: changes.length }), 'success')
      }
      if (more && followUp) {
        setFocus(followUp)
        setFollowUp(null)
        setMessage('')
        setReply('')
      } else {
        try { await enter() } catch { setError(t('setup.enterError')) }
      }
    } catch {
      setError(t('setup.saveError'))
    } finally {
      lock.current = false
      setBusy(false)
    }
  }

  // A failed final step must never reopen the interview or re-save facts.
  if (finishing) return <section class="setup-interview new-chat-pane">
    <div class="setup-hello">
      <PandaMark size={52} />
      {error ? <>
        <p role="alert">{error}</p>
        <button class="btn primary setup-retry" disabled={busy} onClick={() => void proceed('skip')}>
          {t('common.retry')}
        </button>
      </> : <div role="status">{t('common.loading')}</div>}
    </div>
  </section>

  const valid = changes.every(c => c.value.trim())
  const currentMessage = sending ? draft.trim() : message
  const [question, hint] = prompts[focus]
  const title = name ? t('setup.askByName', { name, question: t(question) }) : t(question)
  return <section class="setup-interview new-chat-pane">
    {!currentMessage && <div class="setup-hello">
      <PandaMark size={52} />
      <h1>{title}</h1>
    </div>}
    {error && saved > 0 && <div class="setup-saved" role="status">✓ {t('setup.saved', { count: saved })}</div>}
    {currentMessage && <>
      <div class="setup-bubble">{currentMessage}</div>
      <div class="setup-reply" role="status">
        <PandaMark size={28} />
        {sending ? t('sessions.thinking') : pending ? reply || t('setup.review') : t('setup.nothing')}
      </div>
    </>}
    {pending ? <>
      <div class="setup-proposals">
        {changes.map((item, i) => <div class="setup-proposal" key={item.kind + i}>
          <label for={'proposal-' + i}>{t(labels[item.kind])}</label>
          <input id={'proposal-' + i} value={item.value} disabled={busy}
            maxLength={item.kind.endsWith('_name') ? 48 : item.kind === 'interest' ? 80 : 160}
            onInput={e => {
              const value = e.currentTarget.value
              setChanges(old => old.map((c, n) => n === i ? { ...c, value } : c))
            }}/>
          <button type="button" disabled={busy} aria-label={t('common.remove') + ' · ' + t(labels[item.kind])}
            onClick={() => {
              setChanges(old => old.filter((_, n) => n !== i))
              if (changes.length === 1) { setFollowUp(null); setError('') }
            }}><Icon name="x" size={16}/></button>
        </div>)}
      </div>
      <small>
        {changes.some(c => c.kind !== 'panda_name') && t('setup.confirmSub')}{' '}
        {changes.some(c => c.kind === 'panda_name') && t('setup.deviceNameHint')}
      </small>
    </> : !currentMessage && <form class="setup-compose composer-box" onSubmit={e => { e.preventDefault(); void send() }}>
      <textarea class="composer-input" value={draft} maxLength={1000} rows={2} disabled={busy}
        aria-label={title} placeholder={t(hint)}
        onInput={e => setDraft(e.currentTarget.value)}
        onKeyDown={e => {
          if (e.key === 'Enter' && !e.shiftKey && !e.isComposing && e.keyCode !== 229) {
            e.preventDefault()
            void send()
          }
        }}/>
      <div class="composer-actions">
        <button class="btn primary" type="submit" aria-label={t('setup.send')}
          title={t('setup.send')} disabled={busy || !draft.trim()}>
          <Icon name="arrow-up" size={19}/>
        </button>
      </div>
    </form>}
    {error && <div class="gate-error" role="alert">{error}</div>}
    <div class="setup-decisions">
      {(pending || !message) && <button class="btn ghost small setup-leave" disabled={busy}
        onClick={() => void proceed('skip')}>
        {t(pending ? 'setup.discard' : sending || focus !== 'intro' ? 'setup.enter' : 'setup.later')}
      </button>}
      {followUp && <button class="btn small setup-more" disabled={busy || !valid}
        onClick={() => void proceed('more')}>
        {t(!pending ? 'setup.tryRoutine' : followUp === 'routine' ? 'setup.addRoutine' : 'setup.addStyle')}
      </button>}
      {message && <button class="btn primary setup-accept" disabled={busy || !valid}
        onClick={() => void proceed('confirm')}>
        {busy ? '…' : t(pending ? 'setup.confirmSave' : 'setup.enter')}
      </button>}
    </div>
  </section>
}
