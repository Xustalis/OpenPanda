// SPDX-License-Identifier: AGPL-3.0-or-later

import type {
  AssistantMemoryCategory,
  AssistantMemoryEpisode,
  AssistantMemoryFact,
  MemoryFiles,
} from '../api/client.ts'

export type OrganizedCategory = AssistantMemoryCategory

export type OrganizedSource =
  | { kind: 'hermes'; file: 'user' | 'memory'; index: number; raw: string; factIds: string[] }
  | { kind: 'topic'; topic: string; index: number; raw: string; factIds: string[] }
  | { kind: 'fact'; factId: string; subject?: string }
  | { kind: 'episode'; episodeId: string }
  | { kind: 'external'; docId: string }

export interface OrganizedItem {
  id: string
  category: OrganizedCategory
  text: string
  badge?: string
  visibility?: string
  fromLog?: boolean
  editable: boolean
  deletable?: boolean
  source: OrganizedSource
  /** Unix seconds when the backing fact/episode was last written. */
  updatedAt?: number
}

export interface OrganizedGroup {
  category: OrganizedCategory
  items: OrganizedItem[]
}

const FACT_HEADER_RE = /^\[fact:([a-z]+):([a-z0-9][a-z0-9_.-]{0,95})\]\s*/i
const FROM_LOG_RE = /\s*\[from:[^\]]+\]\s*$/

export function parseSectionEntries(content: string): string[] {
  const trimmed = content.trim()
  if (!trimmed) return []
  return trimmed
    .split(/\s*§\s*/)
    .map((s) => s.trim())
    .filter(Boolean)
}

export function cleanMemoryText(raw: string): {
  text: string
  factCategory?: string
  fromLog: boolean
} {
  let s = raw.trim()
  const fromLog = FROM_LOG_RE.test(s)
  if (fromLog) s = s.replace(FROM_LOG_RE, '').trim()
  const m = s.match(FACT_HEADER_RE)
  const factCategory = m?.[1]?.toLowerCase()
  if (m) s = s.slice(m[0].length).trim()
  return { text: s, factCategory, fromLog }
}

function normalizeKey(text: string): string {
  return text.toLowerCase().replace(/\s+/g, ' ').trim()
}

function categoryForHermes(file: 'user' | 'memory', factCategory?: string): OrganizedCategory {
  switch (factCategory) {
    case 'identity':
    case 'personal':
      return 'about'
    case 'preference':
    case 'convention':
      return 'preferences'
    case 'project':
    case 'environment':
      return 'projects'
  }
  return file === 'user' ? 'about' : 'preferences'
}

export const ORGANIZED_ORDER: OrganizedCategory[] = ['about', 'preferences', 'projects', 'events']

/** Merge Hermes files (USER.md, MEMORY.md, topics) with SQLite active facts
 *  and episodes into four human-centered groups with automatic deduplication.
 *  Empty groups are omitted. */
export function organizeMemories(
  files: Pick<MemoryFiles, 'user' | 'memory' | 'topics'>,
  facts: AssistantMemoryFact[],
  episodes: AssistantMemoryEpisode[],
): OrganizedGroup[] {
  const byCategory: Record<OrganizedCategory, OrganizedItem[]> = {
    about: [],
    preferences: [],
    projects: [],
    events: [],
  }
  // Map normalized text -> OrganizedItem so mirrored Hermes + SQLite facts
  // appear once while retaining all backing IDs for clean edit/delete.
  const seen = new Map<string, OrganizedItem>()

  const pushHermes = (file: 'user' | 'memory', content: string) => {
    const entries = parseSectionEntries(content)
    entries.forEach((raw, index) => {
      const { text, factCategory, fromLog } = cleanMemoryText(raw)
      if (!text) return
      const key = normalizeKey(text)
      if (seen.has(key)) return
      const category = categoryForHermes(file, factCategory)
      const item: OrganizedItem = {
        id: `hermes:${file}:${index}`,
        category,
        text,
        fromLog,
        editable: true,
        source: { kind: 'hermes', file, index, raw, factIds: [] },
      }
      seen.set(key, item)
      byCategory[category].push(item)
    })
  }

  pushHermes('user', files.user)
  pushHermes('memory', files.memory)

  for (const topic of files.topics ?? []) {
    const entries = parseSectionEntries(topic.content)
    entries.forEach((raw, index) => {
      const { text, fromLog } = cleanMemoryText(raw)
      if (!text) return
      const key = normalizeKey(text)
      if (seen.has(key)) return
      const item: OrganizedItem = {
        id: `topic:${topic.name}:${index}`,
        category: 'projects',
        text,
        badge: topic.name,
        fromLog,
        editable: true,
        source: { kind: 'topic', topic: topic.name, index, raw, factIds: [] },
      }
      seen.set(key, item)
      byCategory.projects.push(item)
    })
  }

  for (const f of facts ?? []) {
    const { text } = cleanMemoryText(f.content)
    if (!text) continue
    const key = normalizeKey(text)
    const existing = seen.get(key)
    if (existing) {
      if (existing.source.kind === 'hermes' || existing.source.kind === 'topic') {
        existing.source.factIds.push(f.fact_id)
      }
      continue
    }
    const category: OrganizedCategory = ORGANIZED_ORDER.includes(f.category) ? f.category : 'events'
    const badge = f.scope.startsWith('project:') ? f.scope.slice('project:'.length) : undefined
    const item: OrganizedItem = {
      id: `fact:${f.fact_id}`,
      category,
      text,
      badge,
      visibility: f.visibility,
      editable: true,
      deletable: true,
      source: { kind: 'fact', factId: f.fact_id, subject: f.subject || f.scope },
      updatedAt: f.updated_at || undefined,
    }
    seen.set(key, item)
    byCategory[category].push(item)
  }

  for (const ep of episodes ?? []) {
    const text = ep.summary.trim()
    if (!text) continue
    const key = normalizeKey(text)
    if (seen.has(key)) continue
    const item: OrganizedItem = {
      id: `ep:${ep.episode_id}`,
      category: 'events',
      text,
      badge: ep.period_key || undefined,
      editable: false,
      source: { kind: 'episode', episodeId: ep.episode_id },
      updatedAt: ep.created_at || undefined,
    }
    seen.set(key, item)
    byCategory.events.push(item)
  }

  return ORGANIZED_ORDER
    .map((category) => ({ category, items: byCategory[category] }))
    .filter((g) => g.items.length > 0)
}

/** Merge instant local substring matches with ranked backend hybrid search hits
 *  into one deduplicated list, preserving rich edit/delete metadata when known. */
export function mergeSearchResults(
  query: string,
  groups: OrganizedGroup[],
  remoteHits: Array<{ doc_id: string; scope: string; content: string; score: number }>,
): OrganizedItem[] {
  const q = query.trim().toLowerCase()
  if (!q) return []

  const allItems = groups.flatMap((g) => g.items)
  const byFactId = new Map<string, OrganizedItem>()
  const byEpisodeId = new Map<string, OrganizedItem>()
  const byText = new Map<string, OrganizedItem>()
  for (const it of allItems) {
    byText.set(normalizeKey(it.text), it)
    if (it.source.kind === 'fact') byFactId.set(it.source.factId, it)
    else if (it.source.kind === 'episode') byEpisodeId.set(it.source.episodeId, it)
    else if (it.source.kind === 'hermes' || it.source.kind === 'topic') {
      for (const fid of it.source.factIds) byFactId.set(fid, it)
    }
  }

  const out: OrganizedItem[] = []
  const emitted = new Set<string>()
  const push = (it: OrganizedItem) => {
    const k = normalizeKey(it.text)
    if (emitted.has(k)) return
    emitted.add(k)
    out.push(it)
  }

  for (const hit of remoteHits ?? []) {
    const matched = byFactId.get(hit.doc_id) ?? byEpisodeId.get(hit.doc_id) ?? byText.get(normalizeKey(hit.content))
    if (matched) {
      push(matched)
    } else {
      const { text } = cleanMemoryText(hit.content)
      if (!text) continue
      const isEp = hit.doc_id.startsWith('ep-')
      const isKnownFact = hit.doc_id.startsWith('fact-') || hit.doc_id.startsWith('ent-')
      push({
        id: `hit:${hit.doc_id}`,
        category: isEp ? 'events' : hit.scope.startsWith('project:') ? 'projects' : 'about',
        text,
        badge: hit.scope.startsWith('project:') ? hit.scope.slice('project:'.length) : undefined,
        editable: isKnownFact,
        deletable: isEp || isKnownFact,
        source: isEp
          ? { kind: 'episode', episodeId: hit.doc_id }
          : isKnownFact
            ? { kind: 'fact', factId: hit.doc_id }
            : { kind: 'external', docId: hit.doc_id },
      })
    }
  }

  for (const it of allItems) {
    if (it.text.toLowerCase().includes(q) || (it.badge?.toLowerCase().includes(q) ?? false)) {
      push(it)
    }
  }
  return out
}

/** The three plain-language subjects the default memory page answers. */
export type MemorySubjectSection = 'you' | 'self' | 'projects'

export const SUBJECT_ORDER: MemorySubjectSection[] = ['you', 'self', 'projects']

/** Map one organized item onto the subject section it answers. USER.md and
 *  user-facing facts/episodes belong to "you"; MEMORY.md and self-curated
 *  notes belong to "self"; project-scoped facts and topic files belong to
 *  "projects". */
export function subjectForItem(item: OrganizedItem): MemorySubjectSection {
  const src = item.source
  if (src.kind === 'fact') {
    const sub = (src.subject ?? '').toLowerCase().trim()
    if (sub === 'self') return 'self'
    if (sub.startsWith('project:') || sub === 'world') return 'projects'
    if (sub === 'user') return 'you'
    return item.category === 'projects' ? 'projects' : 'you'
  }
  if (src.kind === 'hermes') return src.file === 'user' ? 'you' : 'self'
  if (src.kind === 'topic') return 'projects'
  return 'you'
}

/** Re-bucket the four category groups into the three subject sections. */
export function organizeBySubject(groups: OrganizedGroup[]): Array<{ subject: MemorySubjectSection; items: OrganizedItem[] }> {
  const buckets: Record<MemorySubjectSection, OrganizedItem[]> = { you: [], self: [], projects: [] }
  for (const group of groups) {
    for (const item of group.items) buckets[subjectForItem(item)].push(item)
  }
  return SUBJECT_ORDER.map((subject) => ({ subject, items: buckets[subject] }))
}
