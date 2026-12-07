// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type AssistantPulse } from '../api/client'
import { t } from '../i18n'

/**
 * AssistantPulseBar embeds v0.2.0 Assistant-First capabilities directly into
 * the primary conversation canvas (SessionsView): 0.5s instant capture,
 * speculative proactive cards with "Why?" evidence, today's dynamic schedule,
 * and a one-click global proactive pause toggle.
 */
export function AssistantPulseBar() {
  const [pulse, setPulse] = useState<AssistantPulse | null>(null)
  const [open, setOpen] = useState(false)
  const [capture, setCapture] = useState('')
  const [saving, setSaving] = useState(false)
  const [whyCardId, setWhyCardId] = useState<string | null>(null)
  const [feedback, setFeedback] = useState('')

  const refresh = async () => {
    try {
      const data = await api.assistantPulse()
      setPulse(data)
    } catch {
      // Non-fatal: older daemons or offline states keep the chat usable.
    }
  }

  useEffect(() => {
    void refresh()
  }, [])

  const submitCapture = async (e: Event) => {
    e.preventDefault()
    const trimmed = capture.trim()
    if (!trimmed || saving) return
    setSaving(true)
    setFeedback('')
    try {
      await api.assistantCapture(trimmed)
      setCapture('')
      setFeedback(t('assistant.captureSaved'))
      await refresh()
    } catch {
      setFeedback(t('assistant.captureBlocked'))
    } finally {
      setSaving(false)
    }
  }

  const togglePause = async () => {
    if (!pulse) return
    try {
      const next = !pulse.paused
      await api.assistantSetPaused(next)
      setPulse({ ...pulse, paused: next })
    } catch {
      // ignore transient error
    }
  }

  const resolveCard = async (cardId: string, action: 'accept' | 'dismiss') => {
    try {
      await api.assistantResolveCard(cardId, action)
      await refresh()
    } catch {
      // ignore transient error
    }
  }

  const pendingCount = pulse?.cards.length ?? 0

  return (
    <div
      class="assistant-pulse-bar"
      style={{
        borderBottom: '1px solid var(--line, rgba(128,128,128,0.18))',
        padding: '6px 14px',
        fontSize: '12px',
        background: 'var(--bg-subtle, rgba(128,128,128,0.04))',
      }}
    >
      <div style={{ display: 'flex', alignItems: 'center', gap: '8px', flexWrap: 'wrap' }}>
        <button
          type="button"
          class="btn-ghost"
          onClick={() => setOpen((v) => !v)}
          style={{ fontWeight: 600, fontSize: '12px', padding: '2px 6px' }}
        >
          {open ? '▾ ' : '▸ '}
          {t('assistant.pulseTitle')}
          {pendingCount > 0 ? ` (${pendingCount})` : ''}
        </button>

        <form onSubmit={submitCapture} style={{ display: 'flex', flex: '1 1 200px', gap: '6px', minWidth: '160px' }}>
          <input
            type="text"
            value={capture}
            onInput={(e) => setCapture((e.target as HTMLInputElement).value)}
            placeholder={t('assistant.capturePlaceholder')}
            style={{
              flex: 1,
              fontSize: '12px',
              padding: '3px 8px',
              borderRadius: '6px',
              border: '1px solid var(--line, rgba(128,128,128,0.25))',
              background: 'transparent',
              color: 'inherit',
            }}
          />
          <button type="submit" class="btn-ghost" disabled={saving || !capture.trim()} style={{ fontSize: '12px', padding: '2px 8px' }}>
            {t('assistant.captureAction')}
          </button>
        </form>

        <button
          type="button"
          class="btn-ghost"
          onClick={togglePause}
          style={{ fontSize: '12px', padding: '2px 8px', opacity: pulse?.paused ? 0.75 : 1 }}
        >
          {pulse?.paused ? t('assistant.resumeProactive') : t('assistant.pauseProactive')}
        </button>
      </div>

      {feedback && (
        <div style={{ marginTop: '4px', opacity: 0.8 }}>{feedback}</div>
      )}

      {open && pulse && (
        <div style={{ marginTop: '8px', display: 'grid', gap: '10px', gridTemplateColumns: 'repeat(auto-fit, minmax(220px, 1fr))' }}>
          <div>
            <div style={{ fontWeight: 600, marginBottom: '4px' }}>{t('assistant.cardsHeading')}</div>
            {pulse.cards.length === 0 ? (
              <div style={{ opacity: 0.65 }}>{t('assistant.cardsEmpty')}</div>
            ) : (
              pulse.cards.map((c) => (
                <div
                  key={c.card_id}
                  style={{
                    border: '1px solid var(--line, rgba(128,128,128,0.2))',
                    borderRadius: '6px',
                    padding: '6px 8px',
                    marginBottom: '6px',
                  }}
                >
                  <div style={{ fontWeight: 600 }}>{c.title}</div>
                  <div style={{ opacity: 0.85, marginTop: '2px' }}>{c.summary}</div>
                  <div style={{ display: 'flex', gap: '6px', marginTop: '6px' }}>
                    <button type="button" class="btn-ghost" onClick={() => resolveCard(c.card_id, 'accept')}>
                      {t('assistant.cardAccept')}
                    </button>
                    <button type="button" class="btn-ghost" onClick={() => resolveCard(c.card_id, 'dismiss')}>
                      {t('assistant.cardDismiss')}
                    </button>
                    <button
                      type="button"
                      class="btn-ghost"
                      onClick={() => setWhyCardId((id) => (id === c.card_id ? null : c.card_id))}
                    >
                      {t('assistant.cardWhy')}
                    </button>
                  </div>
                  {whyCardId === c.card_id && c.why_json && (
                    <pre style={{ marginTop: '4px', fontSize: '11px', whiteSpace: 'pre-wrap', opacity: 0.75 }}>{c.why_json}</pre>
                  )}
                </div>
              ))
            )}
          </div>

          <div>
            <div style={{ fontWeight: 600, marginBottom: '4px' }}>{t('assistant.scheduleHeading')}</div>
            {pulse.schedule.map((b, idx) => (
              <div key={`${b.start}-${idx}`} style={{ display: 'flex', gap: '8px', padding: '2px 0' }}>
                <span style={{ fontFamily: 'monospace', opacity: 0.75 }}>{b.start}-{b.end}</span>
                <span>{b.title}</span>
              </div>
            ))}
          </div>
        </div>
      )}
    </div>
  )
}
