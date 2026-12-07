// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type AssistantCardPreviewFile, type AssistantPulse, type AssistantVaultDoc } from '../api/client'
import { t } from '../i18n'

type PulseTab = 'today' | 'campaigns' | 'vault' | 'safety'

/**
 * AssistantPulseBar embeds v0.2.0 Assistant-First capabilities directly into
 * the primary conversation canvas (SessionsView): 0.5s instant capture,
 * speculative proactive cards with "Why?" evidence, today's dynamic schedule,
 * long-horizon Campaigns, 10-year Memory search & CAS-safe 5-profile Vault
 * editor, and 30s Weekly Review / Budgets / Egress / InnerLife controls.
 */
export function AssistantPulseBar() {
  const [pulse, setPulse] = useState<AssistantPulse | null>(null)
  const [open, setOpen] = useState(false)
  const [tab, setTab] = useState<PulseTab>('today')
  const [capture, setCapture] = useState('')
  const [saving, setSaving] = useState(false)
  const [whyCardId, setWhyCardId] = useState<string | null>(null)
  const [previewCardId, setPreviewCardId] = useState<string | null>(null)
  const [previewFiles, setPreviewFiles] = useState<AssistantCardPreviewFile[]>([])
  const [previewLoading, setPreviewLoading] = useState(false)
  const [feedback, setFeedback] = useState('')

  // Campaigns inline add
  const [newTitle, setNewTitle] = useState('')
  const [newPatterns, setNewPatterns] = useState('')
  const [nlCorrection, setNlCorrection] = useState('')

  // 10-year Memory search & 5-profile Vault
  const [memQuery, setMemQuery] = useState('')
  const [memHits, setMemHits] = useState<Array<{ doc_id: string; scope: string; content: string }>>([])
  const [vaultDocs, setVaultDocs] = useState<AssistantVaultDoc[]>([])
  const [editingDoc, setEditingDoc] = useState<AssistantVaultDoc | null>(null)
  const [editDraft, setEditDraft] = useState('')

  const refresh = async () => {
    try {
      const data = await api.assistantPulse()
      setPulse(data)
    } catch {
      // Non-fatal: keep primary chat usable when daemon is offline.
    }
  }

  const loadVault = async () => {
    try {
      const res = await api.assistantVault()
      setVaultDocs(res.profiles ?? [])
    } catch {
      // ignore
    }
  }

  useEffect(() => {
    void refresh()
  }, [])

  useEffect(() => {
    if (open && tab === 'vault' && vaultDocs.length === 0) {
      void loadVault()
    }
  }, [open, tab])

  const submitCapture = async (e: Event) => {
    e.preventDefault()
    const trimmed = capture.trim()
    if (!trimmed || saving) return
    setSaving(true)
    setFeedback('')
    try {
      const res = await api.assistantCapture(trimmed)
      setCapture('')
      const matchedCount = res.matched_intents?.length ?? 0
      setFeedback(
        matchedCount > 0
          ? `${t('assistant.captureSaved')} (${matchedCount} ${t('assistant.tabCampaigns')})`
          : t('assistant.captureSaved'),
      )
      await refresh()
    } catch {
      setFeedback(t('assistant.captureBlocked'))
    } finally {
      setSaving(false)
    }
  }

  const submitIntent = async (e: Event) => {
    e.preventDefault()
    const title = newTitle.trim()
    if (!title) return
    const pats = newPatterns.split(',').map((s) => s.trim()).filter(Boolean)
    try {
      await api.assistantCreateIntent({ title, kind: 'campaign', horizon: 'year', opportunity_patterns: pats })
      setNewTitle('')
      setNewPatterns('')
      await refresh()
    } catch {
      // ignore
    }
  }

  const submitCorrection = async (e: Event) => {
    e.preventDefault()
    const text = nlCorrection.trim()
    if (!text) return
    try {
      const res = await api.assistantCorrect(text)
      setNlCorrection('')
      setFeedback(res.message)
      await refresh()
    } catch {
      // ignore
    }
  }

  const submitSearch = async (e: Event) => {
    e.preventDefault()
    const q = memQuery.trim()
    if (!q) return
    try {
      const res = await api.assistantSearchMemory(q)
      setMemHits(res.hits ?? [])
    } catch {
      setMemHits([])
    }
  }

  const saveVaultDoc = async () => {
    if (!editingDoc) return
    try {
      const res = await api.assistantSaveVaultProfile(editingDoc.name, editingDoc.sha256, editDraft)
      if (res.profile) {
        setEditingDoc(res.profile)
        setFeedback(t('assistant.vaultSaved'))
        await loadVault()
      }
    } catch {
      setFeedback(t('assistant.vaultConflict'))
    }
  }

  const togglePause = async () => {
    if (!pulse) return
    try {
      const next = !pulse.paused
      await api.assistantSetPaused(next)
      setPulse({ ...pulse, paused: next })
    } catch {
      // ignore
    }
  }

  const toggleInnerLife = async () => {
    if (!pulse) return
    const currentlyEnabled = pulse.innerlife?.[0]?.enabled ?? true
    try {
      await api.assistantToggleInnerLife(!currentlyEnabled)
      await refresh()
    } catch {
      // ignore
    }
  }

  const togglePreview = async (cardId: string) => {
    if (previewCardId === cardId) {
      setPreviewCardId(null)
      setPreviewFiles([])
      return
    }
    setPreviewCardId(cardId)
    setPreviewLoading(true)
    try {
      const res = await api.assistantPreviewCard(cardId)
      setPreviewFiles(res.files ?? [])
    } catch {
      setPreviewFiles([])
    } finally {
      setPreviewLoading(false)
    }
  }

  const resolveCard = async (cardId: string, action: 'accept' | 'dismiss') => {
    try {
      const res = await api.assistantResolveCard(cardId, action)
      if (action === 'accept' && res.applied_path) {
        setFeedback(t('assistant.cardApplied', { path: res.applied_path }))
      }
      if (previewCardId === cardId) {
        setPreviewCardId(null)
        setPreviewFiles([])
      }
      await refresh()
    } catch {
      // ignore
    }
  }

  const pendingCount = pulse?.cards.length ?? 0
  const inputStyle = {
    fontSize: '12px',
    padding: '3px 8px',
    borderRadius: '6px',
    border: '1px solid var(--line, rgba(128,128,128,0.25))',
    background: 'transparent',
    color: 'inherit',
  }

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
            style={{ ...inputStyle, flex: 1 }}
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
        <div style={{ marginTop: '4px', opacity: 0.85 }}>{feedback}</div>
      )}

      {open && pulse && (
        <div style={{ marginTop: '8px' }}>
          <div style={{ display: 'flex', gap: '6px', marginBottom: '8px', flexWrap: 'wrap' }}>
            {(['today', 'campaigns', 'vault', 'safety'] as PulseTab[]).map((k) => (
              <button
                key={k}
                type="button"
                class="btn-ghost"
                onClick={() => setTab(k)}
                style={{
                  fontSize: '11px',
                  padding: '2px 8px',
                  fontWeight: tab === k ? 700 : 400,
                  borderBottom: tab === k ? '2px solid currentColor' : '2px solid transparent',
                }}
              >
                {k === 'today' && t('assistant.tabToday')}
                {k === 'campaigns' && `${t('assistant.tabCampaigns')} (${pulse.intents?.length ?? 0})`}
                {k === 'vault' && t('assistant.tabVault')}
                {k === 'safety' && t('assistant.tabSafety')}
              </button>
            ))}
          </div>

          {tab === 'today' && (
            <div style={{ display: 'grid', gap: '10px', gridTemplateColumns: 'repeat(auto-fit, minmax(220px, 1fr))' }}>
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
                      {c.artifact_path && (
                        <div class="mono" style={{ fontSize: '10px', opacity: 0.6, marginTop: '2px', wordBreak: 'break-all' }}>
                          {c.artifact_path}
                        </div>
                      )}
                      <div style={{ display: 'flex', gap: '6px', marginTop: '6px', flexWrap: 'wrap' }}>
                        <button type="button" class="btn-ghost" onClick={() => resolveCard(c.card_id, 'accept')}>
                          {t('assistant.cardAccept')}
                        </button>
                        <button type="button" class="btn-ghost" onClick={() => resolveCard(c.card_id, 'dismiss')}>
                          {t('assistant.cardDismiss')}
                        </button>
                        {c.artifact_path && (
                          <button type="button" class="btn-ghost" onClick={() => togglePreview(c.card_id)}>
                            {previewCardId === c.card_id ? t('assistant.cardHidePreview') : t('assistant.cardPreview')}
                          </button>
                        )}
                        <button
                          type="button"
                          class="btn-ghost"
                          onClick={() => setWhyCardId((id) => (id === c.card_id ? null : c.card_id))}
                        >
                          {t('assistant.cardWhy')}
                        </button>
                      </div>
                      {previewCardId === c.card_id && (
                        <div
                          style={{
                            marginTop: '6px',
                            padding: '6px',
                            borderRadius: '6px',
                            background: 'rgba(128,128,128,0.08)',
                            maxHeight: '220px',
                            overflow: 'auto',
                          }}
                        >
                          {previewLoading ? (
                            <div style={{ opacity: 0.7 }}>...</div>
                          ) : previewFiles.length === 0 ? (
                            <div style={{ opacity: 0.7 }}>{t('assistant.cardNoFiles')}</div>
                          ) : (
                            previewFiles.map((f) => (
                              <div key={f.name} style={{ marginBottom: '6px' }}>
                                <div class="mono" style={{ fontSize: '11px', fontWeight: 600, opacity: 0.8 }}>
                                  {f.name}
                                </div>
                                <pre style={{ margin: '2px 0 0', fontSize: '11px', whiteSpace: 'pre-wrap' }}>
                                  {f.content}
                                </pre>
                              </div>
                            ))
                          )}
                        </div>
                      )}
                      {whyCardId === c.card_id && c.why_json && (
                        <pre style={{ marginTop: '4px', fontSize: '11px', whiteSpace: 'pre-wrap', opacity: 0.75 }}>{c.why_json}</pre>
                      )}
                    </div>
                  ))
                )}
                <form onSubmit={submitCorrection} style={{ display: 'flex', gap: '6px', marginTop: '8px' }}>
                  <input
                    type="text"
                    value={nlCorrection}
                    onInput={(e) => setNlCorrection((e.target as HTMLInputElement).value)}
                    placeholder={t('assistant.correctionPlaceholder')}
                    style={{ ...inputStyle, flex: 1 }}
                  />
                  <button type="submit" class="btn-ghost" disabled={!nlCorrection.trim()}>
                    {t('assistant.correctionSend')}
                  </button>
                </form>
              </div>

              <div>
                <div style={{ fontWeight: 600, marginBottom: '4px' }}>{t('assistant.scheduleHeading')}</div>
                {pulse.schedule.map((b, idx) => (
                  <div key={`${b.start}-${idx}`} style={{ display: 'flex', gap: '8px', padding: '2px 0' }}>
                    <span style={{ fontFamily: 'monospace', opacity: 0.75 }}>{b.start}-{b.end}</span>
                    <span>{b.title}</span>
                  </div>
                ))}
                {pulse.commitments && pulse.commitments.length > 0 && (
                  <div style={{ marginTop: '10px' }}>
                    <div style={{ fontWeight: 600, marginBottom: '4px' }}>{t('assistant.commitmentsHeading')}</div>
                    {pulse.commitments.map((cm) => (
                      <div key={cm.commitment_id} style={{ padding: '2px 0', opacity: 0.9 }}>
                        <span class="mono" style={{ opacity: 0.65, marginRight: '6px' }}>[{cm.status}]</span>
                        <span style={{ fontWeight: 600 }}>{cm.counterparty}: </span>
                        <span>{cm.summary}</span>
                      </div>
                    ))}
                  </div>
                )}
              </div>
            </div>
          )}

          {tab === 'campaigns' && (
            <div>
              <form onSubmit={submitIntent} style={{ display: 'flex', gap: '6px', marginBottom: '8px', flexWrap: 'wrap' }}>
                <input
                  type="text"
                  value={newTitle}
                  onInput={(e) => setNewTitle((e.target as HTMLInputElement).value)}
                  placeholder={t('assistant.campaignPlaceholder')}
                  style={{ ...inputStyle, flex: '2 1 180px' }}
                />
                <input
                  type="text"
                  value={newPatterns}
                  onInput={(e) => setNewPatterns((e.target as HTMLInputElement).value)}
                  placeholder={t('assistant.patternsPlaceholder')}
                  style={{ ...inputStyle, flex: '1 1 140px' }}
                />
                <button type="submit" class="btn-ghost" disabled={!newTitle.trim()}>
                  {t('assistant.campaignAdd')}
                </button>
              </form>
              {(pulse.intents ?? []).map((it) => (
                <div key={it.id} style={{ display: 'flex', gap: '8px', padding: '3px 0', alignItems: 'center' }}>
                  <span style={{ opacity: 0.65, fontFamily: 'monospace' }}>[{it.kind}/{it.horizon}]</span>
                  <span style={{ fontWeight: 600 }}>{it.title}</span>
                  <span style={{ opacity: 0.65 }}>({it.status})</span>
                </div>
              ))}
            </div>
          )}

          {tab === 'vault' && (
            <div style={{ display: 'grid', gap: '10px', gridTemplateColumns: 'repeat(auto-fit, minmax(240px, 1fr))' }}>
              <div>
                <form onSubmit={submitSearch} style={{ display: 'flex', gap: '6px', marginBottom: '6px' }}>
                  <input
                    type="text"
                    value={memQuery}
                    onInput={(e) => setMemQuery((e.target as HTMLInputElement).value)}
                    placeholder={t('assistant.memorySearchPlaceholder')}
                    style={{ ...inputStyle, flex: 1 }}
                  />
                  <button type="submit" class="btn-ghost" disabled={!memQuery.trim()}>
                    {t('assistant.memorySearchAction')}
                  </button>
                </form>
                {memHits.map((h) => (
                  <div key={h.doc_id} style={{ padding: '3px 0', borderBottom: '1px solid var(--line, rgba(128,128,128,0.12))' }}>
                    <span style={{ opacity: 0.6, marginRight: '6px' }}>[{h.scope}]</span>
                    <span>{h.content}</span>
                  </div>
                ))}
              </div>
              <div>
                <div style={{ display: 'flex', gap: '6px', flexWrap: 'wrap', marginBottom: '6px' }}>
                  {vaultDocs.map((d) => (
                    <button
                      key={d.name}
                      type="button"
                      class="btn-ghost"
                      onClick={() => { setEditingDoc(d); setEditDraft(d.content) }}
                      style={{ fontWeight: editingDoc?.name === d.name ? 700 : 400 }}
                    >
                      {d.name}
                    </button>
                  ))}
                </div>
                {editingDoc && (
                  <div>
                    <textarea
                      rows={5}
                      value={editDraft}
                      onInput={(e) => setEditDraft((e.target as HTMLTextAreaElement).value)}
                      style={{ ...inputStyle, width: '100%', fontFamily: 'monospace' }}
                    />
                    <button type="button" class="btn-ghost" onClick={saveVaultDoc} style={{ marginTop: '4px' }}>
                      {t('assistant.vaultSave')}
                    </button>
                  </div>
                )}
              </div>
            </div>
          )}

          {tab === 'safety' && (
            <div style={{ display: 'grid', gap: '10px', gridTemplateColumns: 'repeat(auto-fit, minmax(200px, 1fr))' }}>
              <div>
                <div style={{ fontWeight: 600, marginBottom: '4px' }}>{t('assistant.weeklyHeading')}</div>
                <div>
                  +{pulse.weekly_review?.accepted_cards ?? 0} / -{pulse.weekly_review?.dismissed_cards ?? 0} · Grants: {pulse.weekly_review?.active_grants ?? 0} · Egress: {pulse.weekly_review?.egress_tokens ?? 0} tok
                </div>
                {(pulse.weekly_review?.suggestions ?? []).map((s, i) => (
                  <div key={i} style={{ marginTop: '4px', opacity: 0.85 }}>• {s}</div>
                ))}
              </div>
              <div>
                <div style={{ fontWeight: 600, marginBottom: '4px' }}>{t('assistant.budgetsHeading')}</div>
                {(pulse.budgets ?? []).map((b) => (
                  <div key={b.bucket}>
                    {b.bucket}: {b.used_today_tokens}/{b.daily_limit_tokens} tok
                  </div>
                ))}
                {pulse.brain_initialized && pulse.brain_lease && (
                  <div style={{ marginTop: '4px', opacity: 0.8 }}>
                    Brain: {pulse.brain_lease.owner_node} (epoch {pulse.brain_lease.epoch}, {pulse.brain_lease.failover_mode})
                  </div>
                )}
                <button type="button" class="btn-ghost" onClick={toggleInnerLife} style={{ marginTop: '6px' }}>
                  {t('assistant.innerlifeToggle')}: {(pulse.innerlife?.[0]?.enabled ?? true) ? 'ON' : 'OFF'}
                </button>
              </div>
            </div>
          )}
        </div>
      )}
    </div>
  )
}
