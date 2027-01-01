// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import { api, type MeshInfo } from '../api/client.ts'
import { useLocaleRerender, useVisibleInterval } from '../hooks.ts'
import { t } from '../i18n/index.ts'
import { formatBytes, meshAgeSec, meshRestarted, punchRate } from './system-mesh.ts'

/** Mesh counters as the node-row owner published them (GET /api/self → mesh).
 *
 *  The counters live in the daemon's memory and the console is a separate
 *  process, so three states have to read differently: no owner has ever
 *  published (nothing to show, and certainly not zeros), the owner is gone
 *  (stale, with the age of the last observation), and the owner restarted
 *  (counters since the restart, with the previous run's totals beside them).
 *  Collapsing any two of those into "0" is the failure this card exists to
 *  avoid. */
export function MeshCard() {
  useLocaleRerender()
  const [mesh, setMesh] = useState<MeshInfo | null | undefined>(undefined)
  const [restartedAt, setRestartedAt] = useState('')
  const lastEpoch = useRef('')

  async function load() {
    try {
      const self = await api.self()
      const next = self.mesh ?? null
      if (next) {
        if (meshRestarted(next.epoch, lastEpoch.current)) {
          setRestartedAt(new Date(next.started_at * 1000).toLocaleString())
        }
        lastEpoch.current = next.epoch
      }
      setMesh(next)
    } catch {
      // A failed poll leaves the last snapshot on screen; the age line below
      // already says how old it is.
    }
  }

  useEffect(() => {
    void load()
  }, [])
  useVisibleInterval(load, 5000)

  if (mesh === undefined) return null
  if (mesh === null) {
    return (
      <div class="detail-block">
        <h2 class="block-title">{t('system.meshTitle')}</h2>
        <p class="dim">{t('system.meshNone')}</p>
      </div>
    )
  }

  const c = mesh.counters
  const rate = punchRate(c)
  const rows: Array<[string, string]> = [
    [t('system.meshRelayTx'), formatBytes(c.transit_bytes_tx)],
    [t('system.meshRelayRx'), formatBytes(c.transit_bytes_rx)],
    [t('system.meshRelayed'), String(c.transit_relayed)],
    [t('system.meshRefused'), String(c.transit_refused)],
    [t('system.meshDirIn'), String(c.dir_rows_in)],
    [t('system.meshDirOut'), String(c.dir_rows_out)],
    [t('system.meshDirPulls'), String(c.dir_pulls)],
    [t('system.meshPunchAttempts'), String(c.punch_attempts)],
    [t('system.meshPunchSuccess'), rate === null ? '—' : `${Math.round(rate * 100)}%`],
    [t('system.meshDialOk'), String(c.dial_check_ok)],
    [t('system.meshDialFail'), String(c.dial_check_fail)],
  ]
  const age = meshAgeSec(mesh.observed_at, Math.floor(Date.now() / 1000))
  return (
    <div class="detail-block">
      <h2 class="block-title">{t('system.meshTitle')}</h2>
      {restartedAt && <p class="hint">{t('system.meshRestarted', { t: restartedAt })}</p>}
      {mesh.previous && (
        <p class="dim">
          {t('system.meshPrevious', {
            t: new Date(mesh.previous.observed_at * 1000).toLocaleString(),
            tx: formatBytes(mesh.previous.counters.transit_bytes_tx),
            rx: formatBytes(mesh.previous.counters.transit_bytes_rx),
          })}
        </p>
      )}
      <dl class="ctx-grid">
        {rows.map(([k, v]) => (
          <div key={k} class="ctx-row">
            <dt class="dim">{k}</dt>
            <dd class="mono ctx-val">{v}</dd>
          </div>
        ))}
      </dl>
      <p class={mesh.stale ? 'gate-error' : 'dim'}>{t('system.meshObserved', { n: age })}</p>
      {mesh.stale && <p class="gate-error">{t('system.meshStale')}</p>}
    </div>
  )
}
