// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import { api, type Session } from '../api/client'
import { PandaMark } from '../brand/panda'
import { Icon, type IconName } from './icons'
import { toastError } from './toast'
import { busSubscribeChange, useLocaleRerender } from '../hooks'
import { t } from '../i18n'
import { activeUnreadProactiveTurns, type QuietPresenceTurn } from '../views/sessions/quiet-presence'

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

interface KnockPayload {
  sessionId: string
  partnerName: string
  turn: QuietPresenceTurn
}

const AUTO_HIDE_MS = 12_000

/** Gentle paper knock card that appears bottom-right when Panda initiates a
 *  non-quiet message while the user is working on another console page. */
export function PartnerKnockToast({
  activeView,
  activeSessionId,
  onOpenPartner,
}: {
  activeView: string
  activeSessionId: string | null
  onOpenPartner(sessionId: string): void
}) {
  const [knock, setKnock] = useState<KnockPayload | null>(null)
  const [hovered, setHovered] = useState(false)
  const [busy, setBusy] = useState(false)
  const seenKeysRef = useRef<Set<string>>(new Set())
  const initializedRef = useRef(false)
  const partnerIdRef = useRef<string | null>(null)
  const viewRef = useRef({ activeView, activeSessionId })
  viewRef.current = { activeView, activeSessionId }

  useLocaleRerender()

  useEffect(() => {
    let lastFP: string | undefined
    let disposed = false

    const check = () => {
      api.sessions().then((list: Session[]) => {
        if (disposed) return
        const partner = list.find((s) => s.kind === 'primary_partner')
        if (!partner) return
        partnerIdRef.current = partner.id
        const unread = partner.unread_count ?? 0
        if (unread <= 0) {
          initializedRef.current = true
          return
        }
        return api.session(partner.id).then((full) => {
          if (disposed) return
          const turns: QuietPresenceTurn[] = (full.turns ?? []).map((turn, idx) => ({
            id: turn.idempotency_key || `t-${idx}`,
            role: turn.role,
            text: turn.text,
            idempotency_key: turn.idempotency_key,
            source_name: turn.source_name,
            ref: turn.ref,
            urgency: turn.urgency,
            category: turn.category,
            suggested_replies: turn.suggested_replies,
            snoozed_until: turn.snoozed_until,
            ts: turn.ts,
          }))
          const pending = activeUnreadProactiveTurns(turns, full.unread_count ?? 0)
          if (!initializedRef.current) {
            // Do not retroactively pop old unread messages on initial page load.
            for (const item of pending) {
              if (item.idempotency_key) seenKeysRef.current.add(item.idempotency_key)
            }
            initializedRef.current = true
            return
          }
          const newest = pending.find((item) => {
            const k = item.idempotency_key
            if (!k || seenKeysRef.current.has(k)) return false
            // Quiet arrivals stay silently inside the partner page & inbox.
            return item.urgency !== 'quiet'
          })
          if (!newest || !newest.idempotency_key) return
          seenKeysRef.current.add(newest.idempotency_key)
          const cur = viewRef.current
          if (cur.activeView === 'sessions' && cur.activeSessionId === full.id) return
          setKnock({
            sessionId: full.id,
            partnerName: full.title || 'Panda',
            turn: newest,
          })
        })
      }).catch(() => {})
    }

    check()
    const unsub = busSubscribeChange((ev) => {
      const reconnect = ev.kinds.includes('reconnect')
      if (!reconnect && ev.sessionFP === lastFP) return
      lastFP = ev.sessionFP
      check()
    })
    return () => {
      disposed = true
      unsub()
    }
  }, [])

  // Dismiss automatically if the user switches into the partner thread directly.
  useEffect(() => {
    if (knock && activeView === 'sessions' && activeSessionId === knock.sessionId) {
      setKnock(null)
    }
  }, [activeView, activeSessionId, knock])

  // Gentle auto-hide after 12s (paused while hovering).
  useEffect(() => {
    if (!knock || hovered || busy) return
    const timer = window.setTimeout(() => setKnock(null), AUTO_HIDE_MS)
    return () => window.clearTimeout(timer)
  }, [knock, hovered, busy])

  if (!knock) return null
  const cat = knock.turn.category || 'test'
  const icon = CATEGORY_ICON[cat] ?? 'bell'
  const isUrgent = knock.turn.urgency === 'urgent'

  async function snooze() {
    if (!knock || !knock.turn.idempotency_key || busy) return
    setBusy(true)
    try {
      await api.assistantSnoozePartnerTurn(knock.sessionId, knock.turn.idempotency_key, 30)
      setKnock(null)
    } catch (err) {
      toastError(err)
    } finally {
      setBusy(false)
    }
  }

  return (
    <aside
      class={`partner-knock${isUrgent ? ' is-urgent' : ''}`}
      role="status"
      aria-live="polite"
      onMouseEnter={() => setHovered(true)}
      onMouseLeave={() => setHovered(false)}
    >
      <div class="partner-knock-head">
        <span class="partner-knock-orb" aria-hidden="true">
          <PandaMark size={18} />
        </span>
        <span class="partner-knock-name">{knock.partnerName}</span>
        <span class={`qp-cat-badge is-${cat}`}>
          <Icon name={icon} size={11} />
          <span>{t(`partner.cat.${cat}`, t('partner.cat.default'))}</span>
        </span>
        <button
          type="button"
          class="partner-knock-close"
          aria-label={t('common.close')}
          onClick={() => setKnock(null)}
        >
          <Icon name="x" size={13} />
        </button>
      </div>
      <p class="partner-knock-text">{knock.turn.text}</p>
      <div class="partner-knock-actions">
        <button
          type="button"
          class="btn small primary"
          onClick={() => {
            const sid = knock.sessionId
            setKnock(null)
            onOpenPartner(sid)
          }}
        >
          {t('partner.knock.open')}
        </button>
        <button
          type="button"
          class="btn small ghost"
          disabled={busy}
          onClick={() => void snooze()}
        >
          {t('partner.snooze.30m')}
        </button>
        <button
          type="button"
          class="btn small ghost"
          onClick={() => setKnock(null)}
        >
          {t('partner.knock.dismiss')}
        </button>
      </div>
    </aside>
  )
}
