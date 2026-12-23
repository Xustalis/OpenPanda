// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type AutonomyPolicy } from '../api/client'
import { useLocaleRerender } from '../hooks'
import { t } from '../i18n'
import { toast, toastError } from './toast'

const INVITE_KEY = 'openpanda.autonomy.invite.v1'

/** The single explicit invitation to let Panda reach out on its own.
 *
 *  Autonomy defaults to the light cadence, so this card only appears for a
 *  configuration that explicitly set tempo to off after a model is
 *  configured. It asks exactly once: "enable" turns the light cadence on
 *  (key-schedule prep + ephemeral check-ins, capped at 50k tokens/day,
 *  2 contacts/day, pausable at any time); "not now" never asks again in this
 *  browser. */
export function AutonomyInvite({ visible }: { visible: boolean }) {
  useLocaleRerender()
  const [show, setShow] = useState(false)
  const [saving, setSaving] = useState(false)

  useEffect(() => {
    if (!visible) return
    try {
      if (localStorage.getItem(INVITE_KEY)) return
    } catch {
      return
    }
    let alive = true
    api.assistantAutonomy()
      .then((meta) => {
        if (!alive) return
        if (meta.tempo === 'off' && meta.models.length > 0) setShow(true)
      })
      .catch(() => {})
    return () => { alive = false }
  }, [visible])

  function remember(value: 'accepted' | 'dismissed') {
    try {
      localStorage.setItem(INVITE_KEY, value)
    } catch {
      /* private mode: hide for this page load only */
    }
    setShow(false)
  }

  async function accept() {
    if (saving) return
    setSaving(true)
    try {
      const meta = await api.assistantAutonomy()
      if (meta.tempo !== 'off') {
        // User already enabled autonomy elsewhere; never downgrade it.
        remember('accepted')
        return
      }
      const base: AutonomyPolicy = meta.policy ?? {
        tempo: 'off',
        capabilities: { sensing: true, thinking: true, sandbox: false, research: false },
        active_hours: '',
        daily_budget_tier: 'standard',
        daily_budget: 200000,
        model_strategy: 'auto',
        external_actions: false,
      }
      await api.assistantSaveAutonomy({
        policy: {
          ...base,
          tempo: 'light',
          capabilities: { sensing: true, thinking: false, sandbox: false, research: false },
          daily_budget_tier: 'low',
          daily_budget: 50000,
        },
      })
      remember('accepted')
      toast(t('autonomy.inviteAccepted'), 'success')
    } catch (err) {
      // Do not permanently suppress the invite on transient save errors.
      toastError(err)
    } finally {
      setSaving(false)
    }
  }

  if (!show) return null
  return (
    <div class="autonomy-invite" role="status">
      <div class="autonomy-invite-text">
        <strong>{t('autonomy.inviteTitle')}</strong>
        <p>{t('autonomy.inviteBody')}</p>
      </div>
      <div class="autonomy-invite-actions">
        <button type="button" class="btn small primary" disabled={saving} onClick={() => void accept()}>
          {t('autonomy.inviteAccept')}
        </button>
        <button type="button" class="btn small ghost" disabled={saving} onClick={() => remember('dismissed')}>
          {t('autonomy.inviteDismiss')}
        </button>
      </div>
    </div>
  )
}
