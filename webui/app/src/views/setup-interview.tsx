// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import {
  api,
  type InterviewChange,
  type InterviewChangeKind,
  type InterviewTurn,
  type OnboardingContext,
  type OnboardingPatch,
  type OnboardingState,
} from '../api/client'
import { PandaMark } from '../brand/panda'
import { Icon } from '../components/icons'
import { toast } from '../components/toast'
import { agentLogo } from '../format/agent-logo'
import { agentInitial } from '../format/agent-role'
import { t } from '../i18n'
import { navigate } from '../nav'
import { onThemeChange, setTheme, theme, type Theme } from '../theme'
import { blueprintReadiness, mergeInterviewChanges } from '../utils/onboarding'
import { loadPartnerSession } from '../utils/partner-session'

const MEMORY_LABELS: Record<'user_name' | 'panda_name' | 'about' | 'preference' | 'routine' | 'interest', string> = {
  user_name: 'setup.userName',
  panda_name: 'setup.pandaName',
  about: 'setup.about',
  preference: 'setup.preference',
  routine: 'setup.routine',
  interest: 'setup.interest',
}

const MEMORY_ICONS: Record<'user_name' | 'panda_name' | 'about' | 'preference' | 'routine' | 'interest', 'user' | 'sparkles' | 'bot' | 'message' | 'clock' | 'star'> = {
  user_name: 'user',
  panda_name: 'sparkles',
  about: 'bot',
  preference: 'message',
  routine: 'clock',
  interest: 'star',
}

const APPROVAL_OPTIONS = ['always', 'on-request', 'never'] as const
const SANDBOX_OPTIONS = ['off', 'standard', 'strict'] as const
const THEME_OPTIONS = ['light', 'dark', 'auto'] as const
const AUTO_ENTER_SECONDS = 5
const QUICK_CONFIRM_RE = /^(?:好的|好|好呀|好哒|行|行吧|嗯|嗯嗯|可以|没问题|开始|开始吧|进入|结束|结束吧|就按这套开始|ok|okay|yes|yep|sure|done|start|go)$/i

type ChatMessage = {
  id: string
  role: 'user' | 'assistant'
  content: string
  reasoning?: string
  thinkingMs?: number
  streaming?: boolean
}

let msgSeq = 0
function nextId(prefix: string): string {
  msgSeq += 1
  return `${prefix}-${Date.now()}-${msgSeq}`
}

function isMemoryKind(kind: InterviewChangeKind): kind is keyof typeof MEMORY_LABELS {
  return kind in MEMORY_LABELS
}

async function applyMemoryOrProfile({ kind, value }: InterviewChange) {
  const text = value.trim()
  if (!text) return
  if (kind === 'panda_name') {
    const current = await api.nodeProfile()
    const result = await api.saveNodeProfile({ display_name: text, bio: current.profile.bio ?? '' })
    if (!result.ok || result.profile.display_name !== text) throw new Error('profile')
    return
  }
  const isName = kind === 'user_name'
  const category = kind === 'routine' || kind === 'about'
    ? 'about'
    : kind === 'interest'
      ? 'interest'
      : 'preferences'
  const result = await api.assistantCreateFact(
    isName ? t('setup.address', { name: text }) : text,
    category,
    { visibility: 'private', attr_key: isName ? 'user.preferred_name' : undefined },
  )
  if (!result.ok || !result.fact?.fact_id) throw new Error('memory')
}

export function SetupInterview({ state, onState }: {
  state: OnboardingState
  onState(next: OnboardingState): void
}) {
  const [envCtx, setEnvCtx] = useState<OnboardingContext | null>(null)
  const [messages, setMessages] = useState<ChatMessage[]>([])
  const [changes, setChanges] = useState<InterviewChange[]>([])
  const [quickReplies, setQuickReplies] = useState<string[]>([])
  const [flashKinds, setFlashKinds] = useState<Set<string>>(() => new Set())
  const [openReasoning, setOpenReasoning] = useState<Set<string>>(() => new Set())
  const [currentTheme, setCurrentTheme] = useState<Theme>(() => theme())
  const [draft, setDraft] = useState('')
  const [initializing, setInitializing] = useState(true)
  const [sending, setSending] = useState(false)
  const [aiDone, setAiDone] = useState(false)
  const [countdown, setCountdown] = useState<number | null>(null)
  const [saved, setSaved] = useState(0)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [finishing, setFinishing] = useState(false)

  const lock = useRef(false)
  const read = useRef<AbortController | null>(null)
  const threadEndRef = useRef<HTMLDivElement | null>(null)
  const inputRef = useRef<HTMLTextAreaElement | null>(null)
  const flashTimerRef = useRef<number | null>(null)
  const changesRef = useRef<InterviewChange[]>(changes)
  changesRef.current = changes

  const multiModel = (envCtx?.model_count ?? state.model_count ?? 1) > 1
  const tempoOptions = multiModel ? (['off', 'light', 'balanced'] as const) : (['off', 'light'] as const)
  const thinking = initializing || sending
  const memoryItems = changes.filter(c => isMemoryKind(c.kind))
  const readiness = blueprintReadiness(changes)

  useEffect(() => onThemeChange(() => setCurrentTheme(theme())), [])
  useEffect(() => () => {
    if (flashTimerRef.current !== null) window.clearTimeout(flashTimerRef.current)
  }, [])

  function flashUpdated(items: InterviewChange[]) {
    if (flashTimerRef.current !== null) window.clearTimeout(flashTimerRef.current)
    const keys = new Set(items.map(item => `${item.kind}:${item.value.trim()}`))
    setFlashKinds(keys)
    flashTimerRef.current = window.setTimeout(() => {
      flashTimerRef.current = null
      setFlashKinds(new Set())
    }, 1600)
  }

  function applyLivePatch(incoming: InterviewChange[]) {
    if (!incoming.length) return
    setChanges(prev => mergeInterviewChanges(prev, incoming))
    flashUpdated(incoming)
    const themeItem = incoming.find(item => item.kind === 'theme')
    if (themeItem && (themeItem.value === 'light' || themeItem.value === 'dark' || themeItem.value === 'auto')) {
      setTheme(themeItem.value)
    }
  }

  function runStreamTurn(
    history: InterviewTurn[],
    assistantId: string,
    isOpening: boolean,
    controller: AbortController,
    onFailure: () => void,
  ) {
    const startedAt = performance.now()
    let gotFirstDelta = false
    let gotDone = false
    let gotReasoning = false

    void api.onboardingInterviewStream(
      history,
      changesRef.current,
      {
        onReasoning(chunk) {
          if (controller.signal.aborted) return
          if (!gotReasoning) {
            gotReasoning = true
            setOpenReasoning(prev => new Set(prev).add(assistantId))
          }
          setMessages(prev => prev.map(m =>
            m.id === assistantId ? { ...m, reasoning: (m.reasoning ?? '') + chunk } : m,
          ))
        },
        onDelta(chunk) {
          if (controller.signal.aborted) return
          if (!gotFirstDelta) {
            gotFirstDelta = true
            const elapsed = Math.max(100, Math.round(performance.now() - startedAt))
            setOpenReasoning(prev => {
              const next = new Set(prev)
              next.delete(assistantId)
              return next
            })
            setMessages(prev => prev.map(m =>
              m.id === assistantId ? { ...m, content: m.content + chunk, thinkingMs: elapsed } : m,
            ))
            return
          }
          setMessages(prev => prev.map(m =>
            m.id === assistantId ? { ...m, content: m.content + chunk } : m,
          ))
        },
        onPatch(incoming) {
          if (controller.signal.aborted) return
          applyLivePatch(incoming)
        },
        onDone(result) {
          if (controller.signal.aborted) return
          gotDone = true
          const elapsed = Math.max(100, Math.round(performance.now() - startedAt))
          const cleanReply = result.reply?.trim() || (
            isOpening
              ? t('setup.fallbackGreeting')
              : result.done
                ? t('setup.readyClosing')
                : t('setup.nothing')
          )
          setMessages(prev => prev.map(m =>
            m.id === assistantId
              ? {
                  ...m,
                  content: cleanReply,
                  reasoning: result.reasoning || m.reasoning,
                  thinkingMs: m.thinkingMs ?? (result.reasoning || gotReasoning ? elapsed : undefined),
                  streaming: false,
                }
              : m,
          ))
          setQuickReplies(result.quick_replies ?? [])
          if (!isOpening && result.done) {
            setAiDone(true)
            setCountdown(AUTO_ENTER_SECONDS)
          }
        },
        onError() {
          if (controller.signal.aborted) return
          onFailure()
        },
      },
      controller.signal,
    ).catch(() => {
      if (!controller.signal.aborted && !gotDone) onFailure()
    }).finally(() => {
      if (read.current === controller) read.current = null
      if (!controller.signal.aborted) {
        if (!gotDone) {
          setMessages(prev => prev.map(m =>
            m.id === assistantId && m.streaming ? { ...m, streaming: false } : m,
          ))
        }
        if (isOpening) setInitializing(false)
        else setSending(false)
        window.setTimeout(() => inputRef.current?.focus(), 60)
      }
    })
  }

  // Real environment perception + live streaming AI opening turn.
  useEffect(() => {
    let alive = true
    api.onboardingContext()
      .then(ctx => { if (alive) setEnvCtx(ctx) })
      .catch(() => { /* optional enrichment */ })

    const controller = new AbortController()
    read.current = controller
    const openingId = nextId('assistant')
    setInitializing(true)
    setMessages([{ id: openingId, role: 'assistant', content: '', streaming: true }])
    runStreamTurn([], openingId, true, controller, () => {
      setMessages([{ id: openingId, role: 'assistant', content: t('setup.fallbackGreeting'), streaming: false }])
    })
    return () => {
      alive = false
      controller.abort()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  // Auto-enter countdown when AI calls complete_setup; cancelled on any interaction.
  useEffect(() => {
    if (countdown === null || busy || finishing || thinking) return
    if (countdown <= 0) {
      setCountdown(null)
      void proceed(true)
      return
    }
    const timer = window.setTimeout(() => {
      setCountdown(c => (c === null ? null : c - 1))
    }, 1000)
    return () => window.clearTimeout(timer)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [countdown, busy, finishing, thinking])

  function cancelCountdown() {
    setCountdown(null)
  }

  useEffect(() => {
    threadEndRef.current?.scrollIntoView?.({ behavior: 'smooth', block: 'end' })
  }, [messages, thinking, aiDone, quickReplies.length])

  function sendText(rawText: string) {
    const content = rawText.trim()
    if (!content || lock.current || read.current || initializing) return
    cancelCountdown()
    setQuickReplies([])
    if (aiDone && QUICK_CONFIRM_RE.test(content)) {
      setDraft('')
      void proceed(true)
      return
    }
    const userMsg: ChatMessage = { id: nextId('user'), role: 'user', content }
    const assistantId = nextId('assistant')
    const history: InterviewTurn[] = [
      ...messages.filter(m => m.content.trim()).map(m => ({ role: m.role, content: m.content })),
      { role: 'user', content },
    ]
    const controller = new AbortController()
    read.current = controller
    setError('')
    setDraft('')
    setAiDone(false)
    setSending(true)
    setMessages(prev => [
      ...prev,
      userMsg,
      { id: assistantId, role: 'assistant', content: '', streaming: true },
    ])
    runStreamTurn(history, assistantId, false, controller, () => {
      setMessages(prev => prev.filter(m => m.id !== userMsg.id && m.id !== assistantId))
      setDraft(content)
      setError(t('setup.readError'))
    })
  }

  async function enter(policyPatch: OnboardingPatch = {}) {
    setFinishing(true)
    const next = await api.postOnboarding({ ...policyPatch, onboarded: true })
    if (!next.onboarded) throw new Error('onboarding')
    onState(next)
    const hash = location.hash
    if (!hash || hash === '#/' || hash === '#') return
    const partner = await loadPartnerSession().catch(() => null)
    if (partner?.id && location.hash === hash) navigate({ view: 'sessions', id: partner.id }, true)
  }

  async function proceed(saveItems: boolean) {
    if (lock.current) return
    cancelCountdown()
    lock.current = true
    read.current?.abort()
    read.current = null
    setBusy(true)
    setError('')
    try {
      const policyPatch: OnboardingPatch = {}
      let memoryCount = 0
      const currentChanges = changesRef.current
      if (saveItems && currentChanges.length > 0) {
        const remaining: InterviewChange[] = []
        let failed = false
        for (const change of currentChanges) {
          if (failed) {
            remaining.push(change)
            continue
          }
          if (change.kind === 'approval_mode') {
            const v = change.value.trim()
            if (v === 'always' || v === 'on-request' || v === 'never') policyPatch.approval_mode = v
            continue
          }
          if (change.kind === 'sandbox_mode') {
            const v = change.value.trim()
            if (v === 'off' || v === 'standard' || v === 'strict') policyPatch.sandbox_mode = v
            continue
          }
          if (change.kind === 'autonomy_tempo') {
            const v = change.value.trim()
            if (v === 'off' || v === 'light' || v === 'balanced') policyPatch.autonomy_tempo = v
            continue
          }
          if (change.kind === 'theme') {
            const v = change.value.trim()
            if (v === 'light' || v === 'dark' || v === 'auto') setTheme(v)
            continue
          }
          try {
            await applyMemoryOrProfile(change)
            memoryCount += 1
            setSaved(n => n + 1)
          } catch {
            failed = true
            remaining.push(change)
          }
        }
        setChanges(remaining)
        if (failed) {
          setError(t('setup.saveError'))
          return
        }
        const policyCount = Object.keys(policyPatch).length
        if (memoryCount > 0) {
          if (currentChanges.some(c => isMemoryKind(c.kind) && c.kind !== 'panda_name')) {
            toast(t('memory.inlineAdded'), 'memory')
          } else {
            toast(t('setup.saved', { count: memoryCount }), 'success')
          }
        } else if (policyCount > 0) {
          toast(t('setup.saved', { count: policyCount }), 'success')
        }
      }
      try {
        await enter(saveItems ? policyPatch : {})
      } catch {
        setError(t('setup.enterError'))
      }
    } finally {
      lock.current = false
      setBusy(false)
    }
  }

  function setPolicyField(kind: 'approval_mode' | 'sandbox_mode' | 'autonomy_tempo', value: string) {
    cancelCountdown()
    setChanges(prev => mergeInterviewChanges(prev, [{ kind, value, origin: 'confirmed' }]))
  }

  function updateMemoryText(target: InterviewChange, value: string) {
    cancelCountdown()
    setChanges(prev => prev.map(item => item === target ? { ...item, value, origin: 'confirmed' } : item))
  }

  function removeItem(target: InterviewChange) {
    cancelCountdown()
    setChanges(prev => prev.filter(item => item !== target))
    setError('')
  }

  function toggleReasoning(id: string) {
    setOpenReasoning(prev => {
      const next = new Set(prev)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })
  }

  function fieldMeta(kind: 'approval_mode' | 'sandbox_mode' | 'autonomy_tempo') {
    return changes.find(c => c.kind === kind)
  }

  if (finishing) {
    return (
      <section class="setup-studio setup-finishing">
        <div class="setup-hello">
          <div class="setup-finishing-mark" aria-hidden="true">
            <PandaMark size={56} />
          </div>
          {error ? (
            <>
              <p class="gate-error" role="alert">{error}</p>
              <button class="btn primary setup-retry" disabled={busy} onClick={() => void proceed(false)}>
                {t('common.retry')}
              </button>
            </>
          ) : (
            <div class="setup-finishing-label" role="status">{t('setup.entering')}</div>
          )}
        </div>
      </section>
    )
  }

  const approvalMeta = fieldMeta('approval_mode')
  const approvalVal = (approvalMeta?.value ?? envCtx?.approval_mode ?? state.approval_mode) as 'always' | 'on-request' | 'never'
  const sandboxMeta = fieldMeta('sandbox_mode')
  const sandboxVal = (sandboxMeta?.value ?? envCtx?.sandbox_mode ?? state.sandbox_mode ?? 'off') as 'off' | 'standard' | 'strict'
  const tempoMeta = fieldMeta('autonomy_tempo')
  const rawTempoVal = tempoMeta?.value ?? envCtx?.autonomy_tempo ?? state.autonomy_tempo ?? 'light'
  const tempoVal = (!multiModel && rawTempoVal === 'balanced') ? 'light' : rawTempoVal
  const installedAgents = envCtx?.installed_agents ?? []
  const valid = memoryItems.every(c => c.value.trim())

  return (
    <section class="setup-studio">
      <div class="setup-dialogue-pane">
        <div class="setup-chat-head">
          <div class="setup-chat-brand">
            <span class={`setup-chat-orb${thinking ? ' is-active' : ''}`} aria-hidden="true">
              <PandaMark size={26} />
            </span>
            <div>
              <h2>{t('setup.step.chat')}</h2>
              <p>{t('setup.chatSub')}</p>
            </div>
          </div>
          <button
            type="button"
            class="btn ghost small setup-exit-link"
            disabled={busy}
            onClick={() => void proceed(false)}
          >
            {t('setup.exitNow')}
          </button>
        </div>

        <div class={`setup-env-bar${envCtx ? ' is-ready' : ''}`} aria-live="polite">
          <span class="setup-env-dot" aria-hidden="true" />
          {envCtx ? (
            <div class="setup-env-items">
              <span>{t('setup.env.device', { os: envCtx.os, arch: envCtx.arch })}</span>
              {envCtx.model_name && <span class="setup-env-sep">·</span>}
              {envCtx.model_name && <span>{envCtx.model_name}</span>}
              {installedAgents.length > 0 && <span class="setup-env-sep">·</span>}
              {installedAgents.length > 0 && (
                <span class="setup-env-highlight">{t('setup.env.agents', { n: installedAgents.length })}</span>
              )}
            </div>
          ) : (
            <span class="setup-env-scanning">{t('setup.env.scanning')}</span>
          )}
        </div>

        <div class="setup-thread" role="log" aria-live="polite">
          {messages.map(msg => {
            const isExpanded = openReasoning.has(msg.id)
            const hasReasoning = Boolean(msg.reasoning?.trim())
            const showWaiting = msg.role === 'assistant' && msg.streaming && !msg.content && !hasReasoning
            return (
              <div key={msg.id} class={`setup-msg-group is-${msg.role}`}>
                {msg.role === 'assistant' && hasReasoning && (
                  <div class="setup-reasoning">
                    <button
                      type="button"
                      class="setup-reasoning-toggle"
                      aria-expanded={isExpanded}
                      onClick={() => toggleReasoning(msg.id)}
                    >
                      <Icon name="sparkles" size={12} />
                      <span>
                        {msg.streaming && !msg.content
                          ? t('setup.reasoningLive')
                          : t('setup.reasoningDone', { sec: ((msg.thinkingMs ?? 800) / 1000).toFixed(1) })}
                      </span>
                      <Icon name="chevron-down" size={12} class={isExpanded ? 'is-open' : ''} />
                    </button>
                    {isExpanded && <div class="setup-reasoning-body">{msg.reasoning}</div>}
                  </div>
                )}

                {showWaiting ? (
                  <div class="setup-msg is-assistant is-thinking" role="status">
                    <span class="setup-msg-avatar is-spinning" aria-hidden="true">
                      <PandaMark size={22} />
                    </span>
                    <div class="setup-thinking-pill">
                      <span class="setup-wave" aria-hidden="true"><i /><i /><i /></span>
                      <span>{t(initializing ? 'setup.waking' : 'setup.thinking1')}</span>
                    </div>
                  </div>
                ) : (
                  (msg.content || msg.role === 'user') && (
                    <div class={`setup-msg is-${msg.role}`}>
                      {msg.role === 'assistant' && (
                        <span class={`setup-msg-avatar${msg.streaming ? ' is-spinning' : ''}`} aria-hidden="true">
                          <PandaMark size={22} />
                        </span>
                      )}
                      <div class="setup-msg-body">
                        {msg.content}
                        {msg.streaming && <span class="setup-stream-caret" aria-hidden="true" />}
                      </div>
                    </div>
                  )
                )}
              </div>
            )
          })}

          {aiDone && !thinking && (
            <div class="setup-complete-card" role="status" aria-live="polite">
              <div class="setup-complete-head">
                <span class="setup-complete-icon" aria-hidden="true"><Icon name="check" size={16} /></span>
                <div class="setup-complete-copy">
                  <strong>{t('setup.completeTitle')}</strong>
                  <span>{countdown !== null ? t('setup.autoEnterIn', { seconds: countdown }) : t('setup.readyHint')}</span>
                </div>
              </div>
              {countdown !== null && (
                <div class="setup-complete-progress" aria-hidden="true">
                  <i style={{ width: `${Math.max(0, Math.min(100, (countdown / AUTO_ENTER_SECONDS) * 100))}%` }} />
                </div>
              )}
              <div class="setup-complete-actions">
                <button
                  type="button"
                  class="btn primary small"
                  disabled={busy || !valid}
                  onClick={() => void proceed(true)}
                >
                  {t(changes.length > 0 ? 'setup.enterNowSave' : 'setup.enterNow')}
                  <Icon name="arrow-right" size={14} />
                </button>
                <button
                  type="button"
                  class="btn ghost small"
                  disabled={busy}
                  onClick={() => {
                    cancelCountdown()
                    inputRef.current?.focus()
                  }}
                >
                  {t('setup.keepChatting')}
                </button>
              </div>
            </div>
          )}

          <div ref={threadEndRef} />
        </div>

        {!thinking && quickReplies.length > 0 && (
          <div class="setup-quick-replies" role="group" aria-label={t('setup.quickReplies')}>
            {quickReplies.map(reply => (
              <button
                key={reply}
                type="button"
                class="setup-quick-chip"
                disabled={busy}
                onClick={() => sendText(reply)}
              >
                {reply}
              </button>
            ))}
          </div>
        )}

        {error && <div class="gate-error setup-chat-error" role="alert">{error}</div>}
        {error && saved > 0 && (
          <div class="setup-saved" role="status">✓ {t('setup.saved', { count: saved })}</div>
        )}

        <div class="setup-dock">
          <form
            class={`setup-compose${thinking ? ' is-busy' : ''}`}
            onSubmit={e => { e.preventDefault(); sendText(draft) }}
          >
            <textarea
              ref={inputRef}
              class="setup-chat-input"
              value={draft}
              maxLength={1000}
              rows={1}
              disabled={busy || initializing}
              aria-label={t('setup.inputLabel')}
              onInput={e => {
                cancelCountdown()
                setDraft(e.currentTarget.value)
              }}
              onKeyDown={e => {
                if (e.key === 'Enter' && !e.shiftKey && !e.isComposing && e.keyCode !== 229) {
                  e.preventDefault()
                  sendText(draft)
                }
              }}
            />
            <button
              class="btn primary setup-send-btn"
              type="submit"
              aria-label={t('setup.send')}
              title={t('setup.send')}
              disabled={busy || initializing || sending || !draft.trim()}
            >
              <Icon name="arrow-up" size={18} />
            </button>
          </form>
        </div>
      </div>

      <aside class="setup-blueprint-pane" aria-label={t('setup.bp.title')}>
        <header class="setup-bp-head">
          <div class="setup-bp-title-row">
            <h3>{t('setup.bp.title')}</h3>
            <span class={`setup-bp-pct${readiness.pct === 100 ? ' is-full' : ''}`}>{readiness.pct}%</span>
          </div>
          <p>{t('setup.bp.sub')}</p>
          <div class="setup-bp-meter" aria-hidden="true">
            <i style={{ width: `${Math.max(8, readiness.pct)}%` }} />
          </div>
        </header>

        <div class="setup-bp-scroll">
          <section class="setup-bp-section">
            <div class="setup-bp-sec-title">{t('setup.bp.identity')}</div>
            {memoryItems.length === 0 ? (
              <div class="setup-bp-empty">{t('setup.bp.waitingIdentity')}</div>
            ) : (
              <div class="setup-bp-list">
                {memoryItems.map((item, idx) => {
                  const flash = flashKinds.has(`${item.kind}:${item.value.trim()}`)
                  const kind = item.kind as keyof typeof MEMORY_LABELS
                  return (
                    <div class={`setup-bp-item${flash ? ' is-new' : ''}`} key={`${item.kind}-${idx}`}>
                      <div class="setup-bp-item-top">
                        <span class="setup-bp-item-label">
                          <Icon name={MEMORY_ICONS[kind]} size={13} />
                          <span>{t(MEMORY_LABELS[kind])}</span>
                        </span>
                        <span class={`setup-origin-badge is-${item.origin ?? 'confirmed'}`}>
                          {t(item.origin === 'inferred' ? 'setup.origin.inferred' : 'setup.origin.confirmed')}
                        </span>
                        <button
                          type="button"
                          class="setup-chip-remove"
                          disabled={busy}
                          aria-label={`${t('common.remove')} · ${t(MEMORY_LABELS[kind])}`}
                          onClick={() => removeItem(item)}
                        >
                          <Icon name="x" size={13} />
                        </button>
                      </div>
                      <input
                        class="setup-bp-input"
                        aria-label={t(MEMORY_LABELS[kind])}
                        value={item.value}
                        disabled={busy}
                        maxLength={item.kind.endsWith('_name') ? 48 : item.kind === 'interest' ? 80 : 160}
                        onInput={e => updateMemoryText(item, e.currentTarget.value)}
                      />
                      {item.reason && <small class="setup-bp-reason">{item.reason}</small>}
                    </div>
                  )
                })}
              </div>
            )}
          </section>

          <section class="setup-bp-section">
            <div class="setup-bp-sec-title">{t('setup.bp.policy')}</div>

            <div class={`setup-bp-policy-card${approvalMeta && flashKinds.has(`approval_mode:${approvalMeta.value}`) ? ' is-new' : ''}`}>
              <div class="setup-bp-item-top">
                <span class="setup-bp-item-label">
                  <Icon name="shield" size={13} />
                  <span>{t('setup.approvalMode')}</span>
                </span>
                {approvalMeta && (
                  <span class={`setup-origin-badge is-${approvalMeta.origin ?? 'confirmed'}`}>
                    {t(approvalMeta.origin === 'inferred' ? 'setup.origin.inferred' : 'setup.origin.confirmed')}
                  </span>
                )}
              </div>
              <div class="setup-bp-seg" role="radiogroup" aria-label={t('setup.approvalMode')}>
                {APPROVAL_OPTIONS.map(opt => (
                  <button
                    key={opt}
                    type="button"
                    role="radio"
                    aria-checked={approvalVal === opt}
                    class={`setup-seg-btn${approvalVal === opt ? ' is-on' : ''}`}
                    disabled={busy}
                    onClick={() => setPolicyField('approval_mode', opt)}
                  >
                    {t(`onboarding.approval.${opt}`)}
                  </button>
                ))}
              </div>
              {approvalMeta?.reason && <small class="setup-bp-reason">{approvalMeta.reason}</small>}
            </div>

            <div class={`setup-bp-policy-card${sandboxMeta && flashKinds.has(`sandbox_mode:${sandboxMeta.value}`) ? ' is-new' : ''}`}>
              <div class="setup-bp-item-top">
                <span class="setup-bp-item-label">
                  <Icon name="terminal" size={13} />
                  <span>{t('setup.sandboxMode')}</span>
                </span>
                {sandboxMeta && (
                  <span class={`setup-origin-badge is-${sandboxMeta.origin ?? 'confirmed'}`}>
                    {t(sandboxMeta.origin === 'inferred' ? 'setup.origin.inferred' : 'setup.origin.confirmed')}
                  </span>
                )}
              </div>
              <div class="setup-bp-seg" role="radiogroup" aria-label={t('setup.sandboxMode')}>
                {SANDBOX_OPTIONS.map(opt => (
                  <button
                    key={opt}
                    type="button"
                    role="radio"
                    aria-checked={sandboxVal === opt}
                    class={`setup-seg-btn${sandboxVal === opt ? ' is-on' : ''}`}
                    disabled={busy}
                    onClick={() => setPolicyField('sandbox_mode', opt)}
                  >
                    {t(`setup.sandbox.${opt}`)}
                  </button>
                ))}
              </div>
              {sandboxMeta?.reason && <small class="setup-bp-reason">{sandboxMeta.reason}</small>}
            </div>

            <div class={`setup-bp-policy-card${tempoMeta && flashKinds.has(`autonomy_tempo:${tempoMeta.value}`) ? ' is-new' : ''}`}>
              <div class="setup-bp-item-top">
                <span class="setup-bp-item-label">
                  <Icon name="activity" size={13} />
                  <span>{t('setup.autonomyTempo')}</span>
                </span>
                {tempoMeta && (
                  <span class={`setup-origin-badge is-${tempoMeta.origin ?? 'confirmed'}`}>
                    {t(tempoMeta.origin === 'inferred' ? 'setup.origin.inferred' : 'setup.origin.confirmed')}
                  </span>
                )}
              </div>
              <div class="setup-bp-seg" role="radiogroup" aria-label={t('setup.autonomyTempo')}>
                {tempoOptions.map(opt => (
                  <button
                    key={opt}
                    type="button"
                    role="radio"
                    aria-checked={tempoVal === opt}
                    class={`setup-seg-btn${tempoVal === opt ? ' is-on' : ''}`}
                    disabled={busy}
                    onClick={() => setPolicyField('autonomy_tempo', opt)}
                  >
                    {t(opt === 'off' ? 'partner.tempoOff' : opt === 'light' ? 'partner.tempoLight' : 'partner.tempoBalanced')}
                  </button>
                ))}
              </div>
              {tempoMeta?.reason && <small class="setup-bp-reason">{tempoMeta.reason}</small>}
            </div>
          </section>

          <section class="setup-bp-section">
            <div class="setup-bp-sec-title">{t('setup.bp.env')}</div>

            <div class="setup-bp-policy-card">
              <div class="setup-bp-item-top">
                <span class="setup-bp-item-label">
                  <Icon name="sun" size={13} />
                  <span>{t('setup.themeLabel')}</span>
                </span>
              </div>
              <div class="setup-bp-seg" role="radiogroup" aria-label={t('setup.themeLabel')}>
                {THEME_OPTIONS.map(opt => (
                  <button
                    key={opt}
                    type="button"
                    role="radio"
                    aria-checked={currentTheme === opt}
                    class={`setup-seg-btn${currentTheme === opt ? ' is-on' : ''}`}
                    disabled={busy}
                    onClick={() => {
                      cancelCountdown()
                      setTheme(opt)
                    }}
                  >
                    {t(`setup.theme.${opt}`)}
                  </button>
                ))}
              </div>
            </div>

            {installedAgents.length > 0 && (
              <div class="setup-agent-strip">
                {installedAgents.slice(0, 6).map(a => {
                  const logo = agentLogo(a.name)
                  return (
                    <span class="setup-agent-pill" key={a.name} title={a.display_name}>
                      <span class={`setup-agent-ico ${logo ? `plate-${logo.plate}` : 'fallback'}`} aria-hidden="true">
                        {logo ? <img src={`/agents/${logo.file}`} alt="" /> : agentInitial(a.display_name)}
                      </span>
                      <span>{a.display_name}</span>
                    </span>
                  )
                })}
                {installedAgents.length > 6 && (
                  <span class="setup-agent-more">+{installedAgents.length - 6}</span>
                )}
              </div>
            )}
          </section>
        </div>

        <footer class="setup-bp-foot">
          <button
            type="button"
            class="btn primary setup-bp-apply"
            disabled={busy || !valid}
            onClick={() => void proceed(true)}
          >
            {busy ? '…' : t('setup.bp.applyStart')}
            {!busy && <Icon name="arrow-right" size={15} />}
          </button>
          <button
            type="button"
            class="btn ghost small setup-bp-skip"
            disabled={busy}
            onClick={() => void proceed(false)}
          >
            {t('setup.discard')}
          </button>
        </footer>
      </aside>
    </section>
  )
}
