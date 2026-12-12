// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useMemo, useState } from 'preact/hooks'
import { api, type AssistantBlindEvalSummary, type AssistantCardPreviewFile } from '../api/client'
import { t } from '../i18n'
import { toast, toastError } from './toast'
import { createInboxActions, groupCards, type InboxCard } from './proactive-inbox'

/** The inbox of the assistant's own cards, and the controls around them.
 *
 *  Cards are what the assistant produced while nobody was looking: a draft in
 *  the isolated area, or a task it queued. Each can be previewed, edited,
 *  accepted or dismissed, and says why it exists. The three controls above
 *  them bound the whole loop: a quick capture, the pause switch, and a
 *  one-line correction. Below them are the feedback surfaces: rating an idea,
 *  a blind evaluation, and writing back which candidate was chosen. */
export function ProactiveInbox() {
  const actions = useMemo(() => createInboxActions(api), [])
  const [cards, setCards] = useState<InboxCard[]>([])
  const [paused, setPaused] = useState(false)
  const [capture, setCapture] = useState('')
  const [correction, setCorrection] = useState('')
  const [preview, setPreview] = useState<{ cardId: string; files: AssistantCardPreviewFile[]; name: string; content: string } | null>(null)
  const [why, setWhy] = useState<string | null>(null)
  const [blind, setBlind] = useState<AssistantBlindEvalSummary | null>(null)
  const [blindTask, setBlindTask] = useState('')
  const [blindWinner, setBlindWinner] = useState<'engine' | 'direct' | 'tie'>('engine')
  const [blindNotes, setBlindNotes] = useState('')
  const [chosen, setChosen] = useState('')
  const [rejected, setRejected] = useState('')

  async function load() {
    try {
      const pulse = await api.assistantPulse()
      setCards(pulse.cards)
      setPaused(pulse.paused)
    } catch (err) {
      toastError(err)
    }
  }

  useEffect(() => {
    void load()
    void actions.blindSummary().then((res) => setBlind((res as { summary: AssistantBlindEvalSummary }).summary)).catch(() => {})
  }, [])

  const groups = groupCards(cards, Math.floor(Date.now() / 1000))

  async function run(what: () => Promise<unknown>, done?: () => void) {
    try {
      await what()
      if (done) done()
      await load()
    } catch (err) {
      toastError(err)
    }
  }

  function parseJSON(text: string): Record<string, unknown> | null {
    try {
      const value = JSON.parse(text)
      return value && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, unknown>) : null
    } catch {
      return null
    }
  }

  async function openPreview(cardId: string) {
    try {
      const res = await api.assistantPreviewCard(cardId)
      const first = res.files.find((f) => !f.binary) ?? res.files[0]
      setPreview({ cardId, files: res.files, name: first?.name ?? '', content: first?.content ?? '' })
    } catch (err) {
      toastError(err)
    }
  }

  return (
    <section class="memory-page">
      <header class="memory-head">
        <h1 class="memory-head-title">{t('inbox.title')}</h1>
        <p class="memory-head-meta">{t('inbox.subtitle')}</p>
      </header>
      <div class="memory-overview">
        <div class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('inbox.controls')}</span>
            <div class="memory-card-tools">
              <label class="memory-card-name">
                <input
                  type="checkbox"
                  checked={paused}
                  onChange={(e) => {
                    const next = (e.target as HTMLInputElement).checked
                    void run(() => actions.setPaused(next), () => setPaused(next))
                  }}
                />{' '}
                {paused ? t('inbox.paused') : t('inbox.pause')}
              </label>
              <button type="button" class="btn small" onClick={() => void run(() => api.assistantSensoryScan())}>
                {t('inbox.scan')}
              </button>
            </div>
          </div>
          <div class="memory-search-bar">
            <input
              type="text"
              value={capture}
              placeholder={t('inbox.capturePlaceholder')}
              aria-label={t('inbox.capture')}
              onInput={(e) => setCapture((e.target as HTMLInputElement).value)}
            />
            <button
              type="button"
              class="btn small primary"
              onClick={() => void run(() => actions.capture(capture), () => { setCapture(''); toast(t('inbox.saved'), 'success') })}
            >
              {t('inbox.captureSend')}
            </button>
          </div>
          <div class="memory-search-bar">
            <input
              type="text"
              value={correction}
              placeholder={t('inbox.correctionPlaceholder')}
              aria-label={t('inbox.correction')}
              onInput={(e) => setCorrection((e.target as HTMLInputElement).value)}
            />
            <button
              type="button"
              class="btn small"
              onClick={() => void run(() => actions.correct(correction), () => { setCorrection(''); toast(t('inbox.saved'), 'success') })}
            >
              {t('inbox.correctionSend')}
            </button>
          </div>
        </div>

        <div class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('inbox.pending', { n: groups.pending.length })}</span>
          </div>
          {groups.pending.length === 0 ? (
            <p class="dim memory-empty">{t('inbox.empty')}</p>
          ) : (
            <ul class="memory-entries">
              {groups.pending.map((card) => (
                <li key={card.card_id} class="memory-entry">
                  <div class="memory-entry-main">
                    <span class="memory-entry-text">{card.title}</span>
                    <div class="memory-org-meta">
                      <span class="memory-fact-category">{card.kind}</span>
                      <span class="memory-fact-category">{card.summary}</span>
                    </div>
                  </div>
                  <span class="memory-entry-actions">
                    <button type="button" class="btn small" onClick={() => void openPreview(card.card_id)}>
                      {t('inbox.preview')}
                    </button>
                    <button type="button" class="btn small" onClick={() => setWhy(why === card.card_id ? null : card.card_id)}>
                      {t('inbox.why')}
                    </button>
                    {card.kind === 'collider' && (
                      <>
                        <button type="button" class="btn small" onClick={() => void run(() => actions.rateIdea(card.card_id, true))}>
                          {t('inbox.rateValuable')}
                        </button>
                        <button type="button" class="btn small" onClick={() => void run(() => actions.rateIdea(card.card_id, false))}>
                          {t('inbox.rateNotValuable')}
                        </button>
                      </>
                    )}
                    <button type="button" class="btn small primary" onClick={() => void run(() => actions.accept(card.card_id), () => toast(t('inbox.saved'), 'success'))}>
                      {t('inbox.accept')}
                    </button>
                    <button type="button" class="btn small ghost" onClick={() => void run(() => actions.dismiss(card.card_id), () => toast(t('inbox.saved'), 'success'))}>
                      {t('inbox.dismiss')}
                    </button>
                  </span>
                  {why === card.card_id && <pre class="mono dim">{card.why_json || '{}'}</pre>}
                </li>
              ))}
            </ul>
          )}
        </div>

        {preview && (
          <div class="card memory-card">
            <div class="memory-card-head">
              <span class="memory-card-name mono">{preview.name}</span>
              <div class="memory-card-tools">
                <select
                  value={preview.name}
                  aria-label={t('inbox.preview')}
                  onChange={(e) => {
                    const name = (e.target as HTMLSelectElement).value
                    const file = preview.files.find((f) => f.name === name)
                    setPreview({ ...preview, name, content: file?.content ?? '' })
                  }}
                >
                  {preview.files.map((f) => <option key={f.name} value={f.name}>{f.name}</option>)}
                </select>
                <button
                  type="button"
                  class="btn small primary"
                  onClick={() => void run(
                    () => actions.editDraft(preview.cardId, preview.name, preview.content),
                    () => { toast(t('inbox.saved'), 'success'); setPreview(null) },
                  )}
                >
                  {t('inbox.editSave')}
                </button>
                <button type="button" class="btn small ghost" onClick={() => setPreview(null)}>{t('common.close')}</button>
              </div>
            </div>
            <textarea
              class="memory-editor"
              rows={14}
              value={preview.content}
              aria-label={t('inbox.edit')}
              onInput={(e) => setPreview({ ...preview, content: (e.target as HTMLTextAreaElement).value })}
            />
          </div>
        )}

        {groups.resolved.length > 0 && (
          <div class="card memory-card">
            <div class="memory-card-head">
              <span class="memory-card-name">{t('inbox.resolved', { n: groups.resolved.length })}</span>
            </div>
            <ul class="memory-entries">
              {groups.resolved.map((card) => (
                <li key={card.card_id} class="memory-entry">
                  <div class="memory-entry-main">
                    <span class="memory-entry-text">{card.title}</span>
                    <div class="memory-org-meta"><span class="memory-fact-category">{card.status}</span></div>
                  </div>
                </li>
              ))}
            </ul>
          </div>
        )}

        <div class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('inbox.blindTitle')}</span>
            {blind && (
              <span class="memory-card-count mono">
                {t('inbox.blindSummary', { total: blind.total_runs, rate: Math.round(blind.engine_win_rate * 100) })}
              </span>
            )}
          </div>
          <div class="memory-search-bar">
            <input
              type="text"
              value={blindTask}
              placeholder={t('inbox.blindTask')}
              aria-label={t('inbox.blindTask')}
              onInput={(e) => setBlindTask((e.target as HTMLInputElement).value)}
            />
            <select value={blindWinner} aria-label={t('inbox.blindWinner')} onChange={(e) => setBlindWinner((e.target as HTMLSelectElement).value as 'engine' | 'direct' | 'tie')}>
              <option value="engine">{t('inbox.blindWinner.engine')}</option>
              <option value="direct">{t('inbox.blindWinner.direct')}</option>
              <option value="tie">{t('inbox.blindWinner.tie')}</option>
            </select>
            <input
              type="text"
              value={blindNotes}
              placeholder={t('inbox.blindNotes')}
              aria-label={t('inbox.blindNotes')}
              onInput={(e) => setBlindNotes((e.target as HTMLInputElement).value)}
            />
            <button
              type="button"
              class="btn small"
              onClick={() => void run(
                () => actions.recordBlindEval(blindTask, blindWinner, blindNotes),
                () => { setBlindTask(''); setBlindNotes(''); toast(t('inbox.saved'), 'success') },
              )}
            >
              {t('inbox.blindRecord')}
            </button>
          </div>
        </div>

        <div class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('inbox.decisionTitle')}</span>
          </div>
          <textarea
            rows={4}
            value={chosen}
            placeholder={t('inbox.decisionChosen')}
            aria-label={t('inbox.decisionChosen')}
            onInput={(e) => setChosen((e.target as HTMLTextAreaElement).value)}
          />
          <textarea
            rows={4}
            value={rejected}
            placeholder={t('inbox.decisionRejected')}
            aria-label={t('inbox.decisionRejected')}
            onInput={(e) => setRejected((e.target as HTMLTextAreaElement).value)}
          />
          <button
            type="button"
            class="btn small"
            onClick={() => {
              const a = parseJSON(chosen)
              const b = parseJSON(rejected)
              if (!a || !b) {
                toast(t('inbox.decisionInvalid'), 'error')
                return
              }
              void run(() => actions.recordDecisionOutcome({ chosen: a, rejected: b }), () => {
                setChosen('')
                setRejected('')
                toast(t('inbox.saved'), 'success')
              })
            }}
          >
            {t('inbox.decisionRecord')}
          </button>
        </div>
      </div>
    </section>
  )
}
