// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useMemo, useRef, useState } from 'preact/hooks'
import { api, type AssistantCardPreviewFile, type ProactiveDiagnosticsResponse } from '../api/client'
import { busSubscribeChange, useLocaleRerender } from '../hooks'
import { t } from '../i18n'
import { navigate } from '../nav'
import { toast, toastError } from './toast'
import { openNotifications } from './notifications'
import { silenceReasonText } from './proactive-reasons'
import { createInboxActions, groupCards, parseWhy, type InboxCard } from './proactive-inbox'

/** 静默收件箱 — the fallback channel for cards the assistant produced while
 *  nobody was looking (a draft in the isolated area, or a queued task).
 *
 *  High-priority outreach lives in the partner conversation, the bell and the
 *  desktop notification; this page is the place low-priority cards wait and
 *  the place that answers "why is it quiet?" with the same gates the sweep
 *  applies. Each card can be previewed, edited, accepted or dismissed, and
 *  expands to why it exists. */
export function ProactiveInbox() {
  useLocaleRerender()
  const actions = useMemo(() => createInboxActions(api), [])
  const [cards, setCards] = useState<InboxCard[]>([])
  const [loading, setLoading] = useState(true)
  const [loadError, setLoadError] = useState('')
  const [paused, setPaused] = useState(false)
  const [pauseBusy, setPauseBusy] = useState(false)
  const [actionBusy, setActionBusy] = useState('')
  const [ratingBusy, setRatingBusy] = useState('')
  const [captureBusy, setCaptureBusy] = useState(false)
  const [correctBusy, setCorrectBusy] = useState(false)
  const [editBusy, setEditBusy] = useState(false)
  const [previewLoading, setPreviewLoading] = useState('')
  const [capture, setCapture] = useState('')
  const [correction, setCorrection] = useState('')
  const [preview, setPreview] = useState<{ cardId: string; files: AssistantCardPreviewFile[]; name: string; content: string; binary?: boolean } | null>(null)
  const [why, setWhy] = useState<string | null>(null)
  const [diag, setDiag] = useState<ProactiveDiagnosticsResponse | null>(null)
  const captureRef = useRef<HTMLInputElement>(null)
  const moreRef = useRef<HTMLDetailsElement>(null)
  const aliveRef = useRef(true)

  async function load() {
    try {
      const [pulse, diagnostics] = await Promise.all([
        api.assistantPulse(),
        api.assistantProactiveDiagnostics().catch(() => null),
      ])
      if (!aliveRef.current) return
      setLoadError('')
      setCards([...(pulse.cards ?? []), ...(pulse.resolved_cards ?? [])])
      setPaused(pulse.paused)
      setDiag(diagnostics)
    } catch (err) {
      if (aliveRef.current) {
        setLoadError(err instanceof Error ? err.message : String(err))
        toastError(err)
      }
    } finally {
      if (aliveRef.current) setLoading(false)
    }
  }

  useEffect(() => {
    aliveRef.current = true
    void load()
    let lastAsst: string | undefined
    const stop = busSubscribeChange((ev) => {
      if (ev.kinds.includes('reconnect')) {
        lastAsst = ev.assistantFP
        void load()
        return
      }
      if (lastAsst === undefined) {
        lastAsst = ev.assistantFP
        return
      }
      if (ev.assistantFP !== lastAsst) {
        lastAsst = ev.assistantFP
        void load()
      }
    })
    return () => {
      aliveRef.current = false
      stop()
    }
  }, [])

  const groups = groupCards(cards, Math.floor(Date.now() / 1000))

  async function run(what: () => Promise<unknown>, done?: () => void) {
    try {
      await what()
      if (aliveRef.current && done) done()
      await load()
    } catch (err) {
      if (aliveRef.current) toastError(err)
    }
  }

  async function openPreview(cardId: string) {
    if (previewLoading) return
    setPreviewLoading(cardId)
    try {
      const res = await api.assistantPreviewCard(cardId)
      if (!aliveRef.current) return
      const first = res.files.find((f) => !f.binary) ?? res.files[0]
      setPreview({ cardId, files: res.files, name: first?.name ?? '', content: first?.content ?? '', binary: !!first?.binary })
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setPreviewLoading('')
    }
  }

  const blocking = (diag?.diagnostics.reasons ?? []).filter((r) => r.blocking)

  return (
    <section class="memory-page">
      <header class="memory-head">
        <h1 class="memory-head-title">{t('inbox.title')}</h1>
        <p class="memory-head-meta">{t('inbox.subtitle')}</p>
        <button type="button" class="btn small ghost" onClick={() => navigate({ view: 'sessions', id: null })}>
          {t('inbox.backToChat')}
        </button>
      </header>

      <div class="memory-overview">
        <div class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('inbox.statusTitle')}</span>
            <div class="memory-card-tools">
              <label class="inbox-pause-toggle">
                <input
                  type="checkbox"
                  checked={paused}
                  disabled={pauseBusy}
                  onChange={(e) => {
                    const next = (e.target as HTMLInputElement).checked
                    setPauseBusy(true)
                    void run(() => actions.setPaused(next), () => setPaused(next)).finally(() => {
                      if (aliveRef.current) setPauseBusy(false)
                    })
                  }}
                />{' '}
                {paused ? t('inbox.paused') : t('inbox.pause')}
              </label>
            </div>
          </div>
          <div class="inbox-status-body">
          {diag ? (
            <>
              <p class={diag.diagnostics.can_speak ? 'inbox-status ready' : 'inbox-status'}>
                {diag.diagnostics.can_speak ? t('inbox.statusReady') : t('inbox.statusSilent')}
              </p>
              {blocking.length > 0 && (
                <ul class="inbox-reasons">
                  {blocking.map((reason, i) => (
                    <li key={`${reason.code}-${i}`}>{silenceReasonText(reason)}</li>
                  ))}
                </ul>
              )}
              <div class="inbox-quick">
                <button type="button" class="btn small" onClick={() => openNotifications('reminder')}>
                  {t('inbox.quickCalendar')}
                </button>
                <button
                  type="button"
                  class="btn small"
                  onClick={() => {
                    if (moreRef.current) moreRef.current.open = true
                    captureRef.current?.focus()
                  }}
                >
                  {t('inbox.quickCapture')}
                </button>
                <button type="button" class="btn small" onClick={() => navigate({ view: 'autonomy' })}>
                  {t('inbox.quickAutonomy')}
                </button>
              </div>
            </>
          ) : (
            <p class="dim">{t('inbox.statusUnknown')}</p>
          )}
          </div>
        </div>

        <div class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('inbox.pending', { n: groups.pending.length })}</span>
          </div>
          {loading ? (
            <p class="dim memory-empty">{t('common.loading')}</p>
          ) : loadError && cards.length === 0 ? (
            <div class="memory-empty" role="alert">
              <p class="gate-error">{loadError}</p>
              <button type="button" class="btn small" onClick={() => { setLoading(true); void load() }}>
                {t('common.retry')}
              </button>
            </div>
          ) : groups.pending.length === 0 ? (
            <p class="dim memory-empty">{t('inbox.empty')}</p>
          ) : (
            <ul class="memory-entries">
              {groups.pending.map((card) => {
                const whyFacts = why === card.card_id ? parseWhy(card.why_json) : []
                const busy = actionBusy === card.card_id
                return (
                <li key={card.card_id} class="memory-entry">
                  <div class="memory-entry-main">
                    <span class="memory-entry-text">{card.title}</span>
                    {card.summary && <p class="inbox-card-summary dim">{card.summary}</p>}
                    <div class="memory-org-meta">
                      <span class="memory-fact-category">{card.kind}</span>
                    </div>
                  </div>
                  <span class="memory-entry-actions">
                    {card.artifact_path && (
                      <button type="button" class="btn small" disabled={busy || previewLoading === card.card_id} onClick={() => void openPreview(card.card_id)}>
                        {previewLoading === card.card_id ? t('common.loading') : t('inbox.preview')}
                      </button>
                    )}
                    <button type="button" class="btn small" onClick={() => setWhy(why === card.card_id ? null : card.card_id)}>
                      {t('inbox.why')}
                    </button>
                    <button
                      type="button"
                      class="btn small ghost"
                      disabled={ratingBusy !== ''}
                      onClick={() => {
                        setRatingBusy(card.card_id)
                        void run(() => actions.rateIdea(card.card_id, true), () => {
                          toast(t('inbox.rated'), 'success')
                        }).finally(() => { if (aliveRef.current) setRatingBusy('') })
                      }}
                      title={t('inbox.rateValuable')}
                    >
                      {t('inbox.rateValuable')}
                    </button>
                    <button
                      type="button"
                      class="btn small ghost"
                      disabled={ratingBusy !== ''}
                      onClick={() => {
                        setRatingBusy(card.card_id)
                        void run(() => actions.rateIdea(card.card_id, false), () => {
                          toast(t('inbox.rated'), 'success')
                        }).finally(() => { if (aliveRef.current) setRatingBusy('') })
                      }}
                      title={t('inbox.rateNotValuable')}
                    >
                      {t('inbox.rateNotValuable')}
                    </button>
                    <button
                      type="button"
                      class="btn small primary"
                      disabled={busy || actionBusy !== ''}
                      onClick={() => {
                        setActionBusy(card.card_id)
                        void run(() => actions.accept(card.card_id), () => {
                          setPreview((cur) => (cur?.cardId === card.card_id ? null : cur))
                          toast(t('inbox.saved'), 'success')
                        }).finally(() => { if (aliveRef.current) setActionBusy('') })
                      }}
                    >
                      {t('inbox.accept')}
                    </button>
                    <button
                      type="button"
                      class="btn small ghost"
                      disabled={busy || actionBusy !== ''}
                      onClick={() => {
                        setActionBusy(card.card_id)
                        void run(() => actions.dismiss(card.card_id), () => {
                          setPreview((cur) => (cur?.cardId === card.card_id ? null : cur))
                          toast(t('inbox.saved'), 'success')
                        }).finally(() => { if (aliveRef.current) setActionBusy('') })
                      }}
                    >
                      {t('inbox.dismiss')}
                    </button>
                  </span>
                  {why === card.card_id && (
                    <dl class="inbox-why">
                      {whyFacts.length === 0 ? (
                        <dd class="dim">{t('inbox.whyEmpty')}</dd>
                      ) : (
                        whyFacts.map((fact) => (
                          <div key={fact.key} class="inbox-why-row">
                            <dt>{t(`inbox.whyKey.${fact.key}`, fact.key)}</dt>
                            <dd>{fact.value}</dd>
                          </div>
                        ))
                      )}
                    </dl>
                  )}
                </li>
              )})}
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
                    setPreview({ ...preview, name, content: file?.content ?? '', binary: !!file?.binary })
                  }}
                >
                  {preview.files.map((f) => <option key={f.name} value={f.name}>{f.name}</option>)}
                </select>
                <button
                  type="button"
                  class="btn small primary"
                  disabled={editBusy || preview.binary || preview.files.length === 0 || !preview.name}
                  onClick={() => {
                    setEditBusy(true)
                    void run(
                      () => actions.editDraft(preview.cardId, preview.name, preview.content),
                      () => { toast(t('inbox.saved'), 'success'); setPreview(null) },
                    ).finally(() => { if (aliveRef.current) setEditBusy(false) })
                  }}
                >
                  {editBusy ? t('memory.saving') : t('inbox.editSave')}
                </button>
                <button type="button" class="btn small ghost" onClick={() => setPreview(null)}>{t('common.close')}</button>
              </div>
            </div>
            <textarea
              class="memory-editor"
              rows={14}
              readOnly={preview.binary || preview.files.length === 0}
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

        <details ref={moreRef} class="panel-card inbox-more">
          <summary>{t('inbox.more')}</summary>
          <form
            class="memory-search-bar"
            onSubmit={(e) => {
              e.preventDefault()
              if (!capture.trim() || captureBusy) return
              setCaptureBusy(true)
              void run(() => actions.capture(capture), () => { setCapture(''); toast(t('inbox.saved'), 'success') })
                .finally(() => { if (aliveRef.current) setCaptureBusy(false) })
            }}
          >
            <input
              ref={captureRef}
              type="text"
              class="input"
              value={capture}
              disabled={captureBusy}
              placeholder={t('inbox.capturePlaceholder')}
              aria-label={t('inbox.capture')}
              onInput={(e) => setCapture((e.target as HTMLInputElement).value)}
            />
            <button
              type="submit"
              class="btn small primary"
              disabled={captureBusy || !capture.trim()}
            >
              {t('inbox.captureSend')}
            </button>
          </form>
          <form
            class="memory-search-bar"
            onSubmit={(e) => {
              e.preventDefault()
              if (!correction.trim() || correctBusy) return
              setCorrectBusy(true)
              void run(() => actions.correct(correction), () => { setCorrection(''); toast(t('inbox.saved'), 'success') })
                .finally(() => { if (aliveRef.current) setCorrectBusy(false) })
            }}
          >
            <input
              type="text"
              class="input"
              value={correction}
              disabled={correctBusy}
              placeholder={t('inbox.correctionPlaceholder')}
              aria-label={t('inbox.correction')}
              onInput={(e) => setCorrection((e.target as HTMLInputElement).value)}
            />
            <button
              type="submit"
              class="btn small"
              disabled={correctBusy || !correction.trim()}
            >
              {t('inbox.correctionSend')}
            </button>
          </form>
        </details>
      </div>
    </section>
  )
}
