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

/** Quiet Presence & Proactive Arrival surface for the pinned primary_partner chat:
 *  - unread == 0: minimal PandaMark + quiet status line + next schedule capsule +
 *    damped scroll-up reveal (zero history DOM nodes until revealed).
 *  - unread >= 1: paper-reading proactive message with source attribution +
 *    inline bundle action strip + 24h undo hint. */
export function QuietPresenceView({
  partnerName,
  partnerBio,
  proactiveMessage,
  hasHistory,
  onRevealHistory,
  onOpenBundles,
  onQuickReply,
}: {
  partnerName?: string
  partnerBio?: string
  proactiveMessage?: QuietPresenceTurn | null
  hasHistory?: boolean
  onRevealHistory(): void
  onOpenBundles?: () => void
  onQuickReply?: (text: string) => void
}) {
  const [damping, setDamping] = useState<ScrollDampingState>({ consecutiveUpCount: 0, revealed: false })
  const [nextEvent, setNextEvent] = useState<CalendarEventItem | null>(null)
  const [changing, setChanging] = useState(false)
  const [scanning, setScanning] = useState(false)
  const [pulse, setPulse] = useState<AssistantPulse | null>(null)
  const [undoTokens, setUndoTokens] = useState<CalendarUndoToken[]>([])
  const aliveRef = useAliveRef()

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

  return (
    <div class="chat-empty qp-stage" onWheel={handleWheel}>
      {hasHistory && (
        <button type="button" class="qp-history-btn" onClick={onRevealHistory}>
          <Icon name="arrow-up" size={12} />
          <span>{t('partner.revealHistory')}</span>
        </button>
      )}

      {proactiveMessage ? (
        <>
          <article class="qp-letter">
            <header class="qp-letter-head">
              <div class="qp-letter-author">
                <PandaMark size={22} />
                <span class="qp-letter-name">{partnerName || 'Panda'}</span>
                <span class="qp-presence-dot" aria-hidden="true" />
                {proactiveMessage.source_name && (
                  <span class="qp-source-pill">
                    <Icon name="users" size={11} />
                    <span>{t('partner.from', {name: proactiveMessage.source_name})}</span>
                  </span>
                )}
              </div>
              {partnerBio && (
                <span class="qp-letter-bio" title={partnerBio}>
                  {partnerBio}
                </span>
              )}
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
          </article>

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
      ) : (
        <div class="qp-quiet">
          <PandaMark size={42} />
          <div class="qp-quiet-name">{partnerName || 'Panda'}</div>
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
          {(pendingCards > 0 || openCommitments > 0 || prefConflicts > 0 || pendingProposals > 0 || dueReminders > 0 || topEmotion || stage) && (
            <div class="qp-pulse-strip" role="group" aria-label={t('partner.pulseAria')}>
              {stage && (
                <span class="qp-pulse-chip is-stage">
                  {t(`autonomy.stage.${stage}`, stage)}
                </span>
              )}
              {topEmotion && (
                <span class="qp-pulse-chip is-mood">
                  {t(`partner.emotion.${topEmotion.emotion}`, topEmotion.emotion)}
                </span>
              )}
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
          <div class="qp-quick-bar">
            {pulse?.weekly_notice && (
              <p class="qp-weekly-notice">{pulse.weekly_notice}</p>
            )}
            <button type="button" class="btn small ghost" disabled={scanning} onClick={() => void triggerScan()}>
              <Icon name="refresh" size={12} class={scanning ? 'qp-spin' : undefined} />
              <span>{scanning ? t('common.loading') : t('partner.scanNow')}</span>
            </button>
          </div>
        </div>
      )}

      <a class="qp-inbox-link" href="#/inbox">
        <Icon name="bell" size={12} />
        <span>{t('partner.inboxLink')}</span>
      </a>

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
