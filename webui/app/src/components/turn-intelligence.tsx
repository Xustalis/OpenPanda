// SPDX-License-Identifier: AGPL-3.0-or-later

import { useId, useState } from 'preact/hooks'
import { api, type RecalledRef, type TurnIntelligence } from '../api/client'
import { useAliveRef } from '../hooks'
import { t } from '../i18n'
import { navigate } from '../nav'
import { Icon } from './icons'
import { toast, toastError } from './toast'

function canForgetRef(m: RecalledRef): boolean {
  return Boolean(m.id) && m.source !== 'journal' && (m.kind === 'entry' || m.kind === 'fact' || m.kind === 'episode')
}

/** Quiet collapsible attribution pill rendered beside TurnMemoryNotes inside
 *  the existing transcript. Shows recalled memories, personal context counts,
 *  deep recall, routing rationale, and any cross-domain collision note so the
 *  agent's intelligence is unmistakably visible without cluttering reading. */
export function TurnContextPill({ intel }: { intel?: TurnIntelligence }) {
  const [open, setOpen] = useState(false)
  const [forgetting, setForgetting] = useState('')
  const [forgotten, setForgotten] = useState<Record<string, boolean>>({})
  const aliveRef = useAliveRef()
  const detailId = useId()
  if (!intel) return null

  const mems = (intel.recalled_memories ?? []).filter((m) => !(m.id && forgotten[m.id]))
  const ctx = intel.active_context ?? {}
  const route = intel.route_rationale ?? {}
  const skills = intel.skills_loaded ?? []
  const ctxItems: Array<{ label: string; count: number }> = []
  if ((ctx.commitments ?? 0) > 0) ctxItems.push({ label: t('intel.pill.commitments', { n: ctx.commitments! }), count: ctx.commitments! })
  if ((ctx.intents ?? 0) > 0) ctxItems.push({ label: t('intel.pill.intents', { n: ctx.intents! }), count: ctx.intents! })
  if ((ctx.pending_cards ?? 0) > 0) ctxItems.push({ label: t('intel.pill.cards', { n: ctx.pending_cards! }), count: ctx.pending_cards! })
  if ((ctx.calendar ?? 0) > 0) ctxItems.push({ label: `${t('partner.dockSchedule')} ${ctx.calendar!}`, count: ctx.calendar! })
  if ((ctx.todos ?? 0) > 0) ctxItems.push({ label: `${t('nav.todos')} ${ctx.todos!}`, count: ctx.todos! })
  if ((ctx.reminders ?? 0) > 0) ctxItems.push({ label: t('partner.pulseReminders', { n: ctx.reminders! }), count: ctx.reminders! })

  const hasDetail =
    mems.length > 0 ||
    ctxItems.length > 0 ||
    skills.length > 0 ||
    Boolean(route.model || route.pool || route.reason || route.fallback_from || intel.memory_tokens) ||
    Boolean(intel.collision_note?.text)

  const parts: string[] = []
  if (mems.length > 0) parts.push(t('intel.pill.memories', { n: mems.length }))
  for (const item of ctxItems) parts.push(item.label)
  if (intel.deep_recall_used) parts.push(t('intel.pill.deepRecall'))
  if (route.fast_path) parts.push(t('intel.pill.fastPath'))
  if (route.fallback_from) parts.push(t('intel.pill.fallback'))

  if (parts.length === 0 && !hasDetail) return null
  const pillLabel = parts.length > 0 ? parts.join(' · ') : t('intel.title')

  async function forgetRef(m: RecalledRef) {
    if (!canForgetRef(m) || forgetting || forgotten[m.id]) return
    setForgetting(m.id)
    try {
      if (m.kind === 'episode') {
        await api.assistantDeleteEpisode(m.id)
      } else {
        await api.assistantDeleteFact(m.id)
      }
      if (!aliveRef.current) return
      setForgotten((prev) => ({ ...prev, [m.id]: true }))
      toast(t('memory.deleted'), 'success')
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setForgetting('')
    }
  }

  return (
    <div class="intel-wrap">
      <button
        type="button"
        class={`intel-pill${open ? ' open' : ''}`}
        aria-expanded={hasDetail ? open : undefined}
        aria-controls={hasDetail ? detailId : undefined}
        disabled={!hasDetail}
        onClick={() => hasDetail && setOpen((v) => !v)}
      >
        <Icon name="sparkles" size={11} />
        <span>{pillLabel}</span>
        {hasDetail && <Icon name="chevron-right" size={11} class="intel-caret" />}
      </button>
      {hasDetail && (
        <div
          id={detailId}
          class="intel-disclosure"
          data-open={open ? 'true' : 'false'}
          aria-hidden={!open}
          inert={!open}
        >
          <div class="intel-disclosure-inner">
            <div class="intel-detail" role="region" aria-label={t('intel.title')}>
              {mems.length > 0 && (
                <div class="intel-group">
                  <div class="intel-group-head">
                    <span>{t('intel.recalledTitle')}</span>
                    <button type="button" class="intel-link" onClick={() => navigate({ view: 'memory' })}>
                      {t('nav.memory')}
                    </button>
                  </div>
                  <ul class="intel-list">
                    {mems.map((m, idx) => (
                      <li key={`${m.id || idx}`} class="intel-item">
                        <span class="intel-item-src mono">{m.source || 'mem'}</span>
                        <span class="intel-item-text">{m.title}</span>
                        {canForgetRef(m) && (
                          <button
                            type="button"
                            class="intel-forget"
                            disabled={forgetting === m.id}
                            title={t('intel.forget')}
                            aria-label={t('intel.forget')}
                            onClick={() => void forgetRef(m)}
                          >
                            {t('intel.forget')}
                          </button>
                        )}
                      </li>
                    ))}
                  </ul>
                </div>
              )}
              {ctxItems.length > 0 && (
                <div class="intel-meta">
                  {ctxItems.map((item) => (
                    <span key={item.label} class="intel-ctx-tag">{item.label}</span>
                  ))}
                </div>
              )}
              {skills.length > 0 && (
                <div class="intel-meta">
                  {skills.map((s) => (
                    <span key={s} class="intel-item-src mono">{s}</span>
                  ))}
                </div>
              )}
              {(route.model || route.pool || route.reason || route.fallback_from || intel.memory_tokens) && (
                <div class="intel-meta">
                  {route.model && <span>{t('intel.routeModel')}: {route.model}</span>}
                  {route.pool && <span class="mono">{route.pool}</span>}
                  {route.reason && <span>{route.reason}</span>}
                  {route.fallback_from && <span>{t('intel.routeFallback', { from: route.fallback_from })}</span>}
                  {intel.memory_tokens ? <span>~{intel.memory_tokens} tok</span> : null}
                </div>
              )}
              {intel.collision_note?.text && (
                <p class="intel-collision">
                  <Icon name="lightbulb" size={12} />
                  <span>{intel.collision_note.text}</span>
                </p>
              )}
            </div>
          </div>
        </div>
      )}
    </div>
  )
}

/** Subtle hover/focus quick actions for any completed assistant message so the
 *  user can turn insights into memory, commitments, or feedback in one click. */
export function MessageQuickActions({ text }: { text: string }) {
  const [busy, setBusy] = useState('')
  const [saved, setSaved] = useState<{ mem?: boolean; commit?: boolean }>({})
  const aliveRef = useAliveRef()
  const trimmed = text.trim()
  if (!trimmed) return null

  const snippet = trimmed.length > 180 ? trimmed.slice(0, 180) + '…' : trimmed

  async function remember() {
    if (busy || saved.mem) return
    setBusy('mem')
    try {
      await api.assistantCreateFact(snippet, 'events', { subject: 'user' })
      if (!aliveRef.current) return
      setSaved((prev) => ({ ...prev, mem: true }))
      toast(t('intel.savedMemory'), 'success')
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setBusy('')
    }
  }

  async function trackCommitment() {
    if (busy || saved.commit) return
    setBusy('commit')
    try {
      await api.assistantCreateCommitment({ summary: snippet, direction: 'i_owe' })
      if (!aliveRef.current) return
      setSaved((prev) => ({ ...prev, commit: true }))
      toast(t('intel.savedCommitment'), 'success')
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setBusy('')
    }
  }

  return (
    <span class="intel-msg-actions">
      <button type="button" class={`intel-act-btn${saved.mem ? ' is-saved' : ''}`} disabled={busy !== '' || !!saved.mem} title={t('intel.remember')} onClick={() => void remember()}>
        <Icon name={saved.mem ? 'check' : 'orbit'} size={12} />
        <span>{t(saved.mem ? 'intel.savedMemory' : 'intel.remember')}</span>
      </button>
      <button type="button" class={`intel-act-btn${saved.commit ? ' is-saved' : ''}`} disabled={busy !== '' || !!saved.commit} title={t('intel.toCommitment')} onClick={() => void trackCommitment()}>
        <Icon name={saved.commit ? 'check' : 'list-checks'} size={12} />
        <span>{t(saved.commit ? 'intel.savedCommitment' : 'intel.toCommitment')}</span>
      </button>
    </span>
  )
}
