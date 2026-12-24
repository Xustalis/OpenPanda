// SPDX-License-Identifier: AGPL-3.0-or-later

import type {
  AssistantMemoryCategory,
  AssistantMemoryEpisode,
  AssistantMemoryFact,
  AssistantMemorySearchHit,
  MemoryFiles,
} from '../api/client.ts'

export type OrganizedCategory = AssistantMemoryCategory

export type OrganizedSource =
  | { kind: 'hermes'; file: 'user' | 'memory'; index: number; raw: string; factIds: string[] }
  | { kind: 'topic'; topic: string; index: number; raw: string; factIds: string[] }
  | { kind: 'fact'; factId: string; subject?: string; backingHermes?: Array<{ file: 'user' | 'memory'; raw: string; index: number }>; backingTopics?: Array<{ topic: string; raw: string; index: number }> }
  | { kind: 'episode'; episodeId: string }
  | { kind: 'event'; eventId: string }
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
  /** Explicit subject (`user` | `self` | `world` | `project:<id>`). */
  subject?: string
  /** Unix seconds when the backing fact/episode was last written. */
  updatedAt?: number
  /** Hybrid retrieval relevance metadata (search results only). */
  score?: number
  ageDays?: number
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
  return file === 'user' ? 'about' : 'projects'
}

export const ORGANIZED_ORDER: OrganizedCategory[] = ['about', 'preferences', 'projects', 'events']

/** Merge curated Vault entries (facts/memory_entries) first as the single
 *  source of truth, then fold in legacy Hermes files (USER.md, MEMORY.md,
 *  topics) and recent episodes with automatic deduplication so rich metadata
 *  (visibility, subject, updatedAt) is never lost to a legacy duplicate. */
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
  const seen = new Map<string, OrganizedItem>()

  for (const f of facts ?? []) {
    const { text } = cleanMemoryText(f.content)
    if (!text) continue
    const key = normalizeKey(text)
    if (seen.has(key)) continue
    const category: OrganizedCategory = ORGANIZED_ORDER.includes(f.category) ? f.category : 'events'
    const subject = (f.subject || f.scope || 'user').toLowerCase().trim()
    const badge = subject.startsWith('project:') ? subject.slice('project:'.length) : undefined
    const item: OrganizedItem = {
      id: `fact:${f.fact_id}`,
      category,
      text,
      badge,
      visibility: f.visibility,
      editable: true,
      deletable: true,
      subject,
      source: { kind: 'fact', factId: f.fact_id, subject },
      updatedAt: f.updated_at || undefined,
    }
    seen.set(key, item)
    byCategory[category].push(item)
  }

  const pushHermes = (file: 'user' | 'memory', content: string) => {
    const entries = parseSectionEntries(content)
    entries.forEach((raw, index) => {
      const { text, factCategory, fromLog } = cleanMemoryText(raw)
      if (!text) return
      const key = normalizeKey(text)
      const existing = seen.get(key)
      if (existing) {
        if (existing.source.kind === 'fact') {
          existing.source.backingHermes = [...(existing.source.backingHermes ?? []), { file, raw, index }]
        }
        return
      }
      const category = categoryForHermes(file, factCategory)
      const item: OrganizedItem = {
        id: `hermes:${file}:${index}`,
        category,
        text,
        fromLog,
        editable: true,
        deletable: true,
        subject: file === 'user' ? 'user' : 'world',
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
      const existing = seen.get(key)
      if (existing) {
        if (existing.source.kind === 'fact') {
          existing.source.backingTopics = [...(existing.source.backingTopics ?? []), { topic: topic.name, raw, index }]
        }
        return
      }
      const item: OrganizedItem = {
        id: `topic:${topic.name}:${index}`,
        category: 'projects',
        text,
        badge: topic.name,
        fromLog,
        editable: true,
        deletable: true,
        subject: `project:${topic.name}`,
        source: { kind: 'topic', topic: topic.name, index, raw, factIds: [] },
      }
      seen.set(key, item)
      byCategory.projects.push(item)
    })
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
      deletable: true,
      subject: 'user',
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
 *  using structured `kind` and `subject` metadata returned by the API. */
export function mergeSearchResults(
  query: string,
  groups: OrganizedGroup[],
  remoteHits: AssistantMemorySearchHit[],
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
  const push = (it: OrganizedItem, score?: number, ageDays?: number) => {
    const k = normalizeKey(it.text)
    if (emitted.has(k)) return
    emitted.add(k)
    out.push(score != null || ageDays != null ? { ...it, score: score ?? it.score, ageDays: ageDays ?? it.ageDays } : it)
  }

  for (const hit of remoteHits ?? []) {
    const matched = byFactId.get(hit.doc_id) ?? byEpisodeId.get(hit.doc_id) ?? byText.get(normalizeKey(hit.content))
    if (matched) {
      push(matched, hit.score, hit.age_days)
      continue
    }
    const { text } = cleanMemoryText(hit.content)
    if (!text) continue
    const subject = (hit.subject || hit.scope || '').toLowerCase().trim()
    const kind = (hit.kind || '').toLowerCase().trim()
    const isEp = kind === 'episode'
    const isEvent = kind === 'event'
    const isEditableFact = hit.editable ?? (kind === 'entry' || kind === 'fact')
    const isDeletable = hit.deletable ?? (isEp || isEditableFact)
    const fallbackCat: OrganizedCategory =
      hit.category && ORGANIZED_ORDER.includes(hit.category as OrganizedCategory)
        ? (hit.category as OrganizedCategory)
        : isEp || isEvent
          ? 'events'
          : subject.startsWith('project:')
            ? 'projects'
            : 'about'

    push({
      id: `hit:${hit.doc_id}`,
      category: fallbackCat,
      text,
      badge: subject.startsWith('project:') ? subject.slice('project:'.length) : undefined,
      visibility: hit.visibility,
      editable: isEditableFact,
      deletable: isDeletable,
      subject: subject || undefined,
      source: isEp
        ? { kind: 'episode', episodeId: hit.doc_id }
        : isEvent
          ? { kind: 'event', eventId: hit.doc_id }
          : isEditableFact
            ? { kind: 'fact', factId: hit.doc_id, subject: subject || undefined }
            : { kind: 'external', docId: hit.doc_id },
    }, hit.score, hit.age_days)
  }

  for (const it of allItems) {
    if (it.text.toLowerCase().includes(q) || (it.badge?.toLowerCase().includes(q) ?? false)) {
      push(it)
    }
  }
  return out
}

/** The four closed memory subjects (`user`, `self`, `world`, `project:<id>`). */
export type MemorySubjectSection = 'you' | 'self' | 'world' | 'projects'

export const SUBJECT_ORDER: MemorySubjectSection[] = ['you', 'self', 'world', 'projects']

/** Map one organized item strictly onto its closed-set subject section. */
export function subjectForItem(item: OrganizedItem): MemorySubjectSection {
  const sub = (item.subject ?? '').toLowerCase().trim()
  if (sub === 'self') return 'self'
  if (sub === 'world') return 'world'
  if (sub.startsWith('project:')) return 'projects'
  if (sub === 'user') return 'you'

  const src = item.source
  if (src.kind === 'fact') {
    const fsub = (src.subject ?? '').toLowerCase().trim()
    if (fsub === 'self') return 'self'
    if (fsub === 'world') return 'world'
    if (fsub.startsWith('project:')) return 'projects'
    return 'you'
  }
  if (src.kind === 'hermes') return src.file === 'user' ? 'you' : 'world'
  if (src.kind === 'topic') return 'projects'
  return 'you'
}

/** Re-bucket organized items into the four mutually-exclusive subject sections
 *  so `all` always equals the sum of the section pills. */
export function organizeBySubject(groups: OrganizedGroup[]): Array<{ subject: MemorySubjectSection; items: OrganizedItem[] }> {
  const buckets: Record<MemorySubjectSection, OrganizedItem[]> = { you: [], self: [], world: [], projects: [] }
  for (const group of groups) {
    for (const item of group.items) buckets[subjectForItem(item)].push(item)
  }
  return SUBJECT_ORDER.map((subject) => ({ subject, items: buckets[subject] }))
}
