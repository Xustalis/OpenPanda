// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useMemo, useRef, useState } from 'preact/hooks'
import {
  api,
  type AssistantCardPreviewFile,
  type AssistantIntent,
  type ColliderProposal,
  type ProactiveDiagnosticsResponse,
  type SubPlanProposal,
} from '../api/client'
import { useAssistantChange, useLocaleRerender } from '../hooks'
import { t } from '../i18n'
import { navigate, type InboxTab } from '../nav'
import { CommitmentLedgerView } from '../views/commitments.tsx'
import { Exploration } from './exploration'
import { Icon } from './icons'
import { toast, toastError } from './toast'
import { openNotifications } from './notifications'
import { silenceReasonText } from './proactive-reasons'
import { createInboxActions, groupCards, inboxSilenceReasons, parseWhy, type InboxCard } from './proactive-inbox'

/** Work and exploration share the same user-controlled autonomy policy. */
export function ProactiveInbox(props: { tab?: InboxTab }) {
  useLocaleRerender()
  const activeTab = props.tab ?? 'cards'
  const [delivered, setDelivered] = useState('')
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
  const [intents, setIntents] = useState<AssistantIntent[]>([])
  const [colliderProps, setColliderProps] = useState<ColliderProposal[]>([])
  const [subplans, setSubplans] = useState<SubPlanProposal[]>([])
  const [newIntentTitle, setNewIntentTitle] = useState('')
  const [intentBusy, setIntentBusy] = useState(false)
  const [proposalBusy, setProposalBusy] = useState('')
  const previewRef = useRef<HTMLDivElement>(null)
  const captureRef = useRef<HTMLInputElement>(null)
  const aliveRef = useRef(true)
  const reqSeq = useRef(0)

  async function load() {
    const seq = ++reqSeq.current
    try {
      const [pulse, diagnostics] = await Promise.all([
        api.assistantPulse(),
        api.assistantProactiveDiagnostics().catch(() => null),
      ])
      if (!aliveRef.current || seq !== reqSeq.current) return
      setLoadError('')
      setCards([...(pulse.cards ?? []), ...(pulse.resolved_cards ?? [])])
      setPaused(pulse.paused)
      setDiag(diagnostics)
      setIntents(pulse.intents ?? [])
      setColliderProps(pulse.collider_proposals ?? [])
      setSubplans(pulse.subplans ?? [])
    } catch (err) {
      if (aliveRef.current && seq === reqSeq.current) {
        setDiag(null)
        setLoadError(err instanceof Error ? err.message : String(err))
        toastError(err)
      }
    } finally {
      if (aliveRef.current && seq === reqSeq.current) setLoading(false)
    }
  }

  useEffect(() => {
    aliveRef.current = true
    void load()
    const refresh = () => { if (!document.hidden) void load() }
    document.addEventListener('visibilitychange', refresh)
    return () => {
      document.removeEventListener('visibilitychange', refresh)
      aliveRef.current = false
    }
  }, [])

  useAssistantChange(() => {
    void load()
  })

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

  useEffect(() => {
    if (preview?.cardId) previewRef.current?.scrollIntoView({ block: 'nearest' })
  }, [preview?.cardId])

  const blocking = inboxSilenceReasons(diag)

  return (
    <section class="memory-page inbox-page">
      <header class="memory-head">
        <Icon name="target" size={16} class="memory-head-icon" />
        <h1 class="memory-head-title">{t('inbox.title')}</h1>
        <p class="memory-head-meta">{t('inbox.subtitle')}</p>
        <div class="memory-head-tools">
          <button type="button" class="btn small ghost" onClick={() => void load()} title={t('common.refresh')} aria-label={t('common.refresh')}>
            <Icon name="refresh" size={14} />
          </button>
          <button type="button" class="btn small" onClick={() => navigate({ view: 'autonomy' })}>
            {t('inbox.quickAutonomy')}
          </button>
          <button type="button" class="btn small ghost inbox-back-btn" onClick={() => navigate({ view: 'sessions', id: null })}>
            <Icon name="arrow-left" size={14} />
            {t('inbox.backToChat')}
          </button>
        </div>
      </header>

      <div class="segmented inbox-tabs" role="tablist" aria-label={t('inbox.title')}>
        <button
          id="inbox-tab-cards"
          type="button"
          role="tab"
          aria-selected={activeTab === 'cards'}
          aria-controls="inbox-panel"
          class={`seg${activeTab === 'cards' ? ' on' : ''}`}
          onClick={() => navigate({ view: 'inbox', tab: 'cards' }, true)}
        >
          <Icon name="sparkles" size={14} />
          {t('inbox.tabCards')}
        </button>
        <button
          id="inbox-tab-exploration"
          type="button"
          role="tab"
          aria-selected={activeTab === 'exploration'}
          aria-controls="inbox-panel"
          class={`seg${activeTab === 'exploration' ? ' on' : ''}`}
          onClick={() => navigate({ view: 'inbox', tab: 'exploration' }, true)}
        >
          <Icon name="orbit" size={14} />
          {t('inbox.explore')}
        </button>
        <button
          id="inbox-tab-commitments"
          type="button"
          role="tab"
          aria-selected={activeTab === 'commitments'}
          aria-controls="inbox-panel"
          class={`seg${activeTab === 'commitments' ? ' on' : ''}`}
          onClick={() => navigate({ view: 'inbox', tab: 'commitments' }, true)}
        >
          <Icon name="list-checks" size={14} />
          {t('nav.commitments')}
        </button>
        <button
          id="inbox-tab-proposals"
          type="button"
          role="tab"
          aria-selected={activeTab === 'proposals'}
          aria-controls="inbox-panel"
          class={`seg${activeTab === 'proposals' ? ' on' : ''}`}
          onClick={() => navigate({ view: 'inbox', tab: 'proposals' }, true)}
        >
          <Icon name="orbit" size={14} />
          {t('inbox.tabProposals')}
        </button>
      </div>

      <div
        id="inbox-panel"
        class="inbox-panel"
        key={activeTab}
        role="tabpanel"
        aria-labelledby={`inbox-tab-${activeTab}`}
      >
      {activeTab === 'exploration' ? (
        loading ? <p class="dim">{t('common.loading')}</p> : <Exploration diag={diag} />
      ) : activeTab === 'commitments' ? (
        <CommitmentLedgerView />
      ) : activeTab === 'proposals' ? (
        <div class="memory-overview">
          <div class="card memory-card">
            <div class="memory-card-head">
              <span class="memory-card-name">{t('inbox.intentsTitle', { n: intents.length })}</span>
            </div>
            <form
              class="memory-search-bar"
              onSubmit={(e) => {
                e.preventDefault()
                const title = newIntentTitle.trim()
                if (!title || intentBusy) return
                setIntentBusy(true)
                void run(
                  () => api.assistantCreateIntent({ title, kind: 'concern', horizon: 'month' }),
                  () => { setNewIntentTitle(''); toast(t('inbox.saved'), 'success') },
                ).finally(() => { if (aliveRef.current) setIntentBusy(false) })
              }}
            >
              <input
                type="text"
                class="input"
                value={newIntentTitle}
                disabled={intentBusy}
                placeholder={t('inbox.intentPlaceholder')}
                onInput={(e) => setNewIntentTitle((e.target as HTMLInputElement).value)}
              />
              <button type="submit" class="btn small primary" disabled={intentBusy || !newIntentTitle.trim()}>
                {t('inbox.intentCreate')}
              </button>
            </form>
            {intents.length === 0 ? (
              <p class="dim memory-empty">{t('inbox.intentsEmpty')}</p>
            ) : (
              <ul class="memory-entries">
                {intents.map((it) => (
                  <li key={it.id} class="memory-entry">
                    <div class="memory-entry-main">
                      <span class="memory-entry-text">{it.title}</span>
                      <div class="memory-org-meta">
                        <span class="memory-fact-category">{t(`inbox.intentKind.${it.kind}`, it.kind)}</span>
                        <span class="memory-fact-category">{t(`inbox.intentStatus.${it.status}`, it.status)}</span>
                      </div>
                    </div>
                    <span class="memory-entry-actions">
                      {it.kind === 'concern' && (
                        <button
                          type="button"
                          class="btn small"
                          disabled={proposalBusy !== ''}
                          onClick={() => {
                            setProposalBusy(it.id)
                            void run(() => api.assistantUpdateIntent(it.id, { action: 'promote' }), () => toast(t('inbox.saved'), 'success'))
                              .finally(() => { if (aliveRef.current) setProposalBusy('') })
                          }}
                        >
                          {t('inbox.intentPromote')}
                        </button>
                      )}
                      {it.status !== 'archived' && (
                        <button
                          type="button"
                          class="btn small ghost"
                          disabled={proposalBusy !== ''}
                          onClick={() => {
                            setProposalBusy(it.id)
                            void run(() => api.assistantUpdateIntent(it.id, { action: 'archive' }), () => toast(t('inbox.saved'), 'success'))
                              .finally(() => { if (aliveRef.current) setProposalBusy('') })
                          }}
                        >
                          {t('inbox.intentArchive')}
                        </button>
                      )}
                    </span>
                  </li>
                ))}
              </ul>
            )}
          </div>

          <div class="card memory-card">
            <div class="memory-card-head">
              <span class="memory-card-name">{t('inbox.colliderTitle', { n: colliderProps.length })}</span>
            </div>
            {colliderProps.length === 0 ? (
              <p class="dim memory-empty">{t('inbox.colliderEmpty')}</p>
            ) : (
              <ul class="memory-entries">
                {colliderProps.map((cp) => (
                  <li key={cp.proposal_id} class="memory-entry">
                    <div class="memory-entry-main">
                      <span class="memory-entry-text">{cp.insight_md}</span>
                      <div class="memory-org-meta">
                        <span class="memory-fact-category">{Math.round((cp.confidence || 0) * 100)}%</span>
                        <span class="memory-fact-category">{t(`inbox.cardStatus.${cp.status}`, cp.status)}</span>
                      </div>
                    </div>
                    {cp.status === 'pending' && (
                      <span class="memory-entry-actions">
                        <button
                          type="button"
                          class="btn small primary"
                          disabled={proposalBusy !== ''}
                          onClick={() => {
                            setProposalBusy(cp.proposal_id)
                            void run(() => api.resolveColliderProposal(cp.proposal_id, 'accept'), () => toast(t('inbox.saved'), 'success'))
                              .finally(() => { if (aliveRef.current) setProposalBusy('') })
                          }}
                        >
                          {t('inbox.accept')}
                        </button>
                        <button
                          type="button"
                          class="btn small ghost"
                          disabled={proposalBusy !== ''}
                          onClick={() => {
                            setProposalBusy(cp.proposal_id)
                            void run(() => api.resolveColliderProposal(cp.proposal_id, 'dismiss'), () => toast(t('inbox.saved'), 'success'))
                              .finally(() => { if (aliveRef.current) setProposalBusy('') })
                          }}
                        >
                          {t('inbox.dismiss')}
                        </button>
                      </span>
                    )}
                  </li>
                ))}
              </ul>
            )}
          </div>

          {subplans.length > 0 && (
            <div class="card memory-card">
              <div class="memory-card-head">
                <span class="memory-card-name">{t('inbox.subplansTitle', { n: subplans.length })}</span>
              </div>
              <ul class="memory-entries">
                {subplans.map((sp) => (
                  <li key={sp.proposal_id} class="memory-entry">
                    <div class="memory-entry-main">
                      <span class="memory-entry-text">{sp.sub_plan?.Goal || (sp.anchor_stage ? `${sp.parent_plan_id} · ${sp.anchor_stage}` : sp.parent_plan_id)}</span>
                      {sp.rationale && <p class="inbox-card-summary dim">{sp.rationale}</p>}
                    </div>
                    <span class="memory-entry-actions">
                      <button
                        type="button"
                        class="btn small ghost"
                        disabled={proposalBusy !== ''}
                        onClick={() => {
                          setProposalBusy(sp.proposal_id)
                          void run(() => api.rejectSubPlan(sp.proposal_id), () => toast(t('inbox.saved'), 'success'))
                            .finally(() => { if (aliveRef.current) setProposalBusy('') })
                        }}
                      >
                        {t('inbox.dismiss')}
                      </button>
                    </span>
                  </li>
                ))}
              </ul>
            </div>
          )}
        </div>
      ) : (
      <div class="memory-overview">
        {diag && !loading && !loadError && (
          <div class="work-pulse">
            <button type="button" onClick={() => document.getElementById('inbox-pending')?.scrollIntoView({ block: 'start' })}>
              <strong>{groups.pending.length}</strong>{t('inbox.awaiting')}
            </button>
            <button type="button" onClick={() => openNotifications('reminder')}>
              <strong>{diag.diagnostics.material.calendar_upcoming}</strong>{t('inbox.upcoming')}
            </button>
            <button type="button" onClick={() => navigate({ view: 'inbox', tab: 'commitments' }, true)}>
              <strong>{diag.diagnostics.material.commitments_due}</strong>{t('inbox.due')}
            </button>
          </div>
        )}
        {delivered && <p class="work-delivery" role="status">{t('inbox.delivered')} <code>{delivered}</code></p>}
        <div class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name" id="inbox-pending">{t('inbox.pending', { n: groups.pending.length })}</span>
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
            <div class="inbox-empty">
              <span class="inbox-empty-mark" aria-hidden="true">
                <Icon name="sparkles" size={16} />
              </span>
              <p class="dim">{t('inbox.empty')}</p>
            </div>
          ) : (
            <ul class="memory-entries">
              {groups.pending.map((card) => {
                const whyFacts = why === card.card_id ? parseWhy(card.why_json) : []
                const busy = actionBusy === card.card_id
                return (
                <li key={card.card_id} class="memory-entry work-item">
                  <div class="memory-entry-main">
                    <span class="memory-entry-text">{card.title}</span>
                    {card.summary && <p class="inbox-card-summary dim">{card.summary}</p>}
                    <div class="memory-org-meta">
                      <span class="memory-fact-category">{t(`inbox.cardKind.${card.kind}`, card.kind)}</span>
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
                      class="btn small primary"
                      disabled={busy || actionBusy !== ''}
                      onClick={() => {
                        setActionBusy(card.card_id)
                        void run(async () => setDelivered(await actions.accept(card.card_id)), () => {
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
                  {why === card.card_id && <div class="work-extra">
                    <button
                      type="button"
                      class="btn small ghost"
                      disabled={busy || actionBusy !== ''}
                      title={t('inbox.snooze1h')}
                      onClick={() => {
                        setActionBusy(card.card_id)
                        void run(() => actions.snooze(card.card_id, 3600), () => {
                          toast(t('inbox.snoozed'), 'success')
                        }).finally(() => { if (aliveRef.current) setActionBusy('') })
                      }}
                    >
                      {t('inbox.snooze1h')}
                    </button>
                    <button
                      type="button"
                      class="btn small ghost"
                      disabled={busy || actionBusy !== ''}
                      title={t('inbox.snooze1d')}
                      onClick={() => {
                        setActionBusy(card.card_id)
                        void run(() => actions.snooze(card.card_id, 86400), () => {
                          toast(t('inbox.snoozed'), 'success')
                        }).finally(() => { if (aliveRef.current) setActionBusy('') })
                      }}
                    >
                      {t('inbox.snooze1d')}
                    </button>
                    <button
                      type="button"
                      class="btn small ghost"
                      disabled={ratingBusy !== '' || actionBusy !== ''}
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
                      disabled={ratingBusy !== '' || actionBusy !== ''}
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
                  </div>}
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
              <p class={`inbox-status${paused ? ' paused' : diag.diagnostics.can_speak ? ' ready' : ''}`}>
                <span class="inbox-status-dot" aria-hidden="true" />
                {paused ? t('inbox.paused') : diag.diagnostics.can_speak ? t('inbox.statusReady') : t('inbox.statusSilent')}
              </p>
              {blocking.length > 0 && (
                <details>
                  <summary>{t('inbox.why')}</summary>
                  <ul class="inbox-reasons">
                  {blocking.map((reason, i) => (
                    <li key={`${reason.code}-${i}`}>{silenceReasonText(reason)}</li>
                  ))}
                  </ul>
                </details>
              )}
              <div class="inbox-quick">
                <button type="button" class="btn small" onClick={() => openNotifications('reminder')}>
                  {t('inbox.quickCalendar')}
                </button>
                <button
                  type="button"
                  class="btn small"
                  onClick={() => {
                    captureRef.current?.scrollIntoView({ block: 'center', behavior: 'smooth' })
                    captureRef.current?.focus()
                  }}
                >
                  {t('inbox.quickCapture')}
                </button>
              </div>
            </>
          ) : (
            <p class="dim">{t('inbox.statusUnknown')}</p>
          )}
          </div>
        </div>

        {preview && (
          <div ref={previewRef} class="card memory-card">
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
                    <div class="memory-org-meta"><span class="memory-fact-category">{t(`inbox.cardStatus.${card.status}`, card.status)}</span></div>
                  </div>
                </li>
              ))}
            </ul>
          </div>
        )}

        <div class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('inbox.capture')}</span>
          </div>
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
        </div>

        <details class="panel-card inbox-more">
          <summary>{t('inbox.more')}</summary>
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
      )}
      </div>
    </section>
  )
}
