// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import { api, clearDeviceToken, currentDeviceToken, setDeviceToken } from '../api/client'
import { t } from '../i18n'
import { restartEventBus, useLocaleRerender } from '../hooks'
import { toast, toastError } from '../components/toast'
import { Icon } from '../components/icons'

/** Console device pairing for a LAN-exposed panel.
 *
 *  A panel bound to a non-loopback address requires a per-device session token
 *  on every /api/* call (X-Device-Token). The token is minted over loopback
 *  with a 6-digit code and claimed from the LAN terminal, so this panel has two
 *  jobs: on the brain machine, mint and show the code; on the remote terminal,
 *  claim a code and persist the device token. Once paired, list the terminals
 *  and revoke one without rotating the shared panel token. */
export function DevicePairCard() {
  useLocaleRerender()
  const [code, setCode] = useState('')
  const [expiresAt, setExpiresAt] = useState(0)
  const [claimCode, setClaimCode] = useState('')
  const [label, setLabel] = useState('')
  const [devices, setDevices] = useState<Array<{ session_id: string; label: string; peer_addr: string; created_at: number; revoked: boolean }>>([])
  const [paired, setPaired] = useState(false)
  const [busy, setBusy] = useState('')
  const [error, setError] = useState('')
  const alive = useRef(true)

  async function load() {
    setPaired(currentDeviceToken() !== '')
    try {
      const res = await api.listDevices()
      if (alive.current) setDevices(res.devices ?? [])
    } catch {
      // 401 here can be the device gate itself; the pairing form still works
    }
  }

  useEffect(() => {
    alive.current = true
    void load()
    return () => { alive.current = false }
  }, [])

  async function mint() {
    setBusy('mint')
    setError('')
    try {
      const res = await api.createDevicePair()
      if (!alive.current) return
      setCode(res.code)
      setExpiresAt(res.expires_at)
    } catch (err) {
      if (alive.current) setError(err instanceof Error ? err.message : String(err))
    } finally {
      if (alive.current) setBusy('')
    }
  }

  async function claim(e: Event) {
    e.preventDefault()
    const clean = claimCode.trim()
    if (clean.length !== 6) return
    setBusy('claim')
    setError('')
    try {
      const res = await api.claimDevicePair(clean, label.trim() || undefined)
      if (!alive.current) return
      setDeviceToken(res.token)
      restartEventBus()
      setPaired(true)
      setClaimCode('')
      setLabel('')
      toast(t('devices.pairedOk'), 'success')
      await load()
    } catch (err) {
      if (alive.current) setError(err instanceof Error ? err.message : String(err))
    } finally {
      if (alive.current) setBusy('')
    }
  }

  async function revoke(id: string) {
    setBusy(id)
    try {
      await api.revokeDevice(id)
      if (alive.current) await load()
    } catch (err) {
      if (alive.current) toastError(err)
    } finally {
      if (alive.current) setBusy('')
    }
  }

  function forget() {
    clearDeviceToken()
    setPaired(false)
    toast(t('devices.forgot'), 'info')
  }

  return (
    <div class="detail-block">
      <h2 class="block-title">{t('devices.title')}</h2>
      <p class="dim">{t('devices.hint')}</p>
      <div class="card memory-card" style="padding:14px;display:grid;gap:12px">
        <div style="display:flex;gap:10px;align-items:center;flex-wrap:wrap">
          <span class="dim">{t('devices.status')}:</span>
          <strong>{paired ? t('devices.paired') : t('devices.unpaired')}</strong>
          {paired && (
            <button type="button" class="btn small" onClick={forget}>{t('devices.forget')}</button>
          )}
        </div>
        {!paired && (
          <form style="display:flex;gap:8px;align-items:end;flex-wrap:wrap" onSubmit={claim}>
            <label style="display:grid;gap:4px">
              <span class="dim">{t('devices.codeLabel')}</span>
              <input class="input" inputmode="numeric" maxlength={6} value={claimCode}
                onInput={(e) => setClaimCode((e.target as HTMLInputElement).value)} />
            </label>
            <label style="display:grid;gap:4px">
              <span class="dim">{t('devices.labelLabel')}</span>
              <input class="input" value={label}
                onInput={(e) => setLabel((e.target as HTMLInputElement).value)} />
            </label>
            <button type="submit" class="btn primary small" disabled={busy !== '' || claimCode.trim().length !== 6}>
              {t('devices.claim')}
            </button>
          </form>
        )}
        <div style="display:flex;gap:8px;align-items:center;flex-wrap:wrap">
          <button type="button" class="btn small" disabled={busy === 'mint'} onClick={() => void mint()}>
            <Icon name="shield" size={14} /> {t('devices.mint')}
          </button>
          {code && (
            <span class="pair-code-chip mono" title={t('devices.codeLabel')}>
              {code}{expiresAt ? ' · ' + new Date(expiresAt * 1000).toLocaleTimeString() : ''}
            </span>
          )}
        </div>
        {error && <p class="gate-error">{error}</p>}
        {devices.length > 0 && (
          <div>
            <span class="dim">{t('devices.listTitle')}</span>
            <ul style="list-style:none;padding:0;margin:6px 0 0;display:grid;gap:4px">
              {devices.map((d) => (
                <li key={d.session_id} style="display:flex;gap:8px;align-items:center;justify-content:space-between">
                  <span class="mono" style="font-size:12px">
                    {d.label} · {d.peer_addr}{d.revoked ? ' · ' + t('devices.revoked') : ''}
                  </span>
                  {!d.revoked && (
                    <button type="button" class="btn small" disabled={busy === d.session_id} onClick={() => void revoke(d.session_id)}>
                      {t('devices.revoke')}
                    </button>
                  )}
                </li>
              ))}
            </ul>
          </div>
        )}
      </div>
    </div>
  )
}
