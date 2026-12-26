// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type AssistantPulse, type CalendarEventItem, type CalendarUndoToken } from '../../api/client'
import { PandaMark } from '../../brand/panda'
import { CALENDAR_CHANGED_EVENT, notifyCalendarChanged } from '../../components/calendar-change'
import { Icon, type IconName } from '../../components/icons'
import { toast, toastError } from '../../components/toast'
import { useAliveRef, useAssistantChange } from '../../hooks'
import { t } from '../../i18n'
import { navigate } from '../../nav'
import {
  stepScrollDamping,
  partnerSchedule,
  type QuietPresenceTurn,
  type ScrollDampingState,
} from './quiet-presence'

const QUICK_STARTERS: Array<{ icon: IconName; label: string }> = [
  { icon: 'clock', label: 'partner.starterPlan' },
  { icon: 'message', label: 'partner.starterChat' },
  { icon: 'list-checks', label: 'partner.starterNext' },
]

const CATEGORY_ICON: Record<string, IconName> = {
  calendar: 'clock',
  commitment: 'list-checks',
  mail: 'send',
  draft: 'file-text',
  briefing: 'sun',
  review: 'moon',
  checkin: 'message',
  curiosity: 'sparkles',
  peer_note: 'users',
  test: 'bell',
}

function relativeTimeLabel(ts?: number): string {
  if (!ts || ts <= 0) return ''
  const diff = Math.max(0, Math.floor(Date.now() / 1000) - ts)
  if (diff < 60) return t('partner.time.justNow')
  if (diff < 3600) return t('partner.time.minsAgo', { n: Math.floor(diff / 60) })
  if (diff < 86400) return t('partner.time.hoursAgo', { n: Math.floor(diff / 3600) })
  return t('partner.time.daysAgo', { n: Math.floor(diff / 86400) })
}

function minutesUntilTomorrowMorning(): number {
  const now = new Date()
  const target = new Date(now)
  target.setDate(now.getDate() + 1)
  target.setHours(8, 30, 0, 0)
  return Math.max(60, Math.round((target.getTime() - now.getTime()) / 60000))
}

/** Quiet Presence & Proactive Arrival surface for the pinned primary_partner chat:
 *  - unread == 0: structured Partner Presence Card + starter chips +
 *    damped scroll-up reveal (zero history DOM nodes until revealed).
 *  - unread >= 1: upgraded paper-reading proactive letter with category badge,
 *    urgency accent, contextual actions, snooze, multi-unread stack, and
 *    dynamic quick-reply options. */
export function QuietPresenceView({
  partnerName,
  partnerBio,
  proactiveMessages = [],
  hasHistory,
  onRevealHistory,
  onMarkRead,
  onSnooze,
  onOpenBundles,
  onQuickReply,
}: {
  partnerName?: string
  partnerBio?: string
  proactiveMessages?: QuietPresenceTurn[]
  hasHistory?: boolean
  onRevealHistory(): void
  onMarkRead?: (turnKey?: string) => void
  onSnooze?: (turnKey: string, minutes: number) => Promise<void> | void
  onOpenBundles?: () => void
  onQuickReply?: (text: string) => void
}) {
  const [damping, setDamping] = useState<ScrollDampingState>({ consecutiveUpCount: 0, revealed: false })
  const [selectedKey, setSelectedKey] = useState<string>('')
  const [snoozeOpen, setSnoozeOpen] = useState(false)
  const [snoozing, setSnoozing] = useState(false)
  const [nextEvent, setNextEvent] = useState<CalendarEventItem | null>(null)
  const [changing, setChanging] = useState(false)
  const [scanning, setScanning] = useState(false)
  const [pulse, setPulse] = useState<AssistantPulse | null>(null)
  const [undoTokens, setUndoTokens] = useState<CalendarUndoToken[]>([])
  const aliveRef = useAliveRef()

  const proactiveMessage =
    proactiveMessages.find((m) => (m.idempotency_key || m.id) === selectedKey) ??
    proactiveMessages[0] ??
    null

  useEffect(() => {
    setSnoozeOpen(false)
  }, [proactiveMessage?.idempotency_key, proactiveMessage?.id])

  const reload = () => {
    api.assistantCalendar().then((res) => {
      if (!aliveRef.current) return
      setNextEvent(partnerSchedule(res.events ?? [], proactiveMessage))
      setUndoTokens(res.undo_tokens ?? [])
    }).catch(() => {})
    api.assistantPulse().then((p) => {
      if (aliveRef.current) setPulse(p)
    }).catch(() => {})
  }

  useEffect(() => {
    setNextEvent(null)
    setUndoTokens([])
    reload()
    window.addEventListener(CALENDAR_CHANGED_EVENT, reload)
    return () => {
      window.removeEventListener(CALENDAR_CHANGED_EVENT, reload)
    }
  }, [proactiveMessage?.ref, proactiveMessage?.idempotency_key])

  useAssistantChange(reload)

  function handleWheel(e: WheelEvent) {
    if (!hasHistory || e.deltaY >= 0) return
    const next = stepScrollDamping(damping, Math.abs(e.deltaY))
    setDamping(next)
    if (next.revealed) {
      onRevealHistory()
    }
  }

  async function handleSnooze(minutes: number) {
    const key = proactiveMessage?.idempotency_key
    if (!key || !onSnooze || snoozing) return
    setSnoozing(true)
    try {
      await onSnooze(key, minutes)
      if (aliveRef.current) {
        setSnoozeOpen(false)
        setSelectedKey('')
      }
    } finally {
      if (aliveRef.current) setSnoozing(false)
    }
  }

  async function mutateBundle(bundleId: string, action: 'reschedule' | 'cancel', deltaSeconds?: number, eventId?: string) {
    if (changing || !nextEvent) return
    setChanging(true)
    try {
      const res = await api.assistantMutateBundle(bundleId, action, deltaSeconds, eventId, nextEvent.delivery_key)
      if (!aliveRef.current) return
      if (res.receipt.conflicts?.length) {
        toast(t('partner.blockedConflict'), 'info')
        return
      }
      if (res.receipt.undo_id) {
        setUndoTokens((current) => [
          { undo_id: res.receipt.undo_id!, bundle_id: bundleId },
          ...current.filter((token) => token.bundle_id !== bundleId),
        ])
      }
      if (action === 'cancel') {
        setNextEvent(null)
      }
      notifyCalendarChanged()
      toast(t('partner.bundleUndoHint'), 'success')
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setChanging(false)
    }
  }

  async function undoBundle(token: CalendarUndoToken) {
    if (changing) return
    setChanging(true)
    try {
      await api.assistantUndoBundle(token.undo_id)
      if (!aliveRef.current) return
      notifyCalendarChanged()
      const cal = await api.assistantCalendar()
      if (!aliveRef.current) return
      setNextEvent(partnerSchedule(cal.events ?? [], proactiveMessage))
      setUndoTokens(cal.undo_tokens ?? [])
      toast(t('inbox.saved'), 'success')
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setChanging(false)
    }
  }

  async function triggerScan() {
    if (scanning) return
    setScanning(true)
    try {
      const res = await api.assistantSensoryScan()
      if (!aliveRef.current) return
      const next = await api.assistantPulse().catch(() => null)
      if (aliveRef.current && next) setPulse(next)
      toast(t('partner.scanDone', { n: res.cards_created ?? 0 }), 'success')
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setScanning(false)
    }
  }

  const pendingCards = pulse?.cards?.length ?? 0
  const openCommitments = pulse?.commitments?.length ?? 0
  const prefConflicts = pulse?.preference_conflicts?.length ?? 0
  const activeIntents = (pulse?.intents ?? []).filter((it) => it.status === 'active' || it.status === 'advancing' || it.status === 'review_due').length
  const pendingProposals = activeIntents + (pulse?.collider_proposals?.filter((p) => p.status === 'pending' || p.status === 'pushed').length ?? 0) + (pulse?.subplans?.length ?? 0)
  const dueReminders = pulse?.reminders?.length ?? 0
  const topEmotion = (pulse?.innerlife ?? []).find((em) => em.enabled && em.level >= 0.25)
  const stage = pulse?.relationship_stage
  const hasActionablePulse =
    pendingCards > 0 || openCommitments > 0 || prefConflicts > 0 || pendingProposals > 0 || dueReminders > 0

  const letterCat = proactiveMessage?.category || (proactiveMessage?.source_name ? 'peer_note' : '')
  const letterIcon: IconName = (letterCat && CATEGORY_ICON[letterCat]) || 'bell'
  const letterTime = relativeTimeLabel(proactiveMessage?.ts)
  const letterUrgent = proactiveMessage?.urgency === 'urgent'
  const otherUnread = proactiveMessages.filter((m) => m !== proactiveMessage)
  const contextualReplies =
    proactiveMessage?.suggested_replies && proactiveMessage.suggested_replies.length > 0
      ? proactiveMessage.suggested_replies
      : null

  return (
    <div class="chat-empty qp-stage" onWheel={handleWheel}>
      {hasHistory && (
        <div class="qp-top-bar">
          <button type="button" class="qp-history-btn" onClick={onRevealHistory}>
            <Icon name="arrow-up" size={12} />
            <span>{t('partner.revealHistory')}</span>
          </button>
        </div>
      )}

      {proactiveMessage ? (
        <>
          <article class={`qp-letter${letterUrgent ? ' is-urgent' : ''}`}>
            <header class="qp-letter-head">
              <div class="qp-letter-author">
                <PandaMark size={22} />
                <span class="qp-letter-name">{partnerName || 'Panda'}</span>
                <span class="qp-presence-dot" aria-hidden="true" />
                {letterCat && (
                  <span class={`qp-cat-badge is-${letterCat}`}>
                    <Icon name={letterIcon} size={11} />
                    <span>{t(`partner.cat.${letterCat}`, t('partner.cat.default'))}</span>
                  </span>
                )}
                {proactiveMessage.source_name && proactiveMessage.source_name !== 'reach-now' && (
                  <span class="qp-source-pill">
                    <Icon name="users" size={11} />
                    <span>{t('partner.from', {name: proactiveMessage.source_name})}</span>
                  </span>
                )}
              </div>
              <div class="qp-letter-meta">
                {letterTime && <span class="qp-letter-time">{letterTime}</span>}
                {partnerBio && !letterTime && (
                  <span class="qp-letter-bio" title={partnerBio}>
                    {partnerBio}
                  </span>
                )}
              </div>
            </header>

            <div class="qp-letter-body">{proactiveMessage.text}</div>

            {nextEvent?.bundle_id && (
              <div class="qp-bundle-strip">
                <span class="qp-bundle-meta">
                  <Icon name="clock" size={14} />
                  <span class="qp-bundle-title">{nextEvent.title}</span>
                </span>
                <div class="qp-bundle-actions">
                  <button
                    type="button"
                    disabled={changing}
                    class="btn small primary"
                    onClick={() => void mutateBundle(nextEvent.bundle_id, 'reschedule', 3600)}
                  >
                    {t('partner.hour')}
                  </button>
                  {nextEvent.node_kind === 'event' && (
                    <button class="btn small" type="button" disabled={changing}
                      onClick={() => void mutateBundle(nextEvent.bundle_id, 'reschedule', 3600, nextEvent.event_id)}>
                      {t('partner.mainOnly')}
                    </button>
                  )}
                  <button
                    type="button"
                    class="btn small"
                    disabled={changing}
                    onClick={() => void mutateBundle(nextEvent.bundle_id, 'cancel')}
                  >
                    {t('partner.bundleCancel')}
                  </button>
                </div>
                <small class="dim">{t('partner.keepDrafts')} · {t('partner.bundleUndoHint')}</small>
              </div>
            )}

            <footer class="qp-letter-foot">
              <div class="qp-letter-links">
                {letterCat === 'draft' && (
                  <button type="button" class="qp-action-btn" onClick={() => navigate({ view: 'inbox', tab: 'cards' })}>
                    <Icon name="file-text" size={12} />
                    <span>{t('partner.action.openDraft')}</span>
                  </button>
                )}
                {(letterCat === 'commitment' || letterCat === 'mail') && (
                  <button type="button" class="qp-action-btn" onClick={() => navigate({ view: 'inbox', tab: 'commitments' })}>
                    <Icon name="list-checks" size={12} />
                    <span>{t('partner.action.openCommitments')}</span>
                  </button>
                )}
                {letterCat === 'briefing' && onOpenBundles && (
                  <button type="button" class="qp-action-btn" onClick={onOpenBundles}>
                    <Icon name="clock" size={12} />
                    <span>{t('partner.action.openSchedule')}</span>
                  </button>
                )}
              </div>
              <div class="qp-letter-controls">
                {onSnooze && proactiveMessage.idempotency_key && (
                  <div class="qp-snooze-wrap">
                    <button
                      type="button"
                      class="qp-action-btn"
                      disabled={snoozing}
                      aria-expanded={snoozeOpen}
                      onClick={() => setSnoozeOpen((v) => !v)}
                    >
                      <Icon name="clock" size={12} />
                      <span>{t('partner.snooze.btn')}</span>
                    </button>
                    {snoozeOpen && (
                      <div class="qp-snooze-menu" role="menu">
                        <button type="button" role="menuitem" onClick={() => void handleSnooze(30)}>{t('partner.snooze.30m')}</button>
                        <button type="button" role="menuitem" onClick={() => void handleSnooze(120)}>{t('partner.snooze.2h')}</button>
                        <button type="button" role="menuitem" onClick={() => void handleSnooze(minutesUntilTomorrowMorning())}>{t('partner.snooze.tomorrow')}</button>
                      </div>
                    )}
                  </div>
                )}
                {onMarkRead && (
                  <button
                    type="button"
                    class="qp-action-btn"
                    onClick={() => onMarkRead(proactiveMessage.idempotency_key)}
                  >
                    <Icon name="check" size={12} />
                    <span>{t('partner.markRead')}</span>
                  </button>
                )}
              </div>
            </footer>
          </article>

          {onQuickReply && (
            <div class="qp-starters">
              {contextualReplies
                ? contextualReplies.map((reply) => (
                    <button
                      key={reply}
                      type="button"
                      class="qp-starter-chip"
                      onClick={() => onQuickReply(reply)}
                    >
                      <span>{reply}</span>
                    </button>
                  ))
                : QUICK_STARTERS.map((item) => (
                    <button
                      key={item.label}
                      type="button"
                      class="qp-starter-chip"
                      onClick={() => onQuickReply(t(item.label))}
                    >
                      <Icon name={item.icon} size={13} />
                      <span>{t(item.label)}</span>
                    </button>
                  ))}
            </div>
          )}

          {otherUnread.length > 0 && (
            <div class="qp-unread-stack">
              <div class="qp-unread-head">
                <span>{t('partner.unreadMore', { n: otherUnread.length })}</span>
                {onMarkRead && (
                  <button type="button" class="qp-unread-all" onClick={() => onMarkRead(undefined)}>
                    {t('partner.markAllRead')}
                  </button>
                )}
              </div>
              <div class="qp-unread-list">
                {otherUnread.slice(0, 5).map((item) => {
                  const cat = item.category || 'default'
                  const key = item.idempotency_key || item.id
                  return (
                    <button
                      key={key}
                      type="button"
                      class="qp-unread-item"
                      onClick={() => setSelectedKey(key)}
                    >
                      <span class={`qp-cat-badge is-${cat}`}>
                        <Icon name={CATEGORY_ICON[cat] ?? 'bell'} size={11} />
                        <span>{t(`partner.cat.${cat}`, t('partner.cat.default'))}</span>
                      </span>
                      <span class="qp-unread-preview">{item.text}</span>
                      {item.ts ? <span class="qp-letter-time">{relativeTimeLabel(item.ts)}</span> : null}
                    </button>
                  )
                })}
              </div>
            </div>
          )}

          <div class="qp-action-row">
            <a class="qp-action-btn" href="#/inbox">
              <Icon name="bell" size={13} />
              <span>{t('partner.inboxLink')}</span>
            </a>
          </div>
        </>
      ) : (
        <>
          <section class="qp-hero-card">
            <div class="qp-avatar-orb" aria-hidden="true">
              <PandaMark size={30} />
              <span class="qp-avatar-dot" />
            </div>

            <div class="qp-quiet-head">
              <h2 class="qp-quiet-name">{partnerName || 'Panda'}</h2>
              {stage && (
                <span class="qp-stage-pill">
                  {t(`autonomy.stage.${stage}`, stage)}
                </span>
              )}
              {topEmotion && (
                <span class="qp-stage-pill is-mood">
                  {t(`partner.emotion.${topEmotion.emotion}`, topEmotion.emotion)}
                </span>
              )}
            </div>

            {partnerBio && <p class="qp-quiet-bio">{partnerBio}</p>}

            <span class="qp-quiet-status">
              <span class="qp-presence-dot" aria-hidden="true" />
              <span>{t('partner.quietLine')}</span>
            </span>

            {nextEvent && (
              <button type="button" class="qp-next-pill" onClick={onOpenBundles}>
                <Icon name="clock" size={13} />
                <span>{nextEvent.title}</span>
                <Icon name="arrow-right" size={12} />
              </button>
            )}

            {hasActionablePulse && (
              <div class="qp-pulse-strip" role="group" aria-label={t('partner.pulseAria')}>
                {pendingCards > 0 && (
                  <button type="button" class="qp-pulse-chip" onClick={() => navigate({ view: 'inbox', tab: 'cards' })}>
                    <Icon name="sparkles" size={11} />
                    <span>{t('partner.pulseCards', { n: pendingCards })}</span>
                  </button>
                )}
                {openCommitments > 0 && (
                  <button type="button" class="qp-pulse-chip" onClick={() => navigate({ view: 'inbox', tab: 'commitments' })}>
                    <Icon name="list-checks" size={11} />
                    <span>{t('partner.pulseCommitments', { n: openCommitments })}</span>
                  </button>
                )}
                {prefConflicts > 0 && (
                  <button type="button" class="qp-pulse-chip is-warn" onClick={() => navigate({ view: 'memory' })}>
                    <Icon name="alert" size={11} />
                    <span>{t('partner.pulseConflicts', { n: prefConflicts })}</span>
                  </button>
                )}
                {pendingProposals > 0 && (
                  <button type="button" class="qp-pulse-chip" onClick={() => navigate({ view: 'inbox', tab: 'proposals' })}>
                    <Icon name="orbit" size={11} />
                    <span>{t('partner.pulseIntents', { n: pendingProposals })}</span>
                  </button>
                )}
                {dueReminders > 0 && (
                  <button type="button" class="qp-pulse-chip" onClick={onOpenBundles}>
                    <Icon name="clock" size={11} />
                    <span>{t('partner.pulseReminders', { n: dueReminders })}</span>
                  </button>
                )}
              </div>
            )}

            {pulse?.weekly_notice && (
              <p class="qp-weekly-notice">{pulse.weekly_notice}</p>
            )}

            <div class="qp-action-row">
              <button
                type="button"
                class="qp-action-btn"
                disabled={scanning}
                onClick={() => void triggerScan()}
              >
                <Icon name="refresh" size={13} class={scanning ? 'qp-spin' : undefined} />
                <span>{scanning ? t('common.loading') : t('partner.scanNow')}</span>
              </button>
              <a class="qp-action-btn" href="#/inbox">
                <Icon name="bell" size={13} />
                <span>{t('partner.inboxLink')}</span>
              </a>
            </div>
          </section>

          {onQuickReply && (
            <div class="qp-starters">
              {QUICK_STARTERS.map((item) => (
                <button
                  key={item.label}
                  type="button"
                  class="qp-starter-chip"
                  onClick={() => onQuickReply(t(item.label))}
                >
                  <Icon name={item.icon} size={13} />
                  <span>{t(item.label)}</span>
                </button>
              ))}
            </div>
          )}
        </>
      )}

      {undoTokens.length > 0 && (
        <div class="qp-undo-list">
          {undoTokens.map((token) => (
            <div class="qp-undo-bar" key={token.undo_id}>
              <span>{t('partner.bundleUndoHint')}</span>
              <button type="button" class="btn small primary" disabled={changing} onClick={() => void undoBundle(token)}>
                {t('partner.bundleUndo')}
              </button>
            </div>
          ))}
        </div>
      )}
    </div>
  )
}
