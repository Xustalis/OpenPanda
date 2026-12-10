// SPDX-License-Identifier: AGPL-3.0-or-later

import { useState } from 'preact/hooks'
import { api, type OperationActivity } from '../api/client'
import { t } from '../i18n'
import { Icon } from './icons'
import { toastError } from './toast'
import { memoryChanges, plainEntry, withoutEntry, type MemoryChange } from './memory-notes'

/** Quiet inline pills rendered at the foot of an assistant reply whenever the
 *  turn wrote, updated, or removed durable memory. Every added memory carries
 *  a one-click Undo that removes it from both Hermes and the indexed store. */
export function TurnMemoryNotes({ activities }: { activities?: OperationActivity[] }) {
  const changes = memoryChanges(activities)
  const [undone, setUndone] = useState<Record<string, boolean>>({})
  const [busyId, setBusyId] = useState<string | null>(null)

  if (changes.length === 0) return null

  async function undo(change: MemoryChange) {
    if (!change.undo || busyId) return
    setBusyId(change.id)
    try {
      const { file, entry } = change.undo
      const cur = await api.memory()
      const raw = file === 'user' ? cur.user : cur.memory
      const next = withoutEntry(raw, entry)
      if (next !== null) {
        await api.saveMemory(file, next, cur.versions[file])
      }
      // Also remove the mirrored SQLite fact so search and overview stay in sync.
      const needle = plainEntry(entry).toLowerCase()
      if (needle) {
        const listed = await api.assistantMemoryFacts().catch(() => null)
        for (const f of listed?.facts ?? []) {
          if (f.content.toLowerCase().includes(needle)) {
            await api.assistantDeleteFact(f.fact_id).catch(() => {})
          }
        }
      }
      setUndone((prev) => ({ ...prev, [change.id]: true }))
    } catch (err) {
      toastError(err)
    } finally {
      setBusyId(null)
    }
  }

  return (
    <div class="turn-memory-notes" role="status">
      {changes.map((c) => {
        const isUndone = !!undone[c.id]
        const label = isUndone
          ? t('memory.inlineUndone')
          : c.verb === 'add'
            ? t('memory.inlineAdded')
            : c.verb === 'replace'
              ? t('memory.inlineUpdated')
              : t('memory.inlineRemoved')
        return (
          <span key={c.id} class={`turn-memory-pill${isUndone ? ' is-undone' : ''}`}>
            <Icon name="lightbulb" size={12} />
            <span class="turn-memory-label">{label}</span>
            <span class="turn-memory-text" title={c.text}>{c.text}</span>
            {c.undo && !isUndone && (
              <button
                type="button"
                class="turn-memory-undo"
                disabled={busyId === c.id}
                onClick={() => void undo(c)}
              >
                {t('memory.inlineUndo')}
              </button>
            )}
          </span>
        )
      })}
    </div>
  )
}
