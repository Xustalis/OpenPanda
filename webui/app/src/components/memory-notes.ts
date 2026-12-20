// SPDX-License-Identifier: AGPL-3.0-or-later

import type { OperationActivity } from '../api/client.ts'

/** One durable memory change the assistant made during a turn. */
export interface MemoryChange {
  id: string
  verb: 'add' | 'replace' | 'remove'
  target: string
  /** Text shown to the user. */
  text: string
  /** Only an add can be undone exactly: it names the entry it created. */
  undo?: { file: 'user' | 'memory'; entry: string }
}

const TOOLS: Record<string, MemoryChange['verb']> = {
  memory_add: 'add',
  memory_replace: 'replace',
  memory_remove: 'remove',
}

function asRecord(v: unknown): Record<string, unknown> {
  if (typeof v === 'string') {
    try { return asRecord(JSON.parse(v)) } catch { return {} }
  }
  return v && typeof v === 'object' ? (v as Record<string, unknown>) : {}
}

const str = (v: unknown) => (typeof v === 'string' ? v.trim() : '')

/** Strip the structured header `[fact:category:key] ` for display. */
export function plainEntry(entry: string): string {
  return entry.replace(/^\[fact:[a-z]+:[a-z0-9_.-]+\]\s*/i, '').trim()
}

/** The memory writes of a turn, in order. Failed or refused calls and reads
 *  are not changes, so they never show up. */
export function memoryChanges(activities: OperationActivity[] | undefined): MemoryChange[] {
  const out: MemoryChange[] = []
  for (const a of activities ?? []) {
    const verb = TOOLS[a.name]
    if (!verb || a.status !== 'success') continue
    const args = asRecord(a.input)
    const target = str(args.target) || 'user'
    const text = plainEntry(str(verb === 'replace' ? args.new : verb === 'add' ? args.entry : args.old))
    if (!text) continue
    const change: MemoryChange = { id: a.id, verb, target, text }
    if (verb === 'add' && (target === 'user' || target === 'memory')) {
      change.undo = { file: target, entry: str(args.entry) }
    }
    out.push(change)
  }
  return out
}

const SEP = '\n§\n'

function normalizeText(s: string): string {
  return plainEntry(s).toLowerCase().replace(/\s+/g, ' ').trim()
}

/** Remove exactly one entry matching `entry`'s text from a § file. Returns the
 *  new content, or null when it is gone, ambiguous or already edited. */
export function withoutEntry(content: string, entry: string): string | null {
  const needle = normalizeText(entry)
  if (!needle) return null
  const entries = content.split(/\s*§\s*/).map((s) => s.trim()).filter(Boolean)
  const hits = entries.map((e, i) => (normalizeText(e) === needle ? i : -1)).filter(i => i >= 0)
  if (hits.length !== 1) return null
  return entries.filter((_, i) => i !== hits[0]).join(SEP)
}
