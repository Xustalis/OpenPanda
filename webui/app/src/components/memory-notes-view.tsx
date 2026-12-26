// SPDX-License-Identifier: AGPL-3.0-or-later

import { useState } from 'preact/hooks'
import { api, type OperationActivity } from '../api/client'
import { useLocaleRerender } from '../hooks'
import { t } from '../i18n'
import { Icon } from './icons'
import { toastError } from './toast'
import { memoryChanges, plainEntry, withoutEntry, type MemoryChange } from './memory-notes'

/** Quiet inline pills rendered at the foot of an assistant reply whenever the
 *  turn wrote, updated, or removed durable memory. Every added memory carries
 *  a one-click Undo that removes it from both Hermes and the indexed store. */
export function TurnMemoryNotes({ activities }: { activities?: OperationActivity[] }) {
  useLocaleRerender()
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
      let removedAny = false
      if (next !== null) {
        await api.saveMemory(file, next, cur.versions[file])
        removedAny = true
      }
      // Remove only exact normalized matches from the indexed store so short
      // terms like "Go" or "Mac" never wipe unrelated facts.
      const needle = plainEntry(entry).toLowerCase().replace(/\s+/g, ' ').trim()
      if (needle) {
        const listed = await api.assistantMemoryFacts()
        const exact = (listed.facts ?? []).filter(
          (f) => plainEntry(f.content).toLowerCase().replace(/\s+/g, ' ').trim() === needle,
        )
        for (const f of exact) {
          await api.assistantDeleteFact(f.fact_id)
          removedAny = true
        }
      }
      if (!removedAny) {
        throw new Error(t('memory.conflict'))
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
            <Icon name="lightbulb" size={12} class={!isUndone && c.verb === 'add' ? 'memory-bulb' : undefined} />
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
