// SPDX-License-Identifier: AGPL-3.0-or-later

import type { TaskEvent } from '../api/client'

type Transfer = {
  ts: number
  reason: 'manual' | 'stalled' | 'route' | 'device'
  from: string
  to: string
  files: string[]
  missing: string[]
  partial: boolean
  checks: { command: string; failed: boolean }[]
}

const names = /^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,63}$/
const commands = /^(go (test|vet|build)|(npm|pnpm|yarn) test|(cargo|make) (test|build)|pytest)$/

/** Whitelist recorded facts. Raw provider errors, model responses and command
 * arguments never belong in the transfer summary. An old routing event may
 * predate checkpoints and have neither files nor a lease identity. */
export function taskHandoffs(events: TaskEvent[] = []): Transfer[] {
  const transfers: Transfer[] = []
  for (const event of events) {
    if (event.type !== 'agent_fallback' && event.type !== 'retry') continue
    let row
    try { row = JSON.parse(event.data) } catch { continue }
    if (!row || typeof row !== 'object') continue
    const common = { ts: event.ts, files: [], missing: [], checks: [], partial: false }
    if (event.type === 'retry') {
      if (row.reason !== 'user_device_handoff' || !row.attempt_id || typeof row.target !== 'string') continue
      const device = row.target.split('@')[0]?.trim()
      if (device && device.length <= 80) transfers.push({ ...common, reason: 'device', from: '', to: device })
      continue
    }
    if (typeof row.from !== 'string' || typeof row.to !== 'string' ||
        !names.test(row.from) || !names.test(row.to) || row.from === row.to) continue
    const transfer: Transfer = { ...common, from: row.from, to: row.to, reason: 'route' }
    if (row.attempt_id && row.executor_id && ['user_handoff', 'stagnation'].includes(row.reason)) {
      transfer.reason = row.reason === 'stagnation' ? 'stalled' : 'manual'
      if (Array.isArray(row.files_changed)) {
        transfer.files = row.files_changed.filter((file: unknown): file is string =>
          typeof file === 'string' && file.length <= 240 && file.length > 0 &&
          !/(^|\/)\.|[\\:\r\n]|^\//.test(file)).slice(0, 32)
      }
      transfer.partial = row.files_truncated === true
      transfer.missing = transfer.files.filter(file => Array.isArray(row.missing) && row.missing.includes(file))
      if (Array.isArray(row.checks)) {
        for (const check of row.checks.slice(-8)) {
          if (typeof check?.command === 'string' && commands.test(check.command) && typeof check.failed === 'boolean') {
            transfer.checks.push({ command: check.command, failed: check.failed })
          }
        }
      }
    }
    transfers.push(transfer)
  }
  return transfers
}
