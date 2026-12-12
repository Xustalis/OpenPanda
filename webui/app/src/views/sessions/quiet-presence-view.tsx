// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type CalendarEventItem } from '../../api/client'
import { PandaMark } from '../../brand/panda'
import { t } from '../../i18n'
import { toast, toastError } from '../../components/toast'
import {
  stepScrollDamping,
  type QuietPresenceTurn,
  type ScrollDampingState,
} from './quiet-presence'

/** Quiet Presence & Proactive Arrival surface for the pinned primary_partner chat:
 *  - unread == 0: minimal PandaMark + quiet status line + next schedule capsule +
 *    damped scroll-up reveal (zero history DOM nodes until revealed).
 *  - unread == 1: paper-reading proactive message with source attribution +
 *    inline bundle action strip + 24h undo hint. */
export function QuietPresenceView({
  partnerName,
  proactiveMessage,
  onRevealHistory,
  onOpenBundles,
}: {
  partnerName?: string
  proactiveMessage?: QuietPresenceTurn | null
  onRevealHistory(): void
  onOpenBundles?: () => void
}) {
  const [damping, setDamping] = useState<ScrollDampingState>({ consecutiveUpCount: 0, revealed: false })
  const [nextEvent, setNextEvent] = useState<CalendarEventItem | null>(null)
  const [undoId, setUndoId] = useState<string | null>(null)

  useEffect(() => {
    api.assistantCalendar()
      .then((res) => {
        const active = (res.events ?? []).filter((e) => e.status === 'active')
        setNextEvent(active[0] ?? null)
      })
      .catch(() => {})
  }, [])

  function handleWheel(e: WheelEvent) {
    if (e.deltaY >= 0) return
    const next = stepScrollDamping(damping, Math.abs(e.deltaY))
    setDamping(next)
    if (next.revealed) {
      onRevealHistory()
    }
  }

  async function cancelBundle(bundleId: string) {
    try {
      const res = await api.assistantMutateBundle(bundleId, 'cancel')
      setUndoId(res.receipt.undo_id ?? null)
      setNextEvent(null)
      toast(t('partner.bundleUndoHint'), 'success')
    } catch (err) {
      toastError(err)
    }
  }

  async function undoBundle() {
    if (!undoId) return
    try {
      await api.assistantUndoBundle(undoId)
      setUndoId(null)
      const cal = await api.assistantCalendar()
      setNextEvent((cal.events ?? []).find((e) => e.status === 'active') ?? null)
      toast(t('inbox.saved'), 'success')
    } catch (err) {
      toastError(err)
    }
  }

  return (
    <div
      class="chat-empty"
      onWheel={handleWheel}
      style="display:flex;flex-direction:column;align-items:center;justify-content:center;gap:16px;padding:32px 24px;"
    >
      <button
        type="button"
        class="btn small"
        style="opacity:0.7;font-size:12px;"
        onClick={onRevealHistory}
      >
        {t('partner.revealHistory')}
      </button>

      {proactiveMessage ? (
        <article
          class="card"
          style="max-width:600px;width:100%;padding:20px 24px;border:1px solid var(--line);background:var(--bg);text-align:left;"
        >
          {proactiveMessage.source_name && (
            <div class="dim" style="font-size:12px;margin-bottom:8px;">
              {partnerName || 'Panda'} · 听「{proactiveMessage.source_name}」说
            </div>
          )}
          <div style="font-size:15px;line-height:1.7;white-space:pre-wrap;">{proactiveMessage.text}</div>
          {nextEvent?.bundle_id && (
            <div style="display:flex;align-items:center;justify-content:space-between;gap:10px;margin-top:14px;padding-top:12px;border-top:1px solid var(--line);">
              <span class="dim" style="font-size:12px;">
                {nextEvent.title} · {t('partner.bundleUndoHint')}
              </span>
              <button
                type="button"
                class="btn small primary"
                onClick={() => void cancelBundle(nextEvent.bundle_id)}
              >
                {t('partner.bundleCancel')}
              </button>
            </div>
          )}
        </article>
      ) : (
        <div style="display:flex;flex-direction:column;align-items:center;gap:10px;text-align:center;">
          <PandaMark size={40} />
          <div style="font-size:15px;font-weight:500;">{partnerName || 'Panda'}</div>
          <p class="dim" style="margin:0;font-size:13px;">{t('partner.quietLine')}</p>
          {nextEvent && (
            <button
              type="button"
              class="btn small"
              style="margin-top:6px;border-radius:999px;"
              onClick={onOpenBundles}
            >
              {nextEvent.title}
            </button>
          )}
        </div>
      )}

      {undoId && (
        <div style="display:flex;align-items:center;gap:8px;font-size:12px;">
          <span class="dim">{t('partner.bundleUndoHint')}</span>
          <button type="button" class="btn small" onClick={() => void undoBundle()}>
            {t('partner.bundleUndo')}
          </button>
        </div>
      )}
    </div>
  )
}
