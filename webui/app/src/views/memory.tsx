// SPDX-License-Identifier: AGPL-3.0-or-later

import { Fragment, type ComponentChildren } from 'preact'
import { useEffect, useMemo, useRef, useState } from 'preact/hooks'
import { MemoryJournalView } from './memory-journal-view'
import {
  api,
  ApiError,
  type AssistantBrainStatus,
  type AssistantJournalResponse,
  type AssistantMemoryCategory,
  type AssistantMemoryEpisode,
  type AssistantMemoryFact,
  type AssistantMemoryNarrative,
  type AssistantMemorySearchHit,
  type AssistantMindResponse,
  type AssistantPersonalitySliders,
  type AssistantPrefConflict,
  type AssistantPulse,
  type AssistantVaultBrowseDoc,
  type MemoryFiles,
  type MemoryGraphNode,
  type ProjectDetail,
  type ProjectMemory,
  type TopicFile,
} from '../api/client'
import { useAliveRef, useAssistantChange, useAsync, useChangeSignal, useLocaleRerender } from '../hooks'
import { locale, t } from '../i18n'
import { navigate } from '../nav'
import { Markdown } from '../md/render'
import { ErrorState, LoadingState } from '../components/page'
import { Icon, type IconName } from '../components/icons'
import { MemoryGraphView } from '../components/memory-graph'
import { toast, toastError } from '../components/toast'
import { confirmDialog } from '../components/confirm'
import {
  mergeSearchResults,
  organizeBySubject,
  organizeMemories,
  type OrganizedGroup,
  type OrganizedItem,
} from './memory-organize'

type Tab = 'overview' | 'graph' | 'vault' | 'status' | 'daily' | 'dreams' | 'topics' | 'user' | 'memory' | 'projects'

function memorySaveError(error: unknown) {
  if (error instanceof ApiError && error.status === 409) {
    if (/primary|replica/i.test(error.message)) toast(t('memory.replicaReadOnly'), 'error')
    else toast(t('memory.conflict'), 'error')
  } else toastError(error)
}

const ALL_TABS: Tab[] = ['overview', 'graph', 'vault', 'status', 'daily', 'dreams', 'topics', 'projects', 'user', 'memory']
const PRIMARY_ADVANCED_TABS: Tab[] = ['overview', 'graph', 'vault', 'status', 'daily', 'dreams']
const LEGACY_TABS: Tab[] = ['user', 'memory', 'topics', 'projects']
const TAB_ICON: Record<Tab, IconName> = {
  overview: 'sparkles',
  graph: 'orbit',
  vault: 'file-text',
  status: 'activity',
  user: 'user',
  memory: 'lightbulb',
  dreams: 'moon',
  topics: 'folder',
  daily: 'clock',
  projects: 'layout',
}

function stripNarrativeBoilerplate(raw: string): string {
  return raw
    .replace(/^---[\s\S]*?---\s*/m, '')
    .replace(/<!--[\s\S]*?-->/g, '')
    .replace(/^\s*#\s+NARRATIVE\s*$/im, '')
    .trim()
}

function normalizeInitialTab(raw?: string): Tab {
  if (!raw || raw === 'longterm' || raw === 'overview') return 'overview'
  return ALL_TABS.includes(raw as Tab) ? (raw as Tab) : 'overview'
}

/** Real file names, so a card always says which file it is editing. */
const FILE_NAME: Record<'user' | 'memory', string> = { user: 'USER.md', memory: 'MEMORY.md' }

/** The memory view: by default, one calm auto-organized surface combining
 *  everything the assistant remembers (Hermes + indexed long-term facts +
 *  recent notes) with unified hybrid search, inline one-sentence editing, and
 *  forgetting. Power-user surfaces (graph, raw profile files, diary, dreams,
 *  privacy/runtime) open on demand via the Advanced toggle in the header. */
export function MemoryView(props: { initialTab?: string }) {
  useLocaleRerender()
  const [tick, setTick] = useState(0)
  const { data, error } = useAsync(() => api.memory(), [], tick)
  const { data: ltData } = useAsync(
    () => api.assistantMemoryFacts().catch(() => ({ facts: [] as AssistantMemoryFact[], episodes: [] as AssistantMemoryEpisode[] })),
    [],
    tick,
  )
  const currentLocale = locale()
  const { data: narrData } = useAsync(
    () =>
      api
        .assistantMemoryNarrative(currentLocale)
        .catch(() => ({
          narrative: { content: '', sha256: '', user_edited: false, generated_by: '', updated_at: 0, stale: false } as AssistantMemoryNarrative,
          has_material: false,
        })),
    [currentLocale],
    tick,
  )
  const [tab, setTab] = useState<Tab>(() => normalizeInitialTab(props.initialTab))
  const [graphTarget, setGraphTarget] = useState<{ tab: Tab; name: string } | null>(null)
  const [advanced, setAdvanced] = useState(() => normalizeInitialTab(props.initialTab) !== 'overview')
  useEffect(() => {
    if (!props.initialTab) return
    const next = normalizeInitialTab(props.initialTab)
    setTab(next)
    if (next !== 'overview') setAdvanced(true)
  }, [props.initialTab])

  const reload = () => setTick((v) => v + 1)

  const seenRef = useRef<Map<string, Map<string, number>>>(new Map())
  const freshRef = useRef<Map<string, { content: string; set: Set<string> }>>(new Map())
  const freshEntries = (file: string, content: string): Set<string> => {
    const cached = freshRef.current.get(file)
    if (cached && cached.content === content) return cached.set
    const entries = parseEntries(content)
    const now = Date.now()
    const fresh = new Set<string>()
    let seen = seenRef.current.get(file)
    if (!seen) {
      seen = new Map(entries.map((e) => [e, now]))
      seenRef.current.set(file, seen)
    } else {
      for (const e of entries) {
        if (!seen.has(e)) {
          seen.set(e, now)
          fresh.add(e)
        }
      }
    }
    freshRef.current.set(file, { content, set: fresh })
    return fresh
  }

  const organized = useMemo(
    () => (data ? organizeMemories(data, ltData?.facts ?? [], ltData?.episodes ?? []) : []),
    [data, ltData],
  )

  if (error) {
    return (
      <section class="memory-page">
        <MemoryHead />
        <ErrorState head={false} title={t('memory.title')} sub={t('memory.subtitle')} error={error} onRetry={reload} />
      </section>
    )
  }
  if (!data) {
    return (
      <section class="memory-page">
        <MemoryHead />
        <LoadingState head={false} title={t('memory.title')} sub={t('memory.subtitle')} />
      </section>
    )
  }

  const nodeOffset = data.time ? new Date(data.time).getTime() - Date.now() : 0
  const counts = {
    user: parseEntries(data.user).length,
    memory: parseEntries(data.memory).length,
    topics: data.topics.length,
    daily: data.daily.length,
  }
  const narrative = narrData?.narrative ?? {
    content: '',
    sha256: '',
    user_edited: false,
    generated_by: '',
    updated_at: 0,
    stale: false,
  }
  const hasMaterial = !!narrData?.has_material
  const cleanTopNarrative = stripNarrativeBoilerplate(narrative.content)
  const paragraphCount = cleanTopNarrative
    ? cleanTopNarrative.split(/\n\s*\n/).filter((p) => p.trim()).length
    : 0
  const totalSaved = organized.reduce((sum, g) => sum + g.items.length, 0)
  const summary = paragraphCount > 0
    ? t('memory.narrativeSummary', { n: paragraphCount })
    : totalSaved > 0
      ? t('memory.countN', { n: totalSaved })
      : t('memory.countEmpty')

  const legacyHasContent = Boolean(
    data.legacy_has_content ??
    (data.user.trim() !== '' || data.memory.trim() !== '' || data.topics.length > 0 || data.daily.length > 0),
  )
  const visibleLegacyTabs: Tab[] = legacyHasContent
    ? LEGACY_TABS
    : LEGACY_TABS.includes(tab)
      ? [tab]
      : []
  const visibleTabs: Tab[] = [...PRIMARY_ADVANCED_TABS, ...visibleLegacyTabs]

  return (
    <section class="memory-page">
      <MemoryHead
        summary={summary}
        nodeOffset={nodeOffset}
        onRefresh={reload}
        advanced={advanced}
        onToggleAdvanced={() => {
          setAdvanced((v) => {
            if (v) {
              setGraphTarget(null)
              setTab('overview')
            }
            return !v
          })
        }}
      />

      {advanced && (
        <div class="segmented memory-tabs" role="tablist" aria-label={t('memory.title')}>
          {visibleTabs.map((k, idx) => {
            const n = tabCount(k, counts)
            const showSep = idx === PRIMARY_ADVANCED_TABS.length && visibleLegacyTabs.length > 0
            return (
              <Fragment key={k}>
                {showSep && <span class="memory-tabs-sep" aria-hidden="true" />}
                <button
                  role="tab"
                  id={`memory-tab-${k}`}
                  aria-controls="memory-panel"
                  aria-selected={tab === k}
                  tabIndex={tab === k ? 0 : -1}
                  class={`seg${tab === k ? ' on' : ''}`}
                  onClick={() => { setGraphTarget(null); setTab(k) }}
                  onKeyDown={(e) => {
                    const curIdx = visibleTabs.indexOf(k)
                    let next: Tab | undefined
                    switch (e.key) {
                      case 'ArrowRight': next = visibleTabs[(curIdx + 1) % visibleTabs.length]; break
                      case 'ArrowLeft': next = visibleTabs[(curIdx + visibleTabs.length - 1) % visibleTabs.length]; break
                      case 'Home': next = visibleTabs[0]; break
                      case 'End': next = visibleTabs[visibleTabs.length - 1]; break
                    }
                    if (!next) return
                    e.preventDefault()
                    setGraphTarget(null)
                    setTab(next)
                    document.getElementById(`memory-tab-${next}`)?.focus()
                  }}
                >
                  <Icon name={TAB_ICON[k]} size={14} />
                  {t(`memory.${k}`)}
                  {n != null && <span class="memory-tab-n mono">{n}</span>}
                </button>
              </Fragment>
            )
          })}
        </div>
      )}

      <div id="memory-panel" role="tabpanel" aria-labelledby={advanced ? `memory-tab-${tab}` : undefined} tabIndex={0}>
        {tab !== 'overview' && (
          <div class="memory-context">
            <span class="memory-context-mark"><Icon name={TAB_ICON[tab]} size={18} /></span>
            <div><h2>{t(`memory.${tab}`)}</h2><p>{t(`memory.guide.${tab}`)}</p></div>
          </div>
        )}
        {tab === 'overview' && (
          <OverviewTab
            data={data}
            groups={organized}
            narrative={narrative}
            hasMaterial={hasMaterial}
            reload={reload}
            legacyHasContent={legacyHasContent}
            onOpenAdvanced={(next) => { setAdvanced(true); setGraphTarget(null); setTab(next) }}
          />
        )}
        {tab === 'graph' && <GraphTab refreshKey={tick} onOpen={(next, name) => { setAdvanced(true); setGraphTarget({ tab: next, name }); setTab(next) }} />}
        {tab === 'vault' && <OpenVaultTab refreshKey={tick} />}
        {tab === 'status' && <PandaStatusTab refreshKey={tick} />}
        {tab === 'user' && (
          <MemoryFileView
            file="user"
            content={data.user}
            version={data.versions.user}
            fresh={freshEntries('user', data.user)}
            limit={data.user_limit}
            reload={reload}
          />
        )}
        {tab === 'memory' && (
          <MemoryFileView
            file="memory"
            content={data.memory}
            version={data.versions.memory}
            fresh={freshEntries('memory', data.memory)}
            limit={data.mem_limit}
            reload={reload}
          />
        )}
        {tab === 'dreams' && <DreamsView content={data.dreams} version={data.versions.dreams} truncated={data.dreams_truncated} reload={reload} />}
        {tab === 'topics' && <TopicsView topics={data.topics} selectedName={graphTarget?.tab === 'topics' ? graphTarget.name : undefined} limit={data.mem_limit} reload={reload} />}
        {tab === 'daily' && (
          <>
            <MemoryJournalView refreshKey={tick} />
            {data.daily.length > 0 && (
              <details class="card memory-card memory-legacy-fold" open={graphTarget?.tab === 'daily'}>
                <summary>{t('memory.legacyDailyTitle', { n: data.daily.length })}</summary>
                <div class="memory-legacy-body">
                  <DailyView daily={data.daily} selectedName={graphTarget?.tab === 'daily' ? graphTarget.name : undefined} reload={reload} />
                </div>
              </details>
            )}
          </>
        )}
        {tab === 'projects' && <ProjectsView refreshKey={tick} selectedName={graphTarget?.tab === 'projects' ? graphTarget.name : undefined} defaultLimit={data.project_limit} reload={reload} />}
      </div>
    </section>
  )
}

/** The living narrative memory page: one calm prose card (natural paragraphs
 *  the assistant weaves and the user can edit directly), a single-row quick
 *  capture bar, one unified memory collection with filter pills, and a quiet
 *  footer strip linking to underlying files. */
type QuickTopicId = 'you' | 'preferences' | 'world' | 'projects' | 'events' | 'self'

const QUICK_TOPICS: Array<{
  id: QuickTopicId
  subject: 'user' | 'self' | 'world' | 'project'
  category: AssistantMemoryCategory
  labelKey: string
}> = [
  { id: 'you', subject: 'user', category: 'about', labelKey: 'memory.topic.you' },
  { id: 'preferences', subject: 'user', category: 'preferences', labelKey: 'memory.topic.preferences' },
  { id: 'world', subject: 'world', category: 'projects', labelKey: 'memory.topic.world' },
  { id: 'projects', subject: 'project', category: 'projects', labelKey: 'memory.topic.projects' },
  { id: 'events', subject: 'user', category: 'events', labelKey: 'memory.topic.events' },
  { id: 'self', subject: 'self', category: 'about', labelKey: 'memory.topic.self' },
]

const DEFAULT_PERSONALITY: AssistantPersonalitySliders = {
  directness: 65,
  warmth: 55,
  humor: 40,
  taste_strictness: 60,
  proactive_freq: 50,
}

const SLIDER_KEYS = ['directness', 'warmth', 'humor', 'taste_strictness', 'proactive_freq'] as const

const VIS_CYCLE: Array<'personal_circle' | 'private' | 'shared'> = ['personal_circle', 'private', 'shared']

function visIcon(vis?: string): IconName {
  if (vis === 'private') return 'shield'
  if (vis === 'shared') return 'globe'
  return 'devices'
}

function nextVis(cur?: string): 'personal_circle' | 'private' | 'shared' {
  const idx = VIS_CYCLE.indexOf((cur || 'personal_circle') as 'personal_circle' | 'private' | 'shared')
  return VIS_CYCLE[(idx + 1) % VIS_CYCLE.length]!
}

function subjectLabel(sub?: string): string | null {
  const s = (sub || '').toLowerCase().trim()
  if (!s) return null
  if (s === 'user') return t('memory.topic.you')
  if (s === 'self') return t('memory.topic.self')
  if (s === 'world') return t('memory.topic.world')
  if (s.startsWith('project:')) return s.slice('project:'.length)
  return null
}

function sourceLabel(item: OrganizedItem): string {
  switch (item.source.kind) {
    case 'hermes':
      return item.source.file === 'user' ? 'USER.md' : 'MEMORY.md'
    case 'topic':
      return `topics/${item.source.topic}.md`
    case 'fact':
      return t('memory.source.fact')
    case 'episode':
      return t('memory.source.episode')
    case 'event':
      return t('memory.source.event')
    case 'external':
      return t('memory.source.fact')
  }
}

function slidersEqual(a: AssistantPersonalitySliders | null, b: AssistantPersonalitySliders | null): boolean {
  if (!a || !b) return a === b
  return SLIDER_KEYS.every((k) => a[k] === b[k])
}

/** Dedicated Panda Status surface (moved out of the default memory list so the
 *  memory overview stays calm and focused on memories themselves). */
function PandaStatusTab({ refreshKey }: { refreshKey: number }) {
  const [mind, setMind] = useState<AssistantMindResponse | null>(null)
  const [pulse, setPulse] = useState<AssistantPulse | null>(null)
  const [journal, setJournal] = useState<AssistantJournalResponse | null>(null)
  const [savedSliders, setSavedSliders] = useState<AssistantPersonalitySliders>(DEFAULT_PERSONALITY)
  const [sliders, setSliders] = useState<AssistantPersonalitySliders>(DEFAULT_PERSONALITY)
  const [savingSliders, setSavingSliders] = useState(false)
  const [togglingTone, setTogglingTone] = useState(false)
  const [tensionBusy, setTensionBusy] = useState('')
  const [loading, setLoading] = useState(true)
  const [err, setErr] = useState<unknown>(null)
  const aliveRef = useAliveRef()

  const load = () => {
    setLoading(true)
    setErr(null)
    void Promise.all([
      api.assistantMind(),
      api.assistantPulse(),
      api.assistantJournal().catch(() => null),
    ])
      .then(([m, p, j]) => {
        if (!aliveRef.current) return
        setMind(m)
        setPulse(p)
        setJournal(j)
        const base = p.personality ?? DEFAULT_PERSONALITY
        setSavedSliders(base)
        setSliders(base)
      })
      .catch((e) => { if (aliveRef.current) setErr(e) })
      .finally(() => { if (aliveRef.current) setLoading(false) })
  }

  useEffect(() => {
    load()
  }, [refreshKey])

  if (err && !mind) {
    return <ErrorState head={false} title={t('memory.status')} sub="" error={err instanceof Error ? err.message : String(err)} onRetry={load} />
  }
  if (loading && !mind) {
    return <LoadingState head={false} title={t('memory.status')} sub={t('memory.guide.status')} />
  }

  const snap = mind?.mind
  const emotions = pulse?.innerlife ?? []
  const toneEnabled = emotions.length === 0 ? true : emotions.some((em) => em.enabled)
  const tensions = mind?.twin?.tensions ?? []
  const latest = journal?.daily && journal.daily.length > 0 ? journal.daily[0] : undefined
  const fractalTotal = Object.values(mind?.fractal_counts ?? {}).reduce((a, b) => a + (Number(b) || 0), 0)
  const dirty = !slidersEqual(sliders, savedSliders)
  const isDefault = slidersEqual(sliders, DEFAULT_PERSONALITY)

  async function saveSliders() {
    if (savingSliders) return
    setSavingSliders(true)
    try {
      const res = await api.assistantSavePersonality(sliders)
      if (!aliveRef.current) return
      const next = res.personality ?? sliders
      setSavedSliders(next)
      setSliders(next)
      toast(t('memory.saved'), 'success')
    } catch (e) {
      if (aliveRef.current) toastError(e)
    } finally {
      if (aliveRef.current) setSavingSliders(false)
    }
  }

  async function toggleTone(next: boolean) {
    if (togglingTone) return
    setTogglingTone(true)
    try {
      await api.assistantToggleInnerLife(next)
      const p = await api.assistantPulse()
      if (!aliveRef.current) return
      setPulse(p)
      toast(t('memory.saved'), 'success')
    } catch (e) {
      if (aliveRef.current) toastError(e)
    } finally {
      if (aliveRef.current) setTogglingTone(false)
    }
  }

  async function resolveTension(key: string) {
    if (tensionBusy) return
    setTensionBusy(key)
    try {
      await api.assistantResolveTension(key)
      if (!aliveRef.current) return
      toast(t('memory.saved'), 'success')
      load()
    } catch (e) {
      if (aliveRef.current) toastError(e)
    } finally {
      setTensionBusy('')
    }
  }

  return (
    <div class="memory-status-page">
      {snap && (
        <div class="card memory-card">
          <div class="memory-status-summary">
            <span class="memory-fact-category">
              {t('memory.subject.selfStage', {
                stage: t(`autonomy.stage.${snap.stage}`, snap.stage),
                turns: snap.turn_count,
              })}
            </span>
            {fractalTotal > 0 && (
              <span class="memory-fact-category mono">
                {t('memory.mindFractalTotal', { n: fractalTotal })}
              </span>
            )}
          </div>
        </div>
      )}

      <section class="card memory-card">
        <div class="memory-card-head">
          <div class="memory-card-id">
            <Icon name="activity" size={14} />
            <span class="memory-card-name">{t('memory.mindEmotions')}</span>
          </div>
          <div class="memory-card-tools">
            <label class="memory-toggle-row">
              <input
                type="checkbox"
                checked={toneEnabled}
                disabled={togglingTone}
                onChange={(e) => void toggleTone((e.target as HTMLInputElement).checked)}
              />
              <span class="dim">{t('memory.emotionsToggle')}</span>
            </label>
          </div>
        </div>
        <p class="memory-status-note">{t('memory.emotionsHint')}</p>
        {!toneEnabled ? (
          <p class="dim memory-status-empty">{t('memory.emotionsDisabled')}</p>
        ) : emotions.length === 0 ? (
          <p class="dim memory-status-empty">{t('memory.emotionsCalm')}</p>
        ) : (
          <div class="memory-emotion-grid">
            {emotions.map((em) => {
              const pct = Math.max(0, Math.min(100, Math.round(em.level * 100)))
              return (
                <div key={em.emotion} class={`memory-emotion-card${pct === 0 ? ' is-calm' : ''}`}>
                  <div class="memory-emotion-meta">
                    <span>{t(`partner.emotion.${em.emotion}`, em.emotion)}</span>
                    <span class="memory-emotion-val mono">{pct}%</span>
                  </div>
                  <div class="memory-emotion-track">
                    <div class="memory-emotion-fill" style={{ transform: `scaleX(${pct / 100})` }} />
                  </div>
                </div>
              )
            })}
          </div>
        )}
      </section>

      <section class="card memory-card">
        <div class="memory-card-head">
          <div class="memory-card-id">
            <Icon name="sparkles" size={14} />
            <span class="memory-card-name">{t('memory.mindPersonality')}</span>
            {dirty && <span class="memory-card-count">{t('memory.unsaved')}</span>}
          </div>
          <div class="memory-card-tools">
            {!isDefault && (
              <button
                type="button"
                class="btn small ghost"
                disabled={savingSliders}
                onClick={() => setSliders({ ...DEFAULT_PERSONALITY })}
              >
                {t('memory.resetDefault')}
              </button>
            )}
            <button
              type="button"
              class="btn small primary"
              disabled={savingSliders || !dirty}
              onClick={() => void saveSliders()}
            >
              {savingSliders ? t('memory.saving') : t('common.save')}
            </button>
          </div>
        </div>
        <p class="memory-status-note">{t('memory.personalityHint')}</p>
        <div class="memory-sliders">
          {SLIDER_KEYS.map((k) => {
            const val = sliders[k]
            return (
              <label key={k} class="memory-slider-row">
                <span class="memory-slider-label">{t(`memory.slider.${k}`, k)}</span>
                <div class="memory-slider-control">
                  <input
                    type="range"
                    class="panda-range"
                    style={{ '--pct': `${val}%` } as Record<string, string>}
                    min={0}
                    max={100}
                    value={val}
                    onInput={(e) => setSliders({ ...sliders, [k]: Number((e.target as HTMLInputElement).value) })}
                  />
                  <div class="memory-slider-poles" aria-hidden="true">
                    <span>{t(`memory.slider.${k}.low`)}</span>
                    <span>{t(`memory.slider.${k}.high`)}</span>
                  </div>
                </div>
                <span class="memory-slider-val mono">{val}</span>
              </label>
            )
          })}
        </div>
      </section>

      {tensions.length > 0 && (
        <section class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('memory.mindTensions')}</span>
          </div>
          <ul class="memory-entries">
            {tensions.map((tn) => (
              <li key={tn.key} class="memory-entry">
                <div class="memory-entry-main">
                  <span class="memory-entry-text">{tn.key}: {tn.stated} ↔ {tn.revealed}</span>
                </div>
                <button type="button" class="btn small ghost" disabled={tensionBusy !== ''} onClick={() => void resolveTension(tn.key)}>
                  {t('memory.tensionResolve')}
                </button>
              </li>
            ))}
          </ul>
        </section>
      )}

      {snap?.milestones && snap.milestones.length > 0 && (
        <section class="card memory-card">
          <div class="memory-card-head"><span class="memory-card-name">{t('memory.mindMilestones')}</span></div>
          <ul class="memory-status-list">{snap.milestones.slice(0, 6).map((item, i) => <li key={i}>{item}</li>)}</ul>
        </section>
      )}

      {snap?.worldview && snap.worldview.length > 0 && (
        <section class="card memory-card">
          <div class="memory-card-head"><span class="memory-card-name">{t('memory.subject.selfWorldview')}</span></div>
          <ul class="memory-status-list">{snap.worldview.slice(0, 6).map((item, i) => <li key={i}>{item}</li>)}</ul>
        </section>
      )}

      {snap?.taste && snap.taste.length > 0 && (
        <section class="card memory-card">
          <div class="memory-card-head"><span class="memory-card-name">{t('memory.subject.selfTaste')}</span></div>
          <ul class="memory-status-list">{snap.taste.slice(0, 6).map((item, i) => <li key={i}>{item}</li>)}</ul>
        </section>
      )}

      {latest && (
        <section class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('memory.subject.selfJournal')} · {latest.period_key}</span>
          </div>
          <p class="memory-status-journal">{latest.content.slice(0, 600)}</p>
        </section>
      )}
    </div>
  )
}

function OverviewTab({
  data,
  groups,
  narrative,
  hasMaterial,
  reload,
  legacyHasContent,
  onOpenAdvanced,
}: {
  data: MemoryFiles
  groups: OrganizedGroup[]
  narrative: AssistantMemoryNarrative
  hasMaterial: boolean
  reload(): void
  legacyHasContent: boolean
  onOpenAdvanced(tab: Tab): void
}) {
  const [query, setQuery] = useState('')
  const [remoteHits, setRemoteHits] = useState<AssistantMemorySearchHit[]>([])
  const [searching, setSearching] = useState(false)
  const [editing, setEditing] = useState(false)
  const [draft, setDraft] = useState('')
  const [saving, setSaving] = useState(false)
  const [synthesizing, setSynthesizing] = useState(false)
  const [newFact, setNewFact] = useState('')
  const [quickTopic, setQuickTopic] = useState<QuickTopicId>('you')
  const [projectNames, setProjectNames] = useState<string[]>([])
  const [selectedProject, setSelectedProject] = useState('')
  const [newVisibility, setNewVisibility] = useState<'personal_circle' | 'private' | 'shared'>('personal_circle')
  const [filter, setFilter] = useState<'all' | 'you' | 'self' | 'world' | 'projects'>('all')
  const [editId, setEditId] = useState<string | null>(null)
  const [editDraft, setEditDraft] = useState('')
  const [editVis, setEditVis] = useState<string>('personal_circle')
  const [factBusy, setFactBusy] = useState(false)
  const [conflicts, setConflicts] = useState<AssistantPrefConflict[]>([])
  const [conflictBusy, setConflictBusy] = useState('')
  const addInputRef = useRef<HTMLInputElement>(null)

  const aliveRef = useAliveRef()
  const loadSide = () => {
    api.assistantPrefConflicts()
      .then((res) => { if (aliveRef.current) setConflicts(res.conflicts ?? []) })
      .catch(() => {})
    api.projects()
      .then((res) => {
        if (!aliveRef.current) return
        const names = res.projects ?? []
        setProjectNames(names)
        setSelectedProject((cur) => cur || names[0] || '')
      })
      .catch(() => {})
  }

  useEffect(() => {
    loadSide()
  }, [])

  useAssistantChange(loadSide)

  async function resolveConflictTop(id: string, acceptProposed: boolean) {
    if (conflictBusy) return
    setConflictBusy(id)
    try {
      await api.assistantResolvePrefConflict(id, acceptProposed)
      if (!aliveRef.current) return
      setConflicts((cur) => cur.filter((c) => c.conflict_id !== id))
      toast(t('memory.saved'), 'success')
      reload()
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setConflictBusy('')
    }
  }

  useEffect(() => {
    const q = query.trim()
    if (!q) {
      setRemoteHits([])
      setSearching(false)
      return
    }
    let alive = true
    setSearching(true)
    const timer = window.setTimeout(() => {
      api
        .assistantSearchMemory(q)
        .then((res) => { if (alive) setRemoteHits(res.hits ?? []) })
        .catch(() => { if (alive) setRemoteHits([]) })
        .finally(() => { if (alive) setSearching(false) })
    }, 220)
    return () => {
      alive = false
      window.clearTimeout(timer)
    }
  }, [query])

  const subjectSections = useMemo(() => organizeBySubject(groups), [groups])

  const matchingParagraphs = useMemo(() => {
    const q = query.trim().toLowerCase()
    const body = stripNarrativeBoilerplate(narrative.content)
    if (!q || !body) return []
    return body
      .split(/\n\s*\n/)
      .map((p) => p.trim())
      .filter((p) => p && p.toLowerCase().includes(q))
  }, [query, narrative.content])

  const searchResults = useMemo(
    () => (query.trim() ? mergeSearchResults(query, groups, remoteHits) : []),
    [query, groups, remoteHits],
  )

  function openEditor() {
    setDraft(stripNarrativeBoilerplate(narrative.content))
    setEditing(true)
  }

  async function saveNarrative() {
    if (saving) return
    setSaving(true)
    try {
      await api.assistantSaveNarrative(draft, narrative.sha256)
      toast(t('memory.saved'), 'success')
      setEditing(false)
      reload()
    } catch (e) {
      memorySaveError(e)
    } finally {
      setSaving(false)
    }
  }

  async function refreshNarrative() {
    if (synthesizing) return
    setSynthesizing(true)
    try {
      await api.assistantSynthesizeNarrative(locale())
      toast(t('memory.narrativeRefreshed'), 'success')
      reload()
    } catch (err) {
      toastError(err)
    } finally {
      setSynthesizing(false)
    }
  }

  function removeMatchingEntry(entries: string[], raw: string, index: number): string[] {
    const target = raw.trim()
    let removed = false
    return entries.filter((entry, idx) => {
      if (!removed && entry.trim() === target) {
        removed = true
        return false
      }
      if (!removed && !target && idx === index) {
        removed = true
        return false
      }
      return true
    })
  }

  async function removeRawItem(item: OrganizedItem) {
    const ok = await confirmDialog({
      title: t('memory.entryDeleteTitle'),
      message: t('memory.entryDeleteMsg'),
    })
    if (!ok) return
    const src = item.source
    try {
      if (src.kind === 'fact') {
        await api.assistantDeleteFact(src.factId)
        // Also remove deduplicated legacy Hermes/topic copies so deleted
        // entries do not resurrect on reload.
        if (src.backingHermes?.length) {
          const nextByFile: Partial<Record<'user' | 'memory', string[]>> = {}
          for (const bh of src.backingHermes) {
            const cur = nextByFile[bh.file] ?? parseEntries(bh.file === 'user' ? data.user : data.memory)
            nextByFile[bh.file] = removeMatchingEntry(cur, bh.raw, bh.index)
          }
          for (const file of Object.keys(nextByFile) as Array<'user' | 'memory'>) {
            await api.saveMemory(file, nextByFile[file]!.join('\n§\n'), data.versions[file])
          }
        }
        if (src.backingTopics?.length) {
          const nextByTopic: Record<string, string[]> = {}
          const verByTopic: Record<string, string | undefined> = {}
          for (const bt of src.backingTopics) {
            const tp = data.topics.find((x) => x.name === bt.topic)
            if (!tp) continue
            const cur = nextByTopic[bt.topic] ?? parseEntries(tp.content)
            nextByTopic[bt.topic] = removeMatchingEntry(cur, bt.raw, bt.index)
            verByTopic[bt.topic] = tp.version
          }
          for (const name of Object.keys(nextByTopic)) {
            await api.saveMemoryTopic(name, nextByTopic[name]!.join('\n§\n'), verByTopic[name]!)
          }
        }
      } else if (src.kind === 'episode') {
        await api.assistantDeleteEpisode(src.episodeId)
      } else if (src.kind === 'hermes') {
        const file = src.file
        const next = removeMatchingEntry(parseEntries(file === 'user' ? data.user : data.memory), src.raw, src.index)
        await api.saveMemory(file, next.join('\n§\n'), data.versions[file])
      } else if (src.kind === 'topic') {
        const tp = data.topics.find((x) => x.name === src.topic)
        if (tp) {
          const next = removeMatchingEntry(parseEntries(tp.content), src.raw, src.index)
          await api.saveMemoryTopic(tp.name, next.join('\n§\n'), tp.version)
        }
      }
      toast(t('memory.saved'), 'success')
      reload()
    } catch (e) {
      memorySaveError(e)
    }
  }

  async function addFact(e?: Event) {
    e?.preventDefault()
    const content = newFact.trim()
    if (!content || factBusy) return
    const topicMeta = QUICK_TOPICS.find((x) => x.id === quickTopic) ?? QUICK_TOPICS[0]!
    let subject: string = topicMeta.subject
    if (topicMeta.subject === 'project') {
      const pid = selectedProject.trim()
      if (!pid) {
        toast(t('memory.projectRequired'), 'error')
        return
      }
      subject = `project:${pid}`
    }
    setFactBusy(true)
    try {
      await api.assistantCreateFact(content, topicMeta.category, { subject, visibility: newVisibility })
      setNewFact('')
      toast(t('memory.saved'), 'success')
      reload()
    } catch (err) {
      memorySaveError(err)
    } finally {
      setFactBusy(false)
    }
  }

  async function toggleFactVisibility(item: OrganizedItem) {
    if (item.source.kind !== 'fact' || factBusy) return
    const targetVis = nextVis(item.visibility)
    setFactBusy(true)
    try {
      await api.assistantUpdateFact(item.source.factId, item.text, targetVis)
      toast(t('memory.saved'), 'success')
      reload()
    } catch (err) {
      memorySaveError(err)
    } finally {
      setFactBusy(false)
    }
  }

  async function saveFactEdit(item: OrganizedItem) {
    if (item.source.kind !== 'fact' || factBusy) return
    const next = editDraft.trim()
    if (!next) return
    setFactBusy(true)
    try {
      await api.assistantUpdateFact(item.source.factId, next, editVis)
      setEditId(null)
      toast(t('memory.saved'), 'success')
      reload()
    } catch (err) {
      memorySaveError(err)
    } finally {
      setFactBusy(false)
    }
  }

  const cleanNarrative = stripNarrativeBoilerplate(narrative.content)
  const hasQuery = query.trim() !== ''
  const hasProse = cleanNarrative.length > 0
  const countsBySubject = useMemo(() => {
    const map: Record<'you' | 'self' | 'world' | 'projects', OrganizedItem[]> = { you: [], self: [], world: [], projects: [] }
    for (const s of subjectSections) map[s.subject] = s.items
    return map
  }, [subjectSections])
  const allItems = useMemo(
    () => [...countsBySubject.you, ...countsBySubject.self, ...countsBySubject.world, ...countsBySubject.projects],
    [countsBySubject],
  )
  const shownItems = filter === 'all' ? allItems : countsBySubject[filter]
  const pickStarter = (text: string, topic: QuickTopicId) => {
    setNewFact(text)
    setQuickTopic(topic)
    requestAnimationFrame(() => addInputRef.current?.focus())
  }

  return (
    <div class="memory-overview">
      {conflicts.length > 0 && (
        <div class="card memory-card memory-conflict-banner" role="region" aria-label={t('memory.conflictBannerTitle', { n: conflicts.length })}>
          <div class="memory-card-head">
            <span class="memory-card-name">{t('memory.conflictBannerTitle', { n: conflicts.length })}</span>
          </div>
          <ul class="memory-entries">
            {conflicts.map((cf) => (
              <li key={cf.conflict_id} class="memory-entry">
                <div class="memory-entry-main">
                  <span class="memory-entry-text">{cf.existing_content} → {cf.proposed_content}</span>
                  <div class="memory-org-meta">
                    <span class="memory-fact-category">{cf.scope}</span>
                    <span class="memory-fact-category">{cf.attr_key}</span>
                  </div>
                </div>
                <span class="memory-entry-actions">
                  <button type="button" class="btn small ghost" disabled={conflictBusy !== ''} onClick={() => void resolveConflictTop(cf.conflict_id, false)}>
                    {t('memory.conflictKeepOld')}
                  </button>
                  <button type="button" class="btn small primary" disabled={conflictBusy !== ''} onClick={() => void resolveConflictTop(cf.conflict_id, true)}>
                    {t('memory.conflictUseNew')}
                  </button>
                </span>
              </li>
            ))}
          </ul>
        </div>
      )}
      <div class="memory-search-bar">
        <Icon name="search" size={15} />
        <input
          type="search"
          value={query}
          aria-label={t('assistant.memorySearchPlaceholder')}
          placeholder={t('assistant.memorySearchPlaceholder')}
          onInput={(e) => setQuery((e.target as HTMLInputElement).value)}
        />
        {hasQuery && (
          <button
            type="button"
            class="icon-btn"
            aria-label={t('common.close')}
            onClick={() => setQuery('')}
          >
            <Icon name="x" size={14} />
          </button>
        )}
      </div>

      {hasQuery ? (
        <div class="card memory-card">
          <div class="memory-card-head">
            <div class="memory-card-id">
              <span class="memory-card-name">{t('memory.longterm')}</span>
              <span class="memory-card-count">
                {searching ? '…' : t('memory.entriesN', { n: matchingParagraphs.length + searchResults.length })}
              </span>
            </div>
          </div>
          {matchingParagraphs.length === 0 && searchResults.length === 0 && !searching ? (
            <p class="dim memory-empty">{t('memory.noMatches')}</p>
          ) : (
            <div class="memory-search-results">
              {matchingParagraphs.length > 0 && (
                <div class="memory-prose memory-prose-hits">
                  {matchingParagraphs.map((p, idx) => (
                    <Markdown key={idx} text={p} />
                  ))}
                </div>
              )}
              {searchResults.length > 0 && (
                <ul class="memory-entries">
                  {searchResults.map((item) => (
                    <li key={item.id} class="memory-entry">
                      <div class="memory-entry-main">
                        {editId === item.id && item.source.kind === 'fact' ? (
                          <div class="memory-inline-edit">
                            <input
                              class="input"
                              type="text"
                              value={editDraft}
                              aria-label={t('memory.factEdit')}
                              onInput={(e) => setEditDraft((e.target as HTMLInputElement).value)}
                              onKeyDown={(e) => {
                                if (e.key === 'Escape') setEditId(null)
                                else if (e.key === 'Enter' && !e.isComposing && e.keyCode !== 229) void saveFactEdit(item)
                              }}
                            />
                            <select
                              class="memory-fact-select"
                              aria-label={t('memory.visibilityLabel')}
                              value={editVis}
                              onChange={(e) => setEditVis((e.target as HTMLSelectElement).value)}
                            >
                              <option value="private">{t('memory.vis.private')}</option>
                              <option value="personal_circle">{t('memory.vis.personal_circle')}</option>
                              <option value="shared">{t('memory.vis.shared')}</option>
                            </select>
                            <button type="button" class="btn small primary" disabled={factBusy || !editDraft.trim()} onClick={() => void saveFactEdit(item)}>
                              {t('common.save')}
                            </button>
                            <button type="button" class="btn small ghost" onClick={() => setEditId(null)}>
                              {t('common.cancel')}
                            </button>
                          </div>
                        ) : (
                          <span class="memory-entry-text">{item.text}</span>
                        )}
                        <div class="memory-org-meta">
                          {subjectLabel(item.subject) && (
                            <span class="memory-fact-category memory-subject-tag">{subjectLabel(item.subject)}</span>
                          )}
                          <span class="memory-fact-category">{t(`memory.group.${item.category}`)}</span>
                          <span class="memory-fact-category">{sourceLabel(item)}</span>
                          {item.visibility === 'private' && (
                            <span class="memory-fact-category memory-vis-private">
                              <Icon name="shield" size={11} />
                              {t('memory.vis.private')}
                            </span>
                          )}
                          {item.visibility === 'shared' && (
                            <span class="memory-fact-category">{t('memory.vis.shared')}</span>
                          )}
                          {item.score != null && item.score > 0 && (
                            <span class="memory-fact-category memory-search-score mono">{Math.round(Math.min(1, item.score) * 100)}%</span>
                          )}
                        </div>
                      </div>
                      <span class="memory-entry-actions">
                        {item.source.kind === 'fact' && editId !== item.id && (
                          <button
                            type="button"
                            class="icon-btn"
                            title={t('memory.factEdit')}
                            aria-label={t('memory.factEdit')}
                            onClick={() => {
                              setEditId(item.id)
                              setEditDraft(item.text)
                              setEditVis(item.visibility || 'personal_circle')
                            }}
                          >
                            <Icon name="pencil" size={13} />
                          </button>
                        )}
                        {item.deletable !== false && item.source.kind !== 'external' && item.source.kind !== 'event' && (
                          <button
                            type="button"
                            class="icon-btn memory-entry-del"
                            title={t('memory.entryDelete')}
                            aria-label={t('memory.entryDelete')}
                            onClick={() => void removeRawItem(item)}
                          >
                            <Icon name="trash" size={13} />
                          </button>
                        )}
                      </span>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          )}
        </div>
      ) : (
        <>
          <article class="card memory-card memory-narrative-card">
            <div class="memory-card-head">
              <div class="memory-card-id">
                <Icon name="sparkles" size={15} />
                <span class="memory-card-name">{t('memory.narrativeTitle')}</span>
                {narrative.stale && hasMaterial && !editing && (
                  <span class="memory-card-count">{t('memory.narrativeStale')}</span>
                )}
              </div>
              <div class="memory-card-tools">
                {editing ? (
                  <>
                    <button type="button" class="btn small ghost" disabled={saving} onClick={() => setEditing(false)}>
                      {t('common.cancel')}
                    </button>
                    <button type="button" class="btn small primary" disabled={saving} onClick={() => void saveNarrative()}>
                      {saving ? t('memory.saving') : t('common.save')}
                    </button>
                  </>
                ) : (
                  <>
                    {(hasMaterial || hasProse) && (
                      <button
                        type="button"
                        class="btn small ghost"
                        disabled={synthesizing}
                        onClick={() => void refreshNarrative()}
                      >
                        <Icon name="sparkles" size={13} />
                        {synthesizing ? t('memory.narrativeRefreshing') : t('memory.narrativeRefresh')}
                      </button>
                    )}
                    {hasProse && (
                      <button type="button" class="btn small" onClick={openEditor}>
                        {t('memory.edit')}
                      </button>
                    )}
                  </>
                )}
              </div>
            </div>

            {editing ? (
              <textarea
                class="input memory-prose-editor"
                aria-label={t('memory.narrativeTitle')}
                placeholder={t('memory.narrativePlaceholder')}
                value={draft}
                onInput={(e) => setDraft((e.target as HTMLTextAreaElement).value)}
                rows={Math.min(18, Math.max(6, draft.split('\n').length + 2))}
              />
            ) : hasProse ? (
              <>
                <div class="memory-prose">
                  <Markdown text={cleanNarrative} />
                </div>
                <p class="dim memory-card-note">{t('memory.narrativeSyncNote')}</p>
              </>
            ) : (
              <div class="memory-narrative-compact">
                <p class="dim">{t('memory.overviewEmpty')}</p>
                <div class="memory-narrative-empty-actions">
                  {hasMaterial && (
                    <button
                      type="button"
                      class="btn small primary"
                      disabled={synthesizing}
                      onClick={() => void refreshNarrative()}
                    >
                      {synthesizing ? t('memory.narrativeRefreshing') : t('memory.narrativeRefresh')}
                    </button>
                  )}
                  <button type="button" class="btn small" onClick={openEditor}>
                    {t('memory.narrativeWrite')}
                  </button>
                </div>
              </div>
            )}
          </article>

          <form class="memory-quick-add" onSubmit={(e) => void addFact(e)}>
            <input
              ref={addInputRef}
              class="memory-quick-input"
              type="text"
              value={newFact}
              placeholder={t('memory.factAddPlaceholder')}
              aria-label={t('memory.factAdd')}
              onInput={(e) => setNewFact((e.target as HTMLInputElement).value)}
            />
            <div class="memory-quick-tools">
              <select
                class="memory-fact-select"
                value={quickTopic}
                aria-label={t('memory.factCategory')}
                onChange={(e) => setQuickTopic((e.target as HTMLSelectElement).value as QuickTopicId)}
              >
                {QUICK_TOPICS.map((tp) => (
                  <option key={tp.id} value={tp.id}>{t(tp.labelKey)}</option>
                ))}
              </select>
              {quickTopic === 'projects' && (
                projectNames.length > 0 ? (
                  <select
                    class="memory-fact-select"
                    value={selectedProject}
                    aria-label={t('memory.projectSelect')}
                    onChange={(e) => setSelectedProject((e.target as HTMLSelectElement).value)}
                  >
                    {projectNames.map((pn) => (
                      <option key={pn} value={pn}>{pn}</option>
                    ))}
                  </select>
                ) : (
                  <input
                    type="text"
                    class="input memory-quick-project"
                    value={selectedProject}
                    placeholder={t('memory.projectPlaceholder')}
                    aria-label={t('memory.projectPlaceholder')}
                    onInput={(e) => setSelectedProject((e.target as HTMLInputElement).value)}
                  />
                )
              )}
              <button
                type="button"
                class={`btn small memory-vis-btn${newVisibility === 'private' ? ' is-private' : ''}`}
                title={t('memory.visToggleTip', { vis: t(`memory.vis.${newVisibility}`) })}
                aria-label={t('memory.visToggleTip', { vis: t(`memory.vis.${newVisibility}`) })}
                onClick={() => setNewVisibility((v) => nextVis(v))}
              >
                <Icon name={visIcon(newVisibility)} size={13} />
                <span>{t(`memory.vis.${newVisibility}`)}</span>
              </button>
              <button type="submit" class="btn small primary" disabled={factBusy || newFact.trim() === ''}>
                {t('memory.factAddButton')}
              </button>
            </div>
          </form>

          <section class="card memory-card memory-collection">
            <div class="memory-card-head memory-collection-head">
              <div class="memory-filter-pills" role="tablist" aria-label={t('memory.collectionTitle')}>
                {([
                  { id: 'all', label: t('memory.filter.all'), count: allItems.length },
                  { id: 'you', label: t('memory.topic.you'), count: countsBySubject.you.length },
                  { id: 'self', label: t('memory.topic.self'), count: countsBySubject.self.length },
                  { id: 'world', label: t('memory.topic.world'), count: countsBySubject.world.length },
                  { id: 'projects', label: t('memory.topic.projects'), count: countsBySubject.projects.length },
                ] as const).map((pill) => (
                  <button
                    key={pill.id}
                    type="button"
                    role="tab"
                    aria-selected={filter === pill.id}
                    class={`memory-filter-pill${filter === pill.id ? ' active' : ''}`}
                    onClick={() => setFilter(pill.id)}
                  >
                    <span>{pill.label}</span>
                    <span class="memory-filter-count mono">{pill.count}</span>
                  </button>
                ))}
              </div>
            </div>

            {shownItems.length === 0 ? (
              <div class="memory-collection-empty">
                <p class="dim">{t('memory.archiveEmptyHint')}</p>
                {allItems.length === 0 && (
                  <div class="memory-starters">
                    <button type="button" class="memory-starter-chip" onClick={() => pickStarter(t('memory.starter.pref'), 'preferences')}>
                      {t('memory.starter.pref')}
                    </button>
                    <button type="button" class="memory-starter-chip" onClick={() => pickStarter(t('memory.starter.stack'), 'world')}>
                      {t('memory.starter.stack')}
                    </button>
                    <button type="button" class="memory-starter-chip" onClick={() => pickStarter(t('memory.starter.name'), 'you')}>
                      {t('memory.starter.name')}
                    </button>
                  </div>
                )}
              </div>
            ) : (
              <ul class="memory-entries">
                {shownItems.map((item) => (
                  <li key={item.id} class="memory-entry">
                    <div class="memory-entry-main">
                      {editId === item.id && item.source.kind === 'fact' ? (
                        <div class="memory-inline-edit">
                          <input
                            class="input"
                            type="text"
                            value={editDraft}
                            aria-label={t('memory.factEdit')}
                            onInput={(e) => setEditDraft((e.target as HTMLInputElement).value)}
                            onKeyDown={(e) => {
                              if (e.key === 'Escape') setEditId(null)
                              else if (e.key === 'Enter' && !e.isComposing && e.keyCode !== 229) void saveFactEdit(item)
                            }}
                          />
                          <select
                            class="memory-fact-select"
                            aria-label={t('memory.visibilityLabel')}
                            value={editVis}
                            onChange={(e) => setEditVis((e.target as HTMLSelectElement).value)}
                          >
                            <option value="private">{t('memory.vis.private')}</option>
                            <option value="personal_circle">{t('memory.vis.personal_circle')}</option>
                            <option value="shared">{t('memory.vis.shared')}</option>
                          </select>
                          <button type="button" class="btn small primary" disabled={factBusy || !editDraft.trim()} onClick={() => void saveFactEdit(item)}>
                            {t('common.save')}
                          </button>
                          <button type="button" class="btn small ghost" onClick={() => setEditId(null)}>
                            {t('common.cancel')}
                          </button>
                        </div>
                      ) : (
                        <span class="memory-entry-text">{item.text}</span>
                      )}
                      <div class="memory-org-meta">
                        {filter === 'all' && subjectLabel(item.subject) && (
                          <span class="memory-fact-category memory-subject-tag">{subjectLabel(item.subject)}</span>
                        )}
                        <span class="memory-fact-category">{t(`memory.group.${item.category}`)}</span>
                        {item.visibility === 'private' && (
                          <span class="memory-fact-category memory-vis-private">
                            <Icon name="shield" size={11} />
                            {t('memory.vis.private')}
                          </span>
                        )}
                        {item.visibility === 'shared' && (
                          <span class="memory-fact-category">{t('memory.vis.shared')}</span>
                        )}
                        {item.badge && item.badge !== item.subject?.slice('project:'.length) && (
                          <span class="memory-fact-category">{item.badge}</span>
                        )}
                        {item.source.kind !== 'fact' && (
                          <span class="memory-fact-category">{sourceLabel(item)}</span>
                        )}
                        {item.updatedAt ? (
                          <span class="memory-fact-category">
                            {new Date(item.updatedAt * 1000).toLocaleDateString()}
                          </span>
                        ) : null}
                      </div>
                    </div>
                    <span class="memory-entry-actions">
                      {item.source.kind === 'fact' && editId !== item.id && (
                        <>
                          <button
                            type="button"
                            class={`icon-btn${item.visibility === 'private' ? ' is-private-icon' : ''}`}
                            disabled={factBusy}
                            title={t('memory.visToggleTip', { vis: t(`memory.vis.${item.visibility || 'personal_circle'}`) })}
                            aria-label={t('memory.visToggleTip', { vis: t(`memory.vis.${item.visibility || 'personal_circle'}`) })}
                            onClick={() => void toggleFactVisibility(item)}
                          >
                            <Icon name={visIcon(item.visibility)} size={13} />
                          </button>
                          <button
                            type="button"
                            class="icon-btn"
                            title={t('memory.factEdit')}
                            aria-label={t('memory.factEdit')}
                            onClick={() => {
                              setEditId(item.id)
                              setEditDraft(item.text)
                              setEditVis(item.visibility || 'personal_circle')
                            }}
                          >
                            <Icon name="pencil" size={13} />
                          </button>
                        </>
                      )}
                      {item.deletable !== false && item.source.kind !== 'external' && item.source.kind !== 'event' && (
                        <button
                          type="button"
                          class="icon-btn memory-entry-del"
                          title={t('memory.entryDelete')}
                          aria-label={t('memory.entryDelete')}
                          onClick={() => void removeRawItem(item)}
                        >
                          <Icon name="trash" size={13} />
                        </button>
                      )}
                    </span>
                  </li>
                ))}
              </ul>
            )}
          </section>

          <footer class="memory-archive-bar">
            <span class="dim memory-archive-label">{t('memory.archiveBarLabel')}</span>
            <button type="button" class="memory-archive-link" onClick={() => onOpenAdvanced('vault')}>
              <Icon name="folder" size={12} />
              <span>{t('memory.vault')}</span>
            </button>
            <button type="button" class="memory-archive-link" onClick={() => onOpenAdvanced('status')}>
              <Icon name="activity" size={12} />
              <span>{t('memory.status')}</span>
            </button>
            <button type="button" class="memory-archive-link" onClick={() => onOpenAdvanced('graph')}>
              <Icon name="orbit" size={12} />
              <span>{t('memory.graph')}</span>
            </button>
            <button type="button" class="memory-archive-link" onClick={() => onOpenAdvanced('daily')}>
              <Icon name="clock" size={12} />
              <span>{t('memory.daily')}</span>
            </button>
            {legacyHasContent && (
              <button type="button" class="memory-archive-link" onClick={() => onOpenAdvanced('user')}>
                <Icon name="file-text" size={12} />
                <span>{t('memory.legacyArchive')}</span>
              </button>
            )}
          </footer>
        </>
      )}
    </div>
  )
}

/** Which surfaces get a count in the tab strip. */
function tabCount(k: Tab, counts: { user: number; memory: number; topics: number; daily: number }): number | null {
  if (k === 'user') return counts.user
  if (k === 'memory') return counts.memory
  if (k === 'topics') return counts.topics
  if (k === 'daily') return counts.daily
  return null
}

/** One bar: the mark, the page name, the counts, then the node clock, refresh,
 *  and the quiet Advanced toggle. */
function MemoryHead({
  summary,
  nodeOffset,
  onRefresh,
  advanced,
  onToggleAdvanced,
}: {
  summary?: string
  nodeOffset?: number
  onRefresh?(): void
  advanced?: boolean
  onToggleAdvanced?(): void
}) {
  return (
    <header class="memory-head">
      <Icon name="orbit" size={16} class="memory-head-icon" />
      <h1 class="memory-head-title">{t('memory.title')}</h1>
      {summary && (
        <p class="memory-head-meta" title={t('memory.subtitle')}>
          {summary}
        </p>
      )}
      <div class="memory-head-tools">
        {advanced && nodeOffset != null && <NodeClock offset={nodeOffset} />}
        {onRefresh && (
          <button class="icon-btn" title={t('memory.refresh')} aria-label={t('memory.refresh')} onClick={onRefresh}>
            <Icon name="refresh" />
          </button>
        )}
        {onToggleAdvanced && (
          <button
            type="button"
            class={`btn small ghost memory-adv-btn${advanced ? ' is-open' : ''}`}
            aria-expanded={advanced}
            onClick={onToggleAdvanced}
          >
            {t('memory.advanced')}
            <Icon name={advanced ? 'chevron-down' : 'chevron-right'} size={13} />
          </button>
        )}
      </div>
    </header>
  )
}

/** The node's wall clock, ticking on its own. It used to live in the page
 *  state, which re-rendered — and re-laid-out — the whole graph once a
 *  second. */
function NodeClock({ offset }: { offset: number }) {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(id)
  }, [])
  return (
    <span class="memory-clock mono" title={t('memory.nodeTime')} data-testid="node-clock">
      {new Date(now + offset).toLocaleString()}
    </span>
  )
}

/** The char budget as a thin bar: the counter says how much, the bar says how
 *  close to the cap — the one thing a bare number hides. */
function UsageMeter({ chars, limit }: { chars: number; limit: number }) {
  if (!limit || limit <= 0) return null
  const pct = Math.min(100, Math.round((chars / limit) * 100))
  return (
    <span
      class={`memory-usage${pct >= 90 ? ' hot' : ''}`}
      role="img"
      aria-label={t('memory.usageTip', { chars, limit })}
      title={t('memory.usageTip', { chars, limit })}
    >
      <i style={{ width: `${pct}%` }} />
    </span>
  )
}

/** USER.md / MEMORY.md / a topic file / a project file as editable § entries.
 *  Entries the Dreamer promoted out of the daily logs carry a `[from:…]`
 *  marker: the card strips it from the text, shows it as a badge, and gives
 *  the entry per-row fix / delete shortcuts so a weak signal that slipped in
 *  can be corrected without rewriting the file. */
function MemoryFileView({
  file,
  content,
  version,
  fresh,
  limit,
  reload,
}: {
  file: 'user' | 'memory'
  content: string
  version: string
  /** Entries the agent added since the previous load (see MemoryView). */
  fresh: Set<string>
  limit: number
  reload(): void
}) {
  const [editing, setEditing] = useState(false)
  const [draft, setDraft] = useState('')
  const baseVersion = useRef('')
  const [saving, setSaving] = useState(false)

  const entries = parseEntries(content)

  /** Rebuild the whole file from entries and persist (whole-file PUT). */
  async function persistEntries(next: string[]) {
    try {
      await api.saveMemory(file, next.join('\n§\n'), version)
      toast(t('memory.saved'), 'success')
      reload()
      return true
    } catch (e) {
      memorySaveError(e)
      return false
    }
  }

  async function save() {
    if (saving) return
    setSaving(true)
    try {
      await api.saveMemory(file, draft, baseVersion.current)
      toast(t('memory.saved'), 'success')
      setEditing(false)
      reload()
    } catch (e) {
      memorySaveError(e)
    } finally {
      setSaving(false)
    }
  }

  if (editing) {
    return (
      <MemoryEditor
        name={FILE_NAME[file]}
        value={draft}
        onInput={setDraft}
        chars={countChars(draft)}
        limit={limit}
        saving={saving}
        onCancel={() => setEditing(false)}
        onSave={save}
      />
    )
  }

  return (
    <MemoryFileCard
      name={FILE_NAME[file]}
      entries={entries}
      fresh={fresh}
      persist={persistEntries}
      chars={countChars(content)}
      limit={limit}
      onEdit={() => {
        baseVersion.current = version
        setDraft(content)
        setEditing(true)
      }}
    />
  )
}

/** The editor for a whole file: the same head as the read card, a monospace
 *  well, and the save/cancel pair where the eye expects it. */
function MemoryEditor({
  name,
  value,
  onInput,
  chars,
  limit,
  hint,
  saving,
  onCancel,
  onSave,
}: {
  name: string
  value: string
  onInput(v: string): void
  chars: number
  limit: number
  hint?: string
  saving: boolean
  onCancel(): void
  onSave(): void
}) {
  const over = limit > 0 && chars > limit
  return (
    <div class="card memory-card memory-editor">
      <div class="memory-card-head">
        <span class="memory-card-name mono">{name}</span>
        <UsageMeter chars={chars} limit={limit} />
        <span class={`memory-counter mono${over ? ' over' : ''}`}>
          {limit > 0 ? `${chars} / ${limit}` : t('memory.charsN', { n: chars })}
        </span>
        <div class="memory-card-tools">
          <button class="btn small ghost" disabled={saving} onClick={onCancel}>
            {t('common.cancel')}
          </button>
          <button class="btn small primary" disabled={saving || over} onClick={onSave}>
            {saving ? t('memory.saving') : t('common.save')}
          </button>
        </div>
      </div>
      <textarea
        class="input memory-textarea mono"
        aria-label={`${t('memory.edit')} ${name}`}
        value={value}
        onInput={(e) => onInput((e.target as HTMLTextAreaElement).value)}
        rows={Math.min(22, Math.max(10, value.split('\n').length + 2))}
        spellcheck={false}
      />
      {hint && <p class="hint memory-editor-hint">{hint}</p>}
    </div>
  )
}

/** One §-entry file as a single card: file name, entry count, budget meter,
 *  filter and the edit verb share the head; the rows below are the entries
 *  themselves; the add field closes the card. Shared by USER.md, MEMORY.md,
 *  topic files and project memory so every list offers the same powers. */
function MemoryFileCard({
  name,
  entries,
  fresh,
  persist,
  chars,
  limit,
  onEdit,
  actions,
}: {
  name: string
  entries: string[]
  fresh?: Set<string>
  persist(next: string[]): Promise<boolean>
  chars: number
  limit: number
  onEdit(): void
  /** Extra head verbs (delete this topic, …). */
  actions?: ComponentChildren
}) {
  const [query, setQuery] = useState('')
  const [fixIdx, setFixIdx] = useState<number | null>(null)
  const originalEntry = useRef('')
  const [fixDraft, setFixDraft] = useState('')
  const [newEntry, setNewEntry] = useState('')
  const [busy, setBusy] = useState(false)

  const q = query.trim().toLowerCase()
  const visible = entries.map((e, i) => ({ e, i })).filter(({ e }) => q === '' || e.toLowerCase().includes(q))

  async function remove(i: number) {
    const ok = await confirmDialog({
      title: t('memory.entryDeleteTitle'),
      message: t('memory.entryDeleteMsg'),
    })
    if (!ok) return
    await persist(entries.filter((_, idx) => idx !== i))
  }

  async function saveFix(i: number) {
    if (entries[i] !== originalEntry.current) {
      toast(t('memory.conflict'), 'error')
      return
    }
    const text = fixDraft.trim()
    if (text === '') {
      const ok = await confirmDialog({
        title: t('memory.entryDeleteTitle'),
        message: t('memory.entryDeleteMsg'),
      })
      if (!ok) return
    }
    const next = entries.slice()
    if (text === '') next.splice(i, 1)
    else next[i] = text
    if (await persist(next)) setFixIdx(null)
  }

  async function add() {
    const text = newEntry.trim()
    if (!text || busy) return
    setBusy(true)
    try {
      if (await persist([...entries, text])) setNewEntry('')
    } finally {
      setBusy(false)
    }
  }

  return (
    <div class="card memory-card">
      <div class="memory-card-head">
        <div class="memory-card-id">
          <span class="memory-card-name mono" title={name}>
            {name}
          </span>
          <span class="memory-card-count">{t('memory.entriesN', { n: entries.length })}</span>
        </div>
        <div class="memory-card-budget">
          <UsageMeter chars={chars} limit={limit} />
          {limit > 0 && (
            <span class="memory-counter mono">
              {chars} / {limit}
            </span>
          )}
        </div>
        <div class="memory-card-tools">
          {entries.length > 0 && (
            <label class="memory-filter">
              <Icon name="search" size={13} />
              <input
                type="search"
                aria-label={t('memory.search')}
                placeholder={t('memory.search')}
                value={query}
                onInput={(e) => setQuery((e.target as HTMLInputElement).value)}
              />
            </label>
          )}
          {actions}
          <button class="btn small" onClick={onEdit}>
            {t('memory.edit')}
          </button>
        </div>
      </div>

      {entries.length === 0 ? (
        <p class="dim memory-empty">{t('memory.empty')}</p>
      ) : visible.length === 0 ? (
        <p class="dim memory-empty">{t('memory.noMatches')}</p>
      ) : (
        <ul class="memory-entries">
          {visible.map(({ e, i }) => {
            const fromLog = fromLogSource(e)
            const category = e.match(/^\[fact:(identity|preference|personal|environment|convention|project):/)?.[1]
            return (
              <li key={i} class={`memory-entry${fresh?.has(e) ? ' fresh' : ''}`}>
                <span class="memory-entry-idx mono" aria-hidden="true">
                  {String(i + 1).padStart(2, '0')}
                </span>
                <div class="memory-entry-main">
                  {fixIdx === i ? (
                    <>
                      <textarea
                        class="input memory-entry-editbox mono"
                        aria-label={t('memory.edit')}
                        rows={3}
                        value={fixDraft}
                        onInput={(ev) => setFixDraft((ev.target as HTMLTextAreaElement).value)}
                        spellcheck={false}
                      />
                      <div class="memory-entry-fix">
                        <button class="btn small ghost" onClick={() => setFixIdx(null)}>
                          {t('common.cancel')}
                        </button>
                        <button class="btn small primary" onClick={() => saveFix(i)}>
                          {t('common.save')}
                        </button>
                      </div>
                    </>
                  ) : (
                    <span class="memory-entry-text" title={stripFromMarker(e)}>
                      {stripFromMarker(e)}
                    </span>
                  )}
                  {category && fixIdx !== i && <span class="memory-fact-category">{t(`memory.category.${category}`)}</span>}
                  {fromLog && fixIdx !== i && (
                    <span class="badge from-log" title={t('memory.fromLogTip')}>
                      {t('memory.fromLog')}
                    </span>
                  )}
                </div>
                {fixIdx !== i && (
                  <span class="memory-entry-actions">
                    <button
                      class="icon-btn"
                      title={t('memory.edit')}
                      aria-label={t('memory.edit')}
                      onClick={() => {
                        originalEntry.current = e
                        setFixIdx(i)
                        setFixDraft(e)
                      }}
                    >
                      <Icon name="pencil" size={13} />
                    </button>
                    <button
                      class="icon-btn memory-entry-del"
                      title={t('memory.entryDelete')}
                      aria-label={t('memory.entryDelete')}
                      onClick={() => remove(i)}
                    >
                      <Icon name="trash" size={13} />
                    </button>
                  </span>
                )}
              </li>
            )
          })}
        </ul>
      )}

      <div class="memory-add-row">
        <input
          class="input"
          type="text"
          placeholder={t('memory.addPlaceholder')}
          aria-label={t('memory.add')}
          value={newEntry}
          onInput={(e) => setNewEntry((e.target as HTMLInputElement).value)}
          onKeyDown={(e) => {
            if (e.key === 'Enter' && !e.isComposing && e.keyCode !== 229) add()
          }}
        />
        <button class="btn small" disabled={!newEntry.trim() || busy} onClick={add}>
          {t('memory.add')}
        </button>
      </div>
    </div>
  )
}

/** DREAMS.md — the Dreamer's diary. Read-only at a glance; opening the
 *  editor asks for confirmation (it is free-form prose, not § entries). */
function DreamsView({ content, version, truncated, reload }: { content: string; version: string; truncated: boolean; reload(): void }) {
  const [editing, setEditing] = useState(false)
  const [draft, setDraft] = useState('')
  const baseVersion = useRef('')
  const [saving, setSaving] = useState(false)

  async function startEdit() {
    if (truncated) return
    const ok = await confirmDialog({
      title: t('memory.dreamsEditTitle'),
      message: t('memory.dreamsEditMsg'),
      danger: false,
      confirmLabel: t('memory.edit'),
    })
    if (!ok) return
    baseVersion.current = version
    setDraft(content)
    setEditing(true)
  }

  async function save() {
    if (saving) return
    setSaving(true)
    try {
      await api.saveMemory('dreams', draft, baseVersion.current)
      toast(t('memory.saved'), 'success')
      setEditing(false)
      reload()
    } catch (e) {
      memorySaveError(e)
    } finally {
      setSaving(false)
    }
  }

  if (editing) {
    return (
      <MemoryEditor
        name="DREAMS.md"
        value={draft}
        onInput={setDraft}
        chars={[...draft].length}
        limit={0}
        hint={t('memory.dreamsEditHint')}
        saving={saving}
        onCancel={() => setEditing(false)}
        onSave={save}
      />
    )
  }

  return (
    <div class="card memory-card">
      <div class="memory-card-head">
        <span class="memory-card-name mono">DREAMS.md</span>
        <span class="dim memory-card-count">{t('memory.charsN', { n: [...content].length })}</span>
        <div class="memory-card-tools">
          <button class="btn small" disabled={truncated} onClick={startEdit}>
            {t('memory.edit')}
          </button>
        </div>
      </div>
      {truncated && <p class="gate-error">{t('memory.dreamsTooLarge')}</p>}
      {content ? (
        <pre class="memory-content mono">{content}</pre>
      ) : (
        <p class="dim memory-empty">{t('memory.empty')}</p>
      )}
    </div>
  )
}

/** An empty pane: the icon names the surface, the line says what to do next.
 *  It is not a bare sentence floating in a card. */
function MemoryPlaceholder({
  icon,
  text,
  children,
}: {
  icon: IconName
  text: string
  children?: ComponentChildren
}) {
  return (
    <div class="card memory-card memory-placeholder">
      <Icon name={icon} size={20} />
      <p class="dim">{text}</p>
      {children}
    </div>
  )
}

/** The left rail shared by topics / daily / projects: a title with a count, a
 *  scrollable list, and an optional foot (create a topic, prune the diary). */
function MemoryRail({
  title,
  count,
  foot,
  children,
}: {
  title: string
  count?: number
  foot?: ComponentChildren
  children: ComponentChildren
}) {
  return (
    <aside class="card memory-rail">
      <div class="memory-rail-head">
        <span class="memory-rail-title">{title}</span>
        {count != null && <span class="mono dim memory-rail-count">{count}</span>}
      </div>
      <div class="memory-rail-list">{children}</div>
      {foot && <div class="memory-rail-foot">{foot}</div>}
    </aside>
  )
}

/** topics/*.md — the selective-load memory files. The rail picks one (the
 *  first is open by default, like the diary), typing a name creates a new
 *  one, and the card edits it in place. */
function TopicsView({ topics, selectedName, limit, reload }: { topics: TopicFile[]; selectedName?: string; limit: number; reload(): void }) {
  const [selected, setSelected] = useState<string>(selectedName ?? '')
  useEffect(() => { if (selectedName) setSelected(selectedName) }, [selectedName])
  const [newName, setNewName] = useState('')
  const [editing, setEditing] = useState(false)
  const [draft, setDraft] = useState('')
  const baseVersion = useRef('')
  const [saving, setSaving] = useState(false)

  const current = topics.find((tp) => tp.name === selected) ?? topics[0] ?? null

  function open(name: string) {
    setSelected(name)
    setEditing(false)
  }

  async function create() {
    const name = newName.trim()
    if (!name || saving) return
    setSaving(true)
    try {
      await api.saveMemoryTopic(name, '')
      toast(t('memory.topicSaved'), 'success')
      setNewName('')
      reload()
      setSelected(name)
    } catch (e) {
      memorySaveError(e)
    } finally {
      setSaving(false)
    }
  }

  async function remove(name: string) {
    const ok = await confirmDialog({
      title: t('memory.topicDeleteTitle'),
      message: t('memory.topicDeleteMsg', { name }),
    })
    if (!ok) return
    try {
      await api.deleteMemoryTopic(name)
      toast(t('memory.topicDeleted'), 'success')
      if (selected === name) setSelected('')
      reload()
    } catch (e) {
      memorySaveError(e)
    }
  }

  async function save() {
    if (saving || !current) return
    setSaving(true)
    try {
      await api.saveMemoryTopic(current.name, draft, baseVersion.current)
      toast(t('memory.saved'), 'success')
      setEditing(false)
      reload()
    } catch (e) {
      memorySaveError(e)
    } finally {
      setSaving(false)
    }
  }

  /** Per-entry ops write the whole topic file back (same route as the editor). */
  async function persistEntries(next: string[]) {
    if (!current) return false
    try {
      await api.saveMemoryTopic(current.name, next.join('\n§\n'), current.version)
      toast(t('memory.saved'), 'success')
      reload()
      return true
    } catch (e) {
      memorySaveError(e)
      return false
    }
  }

  const createRow = (
    <div class="memory-empty-form">
      <input
        class="input mono"
        type="text"
        placeholder={t('memory.topicNewPlaceholder')}
        value={newName}
        onInput={(e) => setNewName((e.target as HTMLInputElement).value)}
        onKeyDown={(e) => {
          if (e.key === 'Enter' && !e.isComposing && e.keyCode !== 229) create()
        }}
      />
      <button class="btn small" disabled={!newName.trim() || saving} onClick={create}>
        {t('memory.topicNew')}
      </button>
    </div>
  )

  // No topics yet: one card that both explains the surface and owns the
  // create field, instead of an empty rail beside an empty pane.
  if (topics.length === 0) {
    return (
      <MemoryPlaceholder icon="folder" text={t('memory.topicsEmpty')}>
        {createRow}
      </MemoryPlaceholder>
    )
  }

  return (
    <div class="memory-split">
      <MemoryRail
        title={t('memory.topics')}
        count={topics.length}
        foot={
          <>
            <input
              class="input mono"
              type="text"
              placeholder={t('memory.topicNewPlaceholder')}
              value={newName}
              onInput={(e) => setNewName((e.target as HTMLInputElement).value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter' && !e.isComposing && e.keyCode !== 229) create()
              }}
            />
            <button class="btn small" disabled={!newName.trim() || saving} onClick={create}>
              {t('memory.topicNew')}
            </button>
          </>
        }
      >
        <ul class="memory-file-list">
          {topics.map((tp) => (
            <li key={tp.name}>
              <button
                class={`memory-file-item${current?.name === tp.name ? ' active' : ''}`}
                onClick={() => open(tp.name)}
              >
                <span class="memory-file-label">{tp.name}</span>
                <span class="memory-file-meta mono">{parseEntries(tp.content).length}</span>
              </button>
            </li>
          ))}
        </ul>
      </MemoryRail>
      <div class="memory-pane">
        {!current ? (
          <MemoryPlaceholder icon="folder" text={t('memory.topicPick')} />
        ) : editing && current.name === selected ? (
          <MemoryEditor
            name={`topics/${current.name}.md`}
            value={draft}
            onInput={setDraft}
            chars={countChars(draft)}
            limit={limit}
            hint={t('memory.editHint')}
            saving={saving}
            onCancel={() => setEditing(false)}
            onSave={save}
          />
        ) : (
          <MemoryFileCard
            key={current.name}
            name={`topics/${current.name}.md`}
            entries={parseEntries(current.content)}
            persist={persistEntries}
            chars={countChars(current.content)}
            limit={limit}
            onEdit={() => {
              setSelected(current.name)
              baseVersion.current = current.version ?? ''
              setDraft(current.content)
              setEditing(true)
            }}
            actions={
              <button class="btn small ghost memory-card-del" onClick={() => remove(current.name)}>
                {t('memory.topicDelete')}
              </button>
            }
          />
        )}
      </div>
    </div>
  )
}

/** daily/*.md — the warm-layer diary. Content stays read-only (the Dreamer
 *  owns the writes), but whole files can be deleted and the 30d-archive /
 *  90d-delete retention windows can be applied on demand. Newest first. */
function DailyView({ daily, selectedName, reload }: { daily: TopicFile[]; selectedName?: string; reload(): void }) {
  const [selected, setSelected] = useState<string>(selectedName ?? '')
  useEffect(() => { if (selectedName) setSelected(selectedName) }, [selectedName])
  const [pruning, setPruning] = useState(false)
  const current = daily.find((d) => d.name === selected) ?? daily[0] ?? null

  async function remove(name: string) {
    const ok = await confirmDialog({
      title: t('memory.dailyDeleteTitle'),
      message: t('memory.dailyDeleteMsg', { name }),
    })
    if (!ok) return
    try {
      await api.deleteMemoryDaily(name)
      toast(t('memory.dailyDeleted'), 'success')
      if (current?.name === name) setSelected('')
      reload()
    } catch (e) {
      memorySaveError(e)
    }
  }

  async function prune() {
    if (pruning) return
    const ok = await confirmDialog({
      title: t('memory.dailyPruneTitle'),
      message: t('memory.dailyPruneMsg'),
      danger: false,
      confirmLabel: t('memory.dailyPrune'),
    })
    if (!ok) return
    setPruning(true)
    try {
      await api.pruneMemoryDaily()
      toast(t('memory.dailyPruned'), 'success')
      reload()
    } catch (e) {
      memorySaveError(e)
    } finally {
      setPruning(false)
    }
  }

  if (daily.length === 0) {
    return (
      <MemoryPlaceholder icon="list-checks" text={t('memory.dailyEmpty')}>
        <p class="hint">{t('memory.dailyRetention')}</p>
      </MemoryPlaceholder>
    )
  }

  return (
    <div class="memory-split">
      <MemoryRail
        title={t('memory.daily')}
        count={daily.length}
        foot={
          <>
            <button class="btn small" disabled={pruning} onClick={prune}>
              {pruning ? t('memory.dailyPruning') : t('memory.dailyPrune')}
            </button>
            <p class="hint memory-rail-hint">{t('memory.dailyRetention')}</p>
          </>
        }
      >
        <ul class="memory-file-list">
          {daily.map((d) => (
            <li key={d.name} class="memory-file-row">
              <button
                class={`memory-file-item${current?.name === d.name ? ' active' : ''}`}
                onClick={() => setSelected(d.name)}
              >
                <span class="memory-file-label">{d.name}</span>
                <span class="memory-file-meta mono">{dayLines(d.content)}</span>
              </button>
              <button
                class="btn small ghost memory-file-del"
                title={t('memory.dailyDelete')}
                aria-label={`${t('memory.dailyDelete')} ${d.name}`}
                onClick={() => remove(d.name)}
              >
                <Icon name="x" size={13} />
              </button>
            </li>
          ))}
        </ul>
      </MemoryRail>
      <div class="memory-pane">
        <div class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name mono">{current ? `daily/${current.name}.md` : 'daily'}</span>
            {current && <span class="dim memory-card-count">{t('memory.entriesN', { n: dayLines(current.content) })}</span>}
            <span class="dim memory-card-hint memory-card-tools">{t('memory.dailyHint')}</span>
          </div>
          {current ? (
            current.content ? (
              <pre class="memory-content mono">{current.content}</pre>
            ) : (
              <p class="dim memory-empty">{t('memory.empty')}</p>
            )
          ) : (
            <p class="dim memory-empty">{t('memory.dailyEmpty')}</p>
          )}
        </div>
      </div>
    </div>
  )
}

/** Per-project MEMORY.md: pick a project, read or rewrite its memory with
 *  the configured project cap. */
function ProjectsView({ selectedName, defaultLimit, refreshKey, reload }: { selectedName?: string; defaultLimit: number; refreshKey: number; reload(): void }) {
  const [list, setList] = useState<ProjectDetail[] | null>(null)
  const [selected, setSelected] = useState(selectedName ?? '')
  useEffect(() => { if (selectedName) setSelected(selectedName) }, [selectedName])
  const [mem, setMem] = useState<ProjectMemory | null>(null)
  const [loadErr, setLoadErr] = useState('')
  const [editing, setEditing] = useState(false)
  const [draft, setDraft] = useState('')
  const baseVersion = useRef('')
  const [saving, setSaving] = useState(false)

  useEffect(() => {
    let alive = true
    api
      .projects()
      .then((p) => { if (alive) setList(p.detail?.length ? p.detail : p.projects.map((name) => ({ name }) as ProjectDetail)) })
      .catch((e: unknown) => { if (alive) setLoadErr(e instanceof Error ? e.message : String(e)) })
    return () => { alive = false }
  }, [refreshKey])

  const current = useMemo(
    () => list?.find((p) => p.name === selected) ?? list?.[0] ?? null,
    [list, selected],
  )

  useEffect(() => {
    const name = current?.name
    if (!name) {
      setMem(null)
      return
    }
    setLoadErr('')
    let alive = true
    api
      .projectMemory(name)
      .then((value) => { if (alive) setMem(value) })
      .catch((e: unknown) => { if (alive) setLoadErr(e instanceof Error ? e.message : String(e)) })
    return () => { alive = false }
  }, [current?.name, refreshKey])

  async function save() {
    if (saving || !current) return
    setSaving(true)
    try {
      await api.saveProjectMemory(current.name, draft, baseVersion.current)
      toast(t('memory.saved'), 'success')
      setEditing(false)
      reload()
    } catch (e) {
      memorySaveError(e)
    } finally {
      setSaving(false)
    }
  }

  /** Per-entry ops write the whole project file back (same route as the editor). */
  async function persistEntries(next: string[]) {
    if (!current) return false
    try {
      await api.saveProjectMemory(current.name, next.join('\n§\n'), mem?.version)
      toast(t('memory.saved'), 'success')
      reload()
      return true
    } catch (e) {
      memorySaveError(e)
      return false
    }
  }

  const limit = mem?.limit ?? defaultLimit

  if (loadErr && !list) {
    return <MemoryPlaceholder icon="layout" text={loadErr} />
  }
  if (!list) return <MemoryPlaceholder icon="layout" text={t('common.loading')} />
  if (list.length === 0) return <MemoryPlaceholder icon="layout" text={t('memory.projectsEmpty')} />

  return (
    <div class="memory-split">
      <MemoryRail title={t('memory.projects')} count={list.length}>
        <ul class="memory-file-list">
          {list.map((p) => (
            <li key={p.name}>
              <button
                class={`memory-file-item${current?.name === p.name ? ' active' : ''}`}
                onClick={() => { setEditing(false); setSelected(p.name) }}
              >
                <span class="memory-file-label">{p.name}</span>
                {p.memory_entries != null && <span class="memory-file-meta mono">{p.memory_entries}</span>}
              </button>
            </li>
          ))}
        </ul>
      </MemoryRail>

      <div class="memory-pane">
        {loadErr && <p class="gate-error">{loadErr}</p>}
        {!current ? (
          <MemoryPlaceholder icon="layout" text={t('memory.projectPick')} />
        ) : loadErr && (!mem || mem.project !== current.name) ? (
          <MemoryPlaceholder icon="layout" text={loadErr} />
        ) : !mem || mem.project !== current.name ? (
          <MemoryPlaceholder icon="layout" text={t('common.loading')} />
        ) : editing && current.name === selected ? (
          <MemoryEditor
            name={current.name}
            value={draft}
            onInput={setDraft}
            chars={countChars(draft)}
            limit={limit}
            hint={t('memory.editHint')}
            saving={saving}
            onCancel={() => setEditing(false)}
            onSave={save}
          />
        ) : (
          <MemoryFileCard
            key={current.name}
            name={current.name}
            entries={parseEntries(mem.content)}
            persist={persistEntries}
            chars={countChars(mem.content)}
            limit={limit}
            onEdit={() => {
              setSelected(current.name)
              baseVersion.current = mem.version
              setDraft(mem.content)
              setEditing(true)
            }}
          />
        )}
      </div>
    </div>
  )
}

/** Retained long-term facts with stable IDs and explicit owning files. */
function GraphTab({ onOpen, refreshKey }: { onOpen(tab: Tab, name: string): void; refreshKey: number }) {
  useLocaleRerender()
  const change = useChangeSignal()
  const [tick, setTick] = useState(0)
  const [entities, setEntities] = useState(20)
  const { data: graph, error } = useAsync(() => api.memoryGraph(entities), [entities, tick, refreshKey], change)

  function openNode(n: MemoryGraphNode) {
    // Topics / projects / daily are tabs of this very page, so they switch
    // locally. A skill node is a different section, so it routes there.
    if (n.kind === 'topic') onOpen('topics', n.label)
    else if (n.kind === 'project') onOpen('projects', n.label)
    else if (n.kind === 'daily') onOpen('daily', '')
    else if (n.kind === 'skill') navigate({ view: 'settings', tab: 'skills' })
    else if (n.id === 'core:user') onOpen('user', '')
    else if (n.id === 'core:memory') onOpen('memory', '')
    else if (n.id === 'core:dreams') onOpen('dreams', '')
  }

  if (error)
    return (
      <ErrorState
        head={false}
        title={t('memory.graphTitle')}
        sub=""
        error={error}
        onRetry={() => setTick((v) => v + 1)}
      />
    )
  if (!graph) return <LoadingState head={false} title={t('memory.graphTitle')} sub="" />
  if (graph.nodes.length === 0) return <MemoryPlaceholder icon="orbit" text={t('memory.graphEmpty')} />
  const meta = graph.meta
  return <>
    {meta && <div class="mg-coverage">
      <span role="status">{t('memory.graph.factCount', { shown: meta.entities_shown, total: meta.entities_total })}</span>
      {meta.entities_shown < meta.entities_total && meta.entity_limit < meta.entity_max && <button type="button" class="btn small" disabled={entities > meta.entity_limit} onClick={() => setEntities(Math.min(meta.entity_max, meta.entities_total, meta.entity_limit * 2))}>{t('memory.graph.moreFacts')}</button>}
    </div>}
    <MemoryGraphView graph={graph} onOpen={openNode} onDeleted={() => setTick((v) => v + 1)} />
  </>
}

/** Entries promoted from the daily logs carry a `[from:…]` marker (e.g.
 *  `[from:daily]`) — returns the source label when present. */
function fromLogSource(entry: string): string | null {
  const m = entry.match(/\[from:([^\]]+)\]/)
  return m && m[1] ? m[1] : null
}

/** The marker is provenance, not prose: the row shows it as a badge, so the
 *  text itself is rendered without it. */
function stripFromMarker(entry: string): string {
  return entry.replace(/^\[fact:[a-z]+:[a-z0-9_.-]+\]\s*/, '').replace(/\s*\[from:[^\]]+\]/g, '')
}

/** Diary lines: the warm-layer files are bullet lists, so the useful count is
 *  the number of entries, not the character total. */
function dayLines(content: string): number {
  return content.split('\n').filter((l) => l.trim() !== '').length
}

/** Split a memory file into its §-separated entries — same parse the backend
 *  (memory.ParseMem) applies, mirrored here for rendering. */
function parseEntries(content: string): string[] {
  return content
    .split('§')
    .map((s) => s.trim())
    .filter((s) => s !== '')
}

/** Char count with the same measure as the backend cap (serialized length
 *  including separators). */
function countChars(content: string): number {
  const entries = parseEntries(content)
  return [...entries.join('\n§\n')].length
}

export type { MemoryFiles }

function OpenVaultTab({ refreshKey }: { refreshKey: number }) {
  const [docs, setDocs] = useState<AssistantVaultBrowseDoc[]>([])
  const [root, setRoot] = useState('')
  const [editor, setEditor] = useState<{ selected: AssistantVaultBrowseDoc | null; draft: string }>({
    selected: null,
    draft: '',
  })
  const { selected, draft } = editor
  const [saving, setSaving] = useState(false)
  const [busyAction, setBusyAction] = useState<'sync' | 'compact' | 'brain' | 'verify' | null>(null)
  const [mind, setMind] = useState<AssistantMindResponse | null>(null)
  const [brain, setBrain] = useState<AssistantBrainStatus | null>(null)
  const [conflicts, setConflicts] = useState<AssistantPrefConflict[]>([])
  const [vaultError, setVaultError] = useState('')
  const aliveRef = useAliveRef()
  const reqSeqRef = useRef(0)

  const load = async (forceVerify = false) => {
    const seq = ++reqSeqRef.current
    try {
      const [res, mindRes, confRes, brainRes] = await Promise.all([
        api.assistantVault(),
        api.assistantMind(forceVerify).catch(() => null),
        api.assistantPrefConflicts().catch(() => ({ ok: true, conflicts: [] as AssistantPrefConflict[] })),
        api.assistantBrainStatus().catch(() => null),
      ])
      if (!aliveRef.current || seq !== reqSeqRef.current) return
      setVaultError('')
      setRoot(res.root)
      const list: AssistantVaultBrowseDoc[] = res.docs && res.docs.length > 0
        ? res.docs
        : (res.profiles ?? []).map((p) => ({
            ...p,
            rel_path: `profile/${p.name}`,
            group: 'profile' as const,
          }))
      setDocs(list)
      if (mindRes) setMind(mindRes)
      if (brainRes) setBrain(brainRes)
      setConflicts(confRes.conflicts ?? [])
      setEditor((current) => {
        if (!current.selected) {
          const first = list[0] ?? null
          return { selected: first, draft: first ? first.content : '' }
        }
        const fresh = list.find((p) => p.rel_path === current.selected!.rel_path)
        if (!fresh) {
          const fallback = list[0] ?? null
          return { selected: fallback, draft: fallback ? fallback.content : '' }
        }
        return {
          selected: fresh,
          draft: current.draft === current.selected.content ? fresh.content : current.draft,
        }
      })
    } catch (err) {
      if (!aliveRef.current || seq !== reqSeqRef.current) return
      setVaultError(err instanceof Error ? err.message : String(err))
      toastError(err)
    }
  }

  useEffect(() => {
    void load(false)
  }, [refreshKey])

  const onSyncVault = async () => {
    if (busyAction) return
    setBusyAction('sync')
    try {
      const r = await api.assistantVaultSync()
      if (!aliveRef.current) return
      toast(t('assistant.vaultSynced', { n: r.synced }))
      await load()
    } catch (err) {
      if (!aliveRef.current) return
      setVaultError(err instanceof Error ? err.message : String(err))
      toastError(err)
    } finally {
      if (aliveRef.current) setBusyAction(null)
    }
  }

  const onCompactFractal = async () => {
    if (busyAction) return
    setBusyAction('compact')
    try {
      const r = await api.assistantFractalCompact()
      if (!aliveRef.current) return
      toast(t('assistant.fractalCompacted', { d: r.report?.daily_created ?? 0, w: r.report?.weekly_created ?? 0 }))
      await load()
    } catch (err) {
      if (!aliveRef.current) return
      setVaultError(err instanceof Error ? err.message : String(err))
      toastError(err)
    } finally {
      if (aliveRef.current) setBusyAction(null)
    }
  }

  const onSyncBrain = async () => {
    if (busyAction) return
    setBusyAction('brain')
    try {
      const r = await api.assistantBrainSyncNow()
      if (!aliveRef.current) return
      const ev = (r.results ?? []).reduce((acc, it) => acc + (it.events_applied ?? 0), 0)
      const vf = (r.results ?? []).reduce((acc, it) => acc + (it.vault_files_applied ?? 0), 0)
      toast(t('assistant.brainSynced', { ev, f: vf, m: r.mesh_peers_triggered ?? 0 }))
      await load()
    } catch (err) {
      if (!aliveRef.current) return
      setVaultError(err instanceof Error ? err.message : String(err))
      toastError(err)
    } finally {
      if (aliveRef.current) setBusyAction(null)
    }
  }

  const onVerifyChain = async () => {
    if (busyAction) return
    setBusyAction('verify')
    try {
      await load(true)
    } finally {
      if (aliveRef.current) setBusyAction(null)
    }
  }

  const onResolveConflict = async (id: string, acceptProposed: boolean) => {
    try {
      await api.assistantResolvePrefConflict(id, acceptProposed)
      if (!aliveRef.current) return
      await load()
    } catch (err) {
      if (!aliveRef.current) return
      setVaultError(err instanceof Error ? err.message : String(err))
      toastError(err)
    }
  }

  const onSave = async () => {
    if (!selected || saving) return
    setSaving(true)
    try {
      const res = await api.assistantSaveVaultDoc(selected.rel_path, selected.sha256, draft)
      if (!aliveRef.current) return
      const savedDoc = res.doc
      if (savedDoc) {
        setEditor((cur) =>
          cur.selected?.rel_path === savedDoc.rel_path
            ? { selected: savedDoc, draft: cur.draft === draft ? savedDoc.content : cur.draft }
            : cur,
        )
        toast(t('assistant.vaultSaved'))
        await load()
      }
    } catch (err) {
      if (!aliveRef.current) return
      if (err instanceof ApiError && err.status === 409) {
        toast(t('assistant.vaultConflict'), 'error')
      } else {
        toastError(err)
      }
    } finally {
      if (aliveRef.current) setSaving(false)
    }
  }

  const groupedDocs = (['profile', 'world', 'projects'] as const)
    .map((group) => ({ group, items: docs.filter((d) => d.group === group) }))
    .filter((g) => g.items.length > 0)

  return (
    <div class="memory-split">
      <MemoryRail
        title={t('memory.vault')}
        count={docs.length}
        foot={
          <div class="memory-vault-foot">
            {mind && (
              <div class="memory-vault-chain">
                <span class={`memory-chain-badge${mind.chain_ok ? '' : ' is-warn'}`}>
                  <Icon name={mind.chain_ok ? 'shield' : 'alert'} size={11} />
                  <span>{mind.chain_ok ? t('memory.mindChainOk') : t('memory.mindChainWarn')}</span>
                  {mind.events_verified > 0 && <span class="mono">({mind.events_verified})</span>}
                </span>
                <button
                  type="button"
                  class="btn small ghost"
                  disabled={busyAction !== null}
                  onClick={() => void onVerifyChain()}
                >
                  {t('memory.chainVerify')}
                </button>
              </div>
            )}
            {brain?.initialized && (
              <span class="hint mono memory-rail-hint">
                {brain.is_primary
                  ? t('assistant.brainRolePrimary', { e: brain.lease.epoch })
                  : t('assistant.brainRoleReplica', { owner: brain.lease.owner_node, e: brain.lease.epoch })}
              </span>
            )}
            <div class="memory-vault-actions">
              <button type="button" class="btn small" disabled={busyAction !== null} onClick={onSyncBrain}>
                {t('assistant.syncBrain')}
              </button>
              <button type="button" class="btn small" disabled={busyAction !== null} onClick={onSyncVault}>
                {t('assistant.syncVault')}
              </button>
              <button type="button" class="btn small" disabled={busyAction !== null} onClick={onCompactFractal}>
                {t('assistant.compactFractal')}
              </button>
            </div>
            {root ? <p class="hint mono memory-rail-hint">{root}</p> : null}
          </div>
        }
      >
        {groupedDocs.map((grp) => (
          <div key={grp.group} class="memory-vault-group">
            <div class="memory-vault-group-label">{t(`memory.vaultGroup.${grp.group}`)}</div>
            <ul class="memory-file-list">
              {grp.items.map((d) => (
                <li key={d.rel_path}>
                  <button
                    type="button"
                    class={`memory-file-item${selected?.rel_path === d.rel_path ? ' active' : ''}`}
                    onClick={() => setEditor({ selected: d, draft: d.content })}
                  >
                    <span class="memory-file-label">{d.name}</span>
                  </button>
                </li>
              ))}
            </ul>
          </div>
        ))}
      </MemoryRail>
      <div class="memory-pane">
        {vaultError && (
          <div role="alert" class="rb-conflict memory-vault-error">
            <span class="rb-conflict-body">
              <Icon name="alert" size={14} />
              <span>{vaultError}</span>
            </span>
            <button type="button" class="btn small" onClick={() => void load()}>{t('common.retry')}</button>
          </div>
        )}
        {conflicts.length > 0 && (
          <div class="card memory-card memory-conflicts-card">
            <div class="memory-card-head">
              <span class="memory-card-name">{t('assistant.prefConflictsTitle')} ({conflicts.length})</span>
            </div>
            <div class="memory-conflicts-list">
              {conflicts.map((c) => (
                <div key={c.conflict_id} class="memory-conflict-row">
                  <div class="hint">
                    <strong class="mono">{c.scope}/{c.attr_key}</strong>: {c.existing_content} → {c.proposed_content}
                  </div>
                  <div class="memory-conflict-actions">
                    <button type="button" class="btn small primary" onClick={() => onResolveConflict(c.conflict_id, true)}>
                      {t('assistant.adoptNew')}
                    </button>
                    <button type="button" class="btn small" onClick={() => onResolveConflict(c.conflict_id, false)}>
                      {t('assistant.keepOld')}
                    </button>
                  </div>
                </div>
              ))}
            </div>
          </div>
        )}
        {selected ? (
          <div class="card memory-card memory-editor">
            <div class="memory-card-head">
              <span class="memory-card-name mono">{selected.rel_path}</span>
              <span class="memory-counter mono">{selected.sha256.slice(0, 10)}</span>
              <div class="memory-card-tools">
                <button type="button" class="btn small primary" disabled={saving} onClick={onSave}>
                  {saving ? t('memory.saving') : t('common.save')}
                </button>
              </div>
            </div>
            <textarea
              class="input memory-textarea mono"
              rows={15}
              value={draft}
              onInput={(e) => {
                const next = (e.target as HTMLTextAreaElement).value
                setEditor((cur) => ({ ...cur, draft: next }))
              }}
              spellcheck={false}
            />
          </div>
        ) : (
          <MemoryPlaceholder icon="file-text" text={t('memory.empty')} />
        )}
      </div>
    </div>
  )
}

export function EgressLedgerTab({ refreshKey }: { refreshKey: number }) {
  const [pulse, setPulse] = useState<AssistantPulse | null>(null)
  const [mind, setMind] = useState<AssistantMindResponse | null>(null)
  const [failed, setFailed] = useState<unknown>(null)
  const [ratingBusy, setRatingBusy] = useState<number | null>(null)
  const [rated, setRated] = useState<Record<number, boolean>>({})

  useEffect(() => {
    let alive = true
    setFailed(null)
    void Promise.all([api.assistantPulse(), api.assistantMind()])
      .then(([p, m]) => {
        if (!alive) return
        setPulse(p)
        setMind(m)
      })
      .catch((err) => {
        if (alive) setFailed(err)
      })
    return () => { alive = false }
  }, [refreshKey])

  if (failed) return <ErrorState head={false} title={t('memory.egress')} sub="" error={failed instanceof Error ? failed.message : String(failed)} onRetry={() => { setFailed(null); void api.assistantPulse().then(setPulse).catch(setFailed); void api.assistantMind().then(setMind).catch(setFailed) }} />
  if (!pulse || !mind) return <LoadingState title={t('memory.egress')} sub={t('memory.guide.egress')} />

  const egress = mind.egress_summary ?? []
  const weekly = mind.weekly_review

  async function rateSuggestion(idx: number, valuable: boolean) {
    if (ratingBusy !== null) return
    setRatingBusy(idx)
    try {
      await api.assistantRateIdea({
        card_id: `weekly-suggestion-${idx}`,
        valuable,
        novelty_rating: valuable ? 4 : 2,
      })
      setRated((prev) => ({ ...prev, [idx]: valuable }))
      toast(t('memory.weeklyRated'), 'success')
    } catch (err) {
      toastError(err)
    } finally {
      setRatingBusy(null)
    }
  }

  return (
    <div class="memory-overview">
      <div class="card memory-card">
        <div class="memory-card-head">
          <span class="memory-card-name">{t('memory.egress')}</span>
        </div>
        {egress.length === 0 ? (
          <p class="dim memory-empty">{t('memory.egressEmpty')}</p>
        ) : (
          <ul class="memory-entries">
            {egress.map((e) => (
              <li key={e.provider} class="memory-entry memory-kv-row">
                <strong>{e.provider}</strong>
                <span class="mono dim">
                  {t('memory.egressRow', { calls: e.calls, tokens: e.total_tokens, redacted: e.redacted_calls })}
                </span>
              </li>
            ))}
          </ul>
        )}
      </div>
      {weekly && (
        <div class="card memory-card">
          <div class="memory-card-head">
            <span class="memory-card-name">{t('memory.weeklyReview')}</span>
          </div>
          <ul class="memory-entries">
            <li class="memory-entry memory-kv-row">
              <span>{t('memory.weeklyCards')}</span>
              <span class="mono dim">{weekly.accepted_cards} / {weekly.dismissed_cards} / {weekly.expired_cards}</span>
            </li>
            <li class="memory-entry memory-kv-row">
              <span>{t('memory.weeklyEgress')}</span>
              <span class="mono dim">{weekly.egress_calls} · {weekly.egress_tokens} tok</span>
            </li>
            <li class="memory-entry memory-kv-row">
              <span>{t('memory.weeklyGrants')}</span>
              <span class="mono dim">{weekly.active_grants}</span>
            </li>
            {weekly.suggestions.map((s, i) => (
              <li key={i} class="memory-entry memory-kv-row">
                <span class="memory-entry-text">{s}</span>
                <span class="memory-entry-actions">
                  <button
                    type="button"
                    class={`btn small${rated[i] === true ? ' primary' : ' ghost'}`}
                    disabled={ratingBusy !== null}
                    aria-label={t('memory.weeklyRateHelpful')}
                    onClick={() => void rateSuggestion(i, true)}
                  >
                    {t('memory.weeklyRateHelpful')}
                  </button>
                  <button
                    type="button"
                    class={`btn small${rated[i] === false ? ' danger' : ' ghost'}`}
                    disabled={ratingBusy !== null}
                    aria-label={t('memory.weeklyRateNoisy')}
                    onClick={() => void rateSuggestion(i, false)}
                  >
                    {t('memory.weeklyRateNoisy')}
                  </button>
                </span>
              </li>
            ))}
          </ul>
        </div>
      )}
      <div class="card memory-card">
        <div class="memory-card-head">
          <span class="memory-card-name">{t('assistant.budgetsHeading')}</span>
        </div>
        <ul class="memory-entries">
          {pulse.budgets.map((b) => (
            <li key={b.bucket} class="memory-entry memory-kv-row">
              <span>{t(`autonomy.bucket.${b.bucket}`, b.bucket)}</span>
              <span class="mono dim">{b.used_today_tokens} / {b.daily_limit_tokens} tok</span>
            </li>
          ))}
          {pulse.brain_initialized && pulse.brain_lease && (
            <li class="memory-entry memory-kv-row">
              <span>{t('memory.brainNode')}</span>
              <span class="mono dim">
                {pulse.brain_lease.owner_node} · #{pulse.brain_lease.epoch} ({t(`system.doctorFixMode.${pulse.brain_lease.failover_mode}`, pulse.brain_lease.failover_mode)})
              </span>
            </li>
          )}
          <li class="memory-entry">
            <label class="memory-toggle-row">
              <input
                type="checkbox"
                checked={pulse.innerlife?.[0]?.enabled ?? true}
                onChange={async (e) => {
                  try {
                    await api.assistantToggleInnerLife((e.target as HTMLInputElement).checked)
                    setPulse(await api.assistantPulse())
                  } catch (err) {
                    toastError(err)
                  }
                }}
              />
              <span>{t('assistant.innerlifeToggle')}</span>
            </label>
          </li>
        </ul>
      </div>
    </div>
  )
}
