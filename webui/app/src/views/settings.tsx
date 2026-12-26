// SPDX-License-Identifier: AGPL-3.0-or-later

import { confirmDialog } from '../components/confirm'
import type { ComponentChildren } from 'preact'
import { useEffect, useRef, useState } from 'preact/hooks'
import {
  api,
  type AgentInfo,
  type AgentTestResult,
  type AppSettings,
  type AppSettingsPatch,
  type MCPSettings,
} from '../api/client'
import { useLocaleRerender, useTeamFeature } from '../hooks'
import { setTeamFeatureEnabled } from '../features'
import { Icon, type IconName } from '../components/icons'
import { toast } from '../components/toast'
import { agentLogo } from '../format/agent-logo'
import { agentInitial } from '../format/agent-role'
import { t } from '../i18n'
import { locale, localeNames, locales, setLocale } from '../i18n'
import { Select } from '../components/select'
import { TermsModal } from '../components/terms'
import { onThemeChange, setTheme, theme } from '../theme'
import { SkillsView } from './skills'
import {
  AgentExecutionFields,
  ExecutionLimitsSection,
  useExecutionSettings,
  type ExecutionController,
} from './execution-settings'
import {
  SettingsActionBar,
  createSettingsActions,
  useSettingsActions,
  type SettingsActionsStore,
} from './settings-actions'
import { ItemSettings } from '../components/item-settings'
import { SystemView } from './system'
import { shortcuts, shortcutKeys, chordOf, eventChord, saveBindings, useBindings, shortcutIds, type ShortcutID, type Bindings } from '../shortcuts'
import { ModelsSection } from './models'
import { ModelPoolsCard } from './settings/model-pool-card'
import { AutonomySettingsView } from './autonomy-settings.tsx'
import { ChannelsSection } from './channels'
import { loadAgentRoster } from '../utils/agent-roster'

/** The subprocess sandbox's writable half. Kept here rather than in the API
 *  types: `sandbox.mode` arrives as a plain string (an older node may omit
 *  it), and narrowing at the control is what keeps the segmented row total. */
type SandboxMode = 'off' | 'standard' | 'strict'

export type Section =
  | 'shortcuts'
  | 'general'
  | 'models'
  | 'team'
  | 'policy'
  | 'autonomy'
  | 'agents'
  | 'mcp'
  | 'channels'
  | 'skills'
  | 'system'

/** The rail, grouped the way a reader looks for things: the preferences you
 *  change on day one, then everything the node can *do*, then the one section
 *  about the node itself. A flat list of eight rows was already at the edge of
 *  scannable; the headings cost two lines and buy the grouping.
 *
 *  团队 lives under 偏好 as its own row, not folded into 常规: an opt-in
 *  feature nobody can find is the same as a feature nobody built, and the
 *  reader looks for the word 团队, not for a switch hidden among the language
 *  and theme controls. The row is always here; the checkbox behind it decides
 *  whether 团队 appears in the app's own rail.
 *
 *  记忆 is not here — it is a destination in the rail (app.tsx), because
 *  reading what the node learned is not configuration. 技能 sits directly
 *  under MCP 服务器: both answer "what can this node call", one over stdio
 *  tools and one over prompt-level skills. */
const GROUPS: Array<{ label: string; items: Array<{ id: Section; label: string; icon: IconName }> }> = [
  {
    label: 'settings.group.prefs',
    items: [
      { id: 'general', label: 'settings.group.general', icon: 'gear' },
      { id: 'shortcuts', label: 'settings.shortcuts', icon: 'keyboard' },
      { id: 'models', label: 'settings.model', icon: 'cpu' },
      { id: 'team', label: 'nav.team', icon: 'users' },
    ],
  },
  {
    label: 'settings.group.features',
    items: [
      { id: 'policy', label: 'settings.policy', icon: 'shield' },
      { id: 'autonomy', label: 'nav.autonomy', icon: 'target' },
      { id: 'agents', label: 'settings.group.agents', icon: 'bot' },
      { id: 'channels', label: 'settings.channels', icon: 'message' },
      { id: 'mcp', label: 'settings.mcp', icon: 'plug' },
      { id: 'skills', label: 'nav.skills', icon: 'sparkles' },
    ],
  },
  {
    label: 'settings.group.system',
    items: [{ id: 'system', label: 'nav.system', icon: 'activity' }],
  },
]

const SECTIONS = GROUPS.flatMap((g) => g.items)

function normalizeSection(raw?: string): Section {
  if (!raw) return 'general'
  if (raw === 'config' || raw === 'model') return 'models'
  if (raw === 'execution') return 'agents'
  // Promoted views keep working when an old settings deep-link arrives.
  // (nodes/devices moved to the fleet rail; memory/skills used to be
  // redirected here and are now real tabs of this page.)
  if (raw === 'nodes' || raw === 'devices') {
    return 'general'
  }
  // 提醒 moved out of Settings: it is the bell in the rail's head now, so an
  // old `?tab=reminders` link falls back to the page's first tab instead of
  // rendering a section that no longer exists.
  if (raw === 'reminders') return 'general'
  return SECTIONS.find(item => item.id === raw)?.id ?? 'general'
}

/** The unified settings & management centre — a sheet over whatever you were
 *  reading, not a page you navigate away from. Memory, skills, system
 *  governance and model configurations are all tabs of it; the rail keeps only
 *  the destinations you work in.
 *
 *  It is a native `<dialog>` opened with `showModal()`, which is the one thing
 *  that puts a surface in the browser's *top layer*: above every z-index on
 *  the page, with the rest of the console inert underneath. Escape is the
 *  browser's default exit from a modal dialog and it is cancelled here on
 *  purpose — this sheet is dismissed by its ✕ and nothing else, so a stray
 *  keypress cannot throw away a half-edited model form. The same rule covers
 *  the backdrop: clicking it does nothing, because there is no handler.
 *
 *  通知 is deliberately not here: it is a bell in the rail's head
 *  (components/notifications.tsx), because the things that need you do
 *  not belong behind a sheet you open monthly. */
export function SettingsView(props: {
  initialSection?: string
  onSelectTab?: (tab: Section) => void
  onClose(): void
  /** Drops the panel token and returns to the token gate. It lives in 通用 →
     连接 now: disconnecting is about the session this sheet configures, not a
     second verb for the rail's tail to carry. */
  onLogout(): void
}) {
  useLocaleRerender()
  const [section, setSection] = useState<Section>(() => normalizeSection(props.initialSection))
  const mcp = useMCPSettings(section === 'mcp')
  const [query, setQuery] = useState('')
  // One action bar for the whole sheet: sections publish their pending edits
  // into this store and the footer subscribes, so 保存/撤销 exist once and
  // every tab gets them — including the tabs that have nothing to save, where
  // both stay disabled.
  const [actions] = useState(createSettingsActions)
  // The endpoint form is opened by the active model's 编辑 button, not by a
  // disclosure at the bottom of the section: "fix my key" should not start
  // with scrolling past the registry to find a summary line.
  const sheet = useRef<HTMLDialogElement>(null)

  useEffect(() => {
    if (props.initialSection) {
      setSection(normalizeSection(props.initialSection))
    }
  }, [props.initialSection])

  // Enter the top layer on mount, leave it on unmount. `cancel` is the
  // browser's Escape path for a modal dialog and is swallowed so the ✕ stays
  // the only way out; `close` on teardown keeps the dialog from being re-shown
  // with a stale scroll position if the component remounts.
  useEffect(() => {
    const el = sheet.current
    if (!el) return
    const holdEscape = (e: Event) => e.preventDefault()
    el.addEventListener('cancel', holdEscape)
    if (!el.open) el.showModal()
    return () => {
      el.removeEventListener('cancel', holdEscape)
      if (el.open) el.close()
    }
  }, [])

  // Sections share one scrollport. Carrying the previous section's scrollTop
  // into the next one opens it halfway down — a clipped first block and an
  // action bar that appears to sit in the middle of the list.
  useEffect(() => {
    const body = sheet.current?.querySelector<HTMLElement>('.settings-pane-body')
    if (body) body.scrollTop = 0
    const raf = window.requestAnimationFrame(() => {
      const activeTab = sheet.current?.querySelector<HTMLElement>('.settings-nav-item.active')
      activeTab?.scrollIntoView({ inline: 'center', block: 'nearest' })
    })
    return () => window.cancelAnimationFrame(raf)
  }, [section])

  const handleSelect = (s: Section) => {
    setSection(s)
    props.onSelectTab?.(s)
  }

  const needle = query.trim().toLowerCase()
  const match = (label: string) => needle === '' || t(label).toLowerCase().includes(needle)
  const groups = GROUPS.map((g) => ({ ...g, items: g.items.filter((s) => match(s.label)) })).filter(
    (g) => g.items.length > 0,
  )
  const title = SECTIONS.find((s) => s.id === section)?.label ?? 'settings.title'

  return (
    <dialog
      ref={sheet}
      class="settings-dialog"
      aria-label={t('settings.title')}
      onCancel={(e) => e.preventDefault()}
      onKeyDown={(e) => {
        // Repeated Escape can force-close a native dialog after a cancelled
        // close request. This sheet is dismissed only by its close button.
        if (e.key === 'Escape' && !e.isComposing) e.preventDefault()
      }}
    >
      <div class="settings-shell">
        <aside class="settings-rail">
          <label class="settings-search">
            <Icon name="search" size={14} />
            <input
              type="text"
              value={query}
              placeholder={t('settings.search')}
              aria-label={t('settings.search')}
              onInput={(e) => setQuery((e.target as HTMLInputElement).value)}
            />
          </label>

          <nav class="settings-nav" aria-label={t('settings.title')}>
            {groups.map((g) => (
              <div class="settings-nav-group" key={g.label}>
                <div class="settings-nav-group-title">{t(g.label)}</div>
                {g.items.map((s) => (
                  <button
                    key={s.id}
                    type="button"
                    class={`settings-nav-item${section === s.id ? ' active' : ''}`}
                    aria-current={section === s.id ? 'page' : undefined}
                    onClick={() => handleSelect(s.id)}
                  >
                    <Icon name={s.icon} class="settings-nav-icon" />
                    <span class="settings-nav-text">{t(s.label)}</span>
                  </button>
                ))}
              </div>
            ))}
            {groups.length === 0 && <p class="settings-nav-empty">{t('settings.noMatch')}</p>}
          </nav>
        </aside>

        <section class="settings-pane">
          <PaneHead title={t(title)} onClose={props.onClose} />
          <div class="settings-pane-body">
            {section === 'general' && <GeneralSection onLogout={props.onLogout} />}
            {section === 'models' && (
              <>
                <ModelsSection />
                <ModelPoolsCard />
              </>
            )}
            {section === 'shortcuts' && <ShortcutSection />}
            {section === 'team' && <TeamSection />}
            {section === 'policy' && <PolicySection actions={actions} />}
            {section === 'autonomy' && <AutonomySettingsView />}
            {section === 'agents' && <AgentsTab actions={actions} />}
            {section === 'channels' && <ChannelsSection />}
            {section === 'mcp' && <MCPSection actions={actions} settings={mcp} />}
            {section === 'skills' && <SkillsView />}
            {section === 'system' && <SystemView />}
          </div>
          {/* One footer for every tab. It lives outside the scrollport — a
              sticky bar inside the body slices whichever row scrolls under it
              and leaves the last rows unreadable — and it never unmounts, so
              the two verbs keep the same place and the same size from tab to
              tab. */}
          <footer class="settings-pane-footer">
            <SettingsActionBar store={actions} />
          </footer>
        </section>
      </div>
    </dialog>
  )
}

/** General: language + appearance theme (light / dark / follow system), the
 *  always-reachable terms & disclaimer viewer, and — as its own block — the
 *  panel session this browser holds.
 *
 *  断开连接 used to sit in the rail's tail beside 设置, which made a
 *  session-level verb look like a second destination. It is here now, one
 *  block below the preferences, because it acts on exactly what this sheet
 *  describes: the connection to this node. The hint spells out the blast
 *  radius — the token this browser saved is dropped, the node keeps running —
 *  so the button does not read as "stop my node". */
function GeneralSection(props: { onLogout(): void }) {
  const [, force] = useState(0)
  const [showTerms, setShowTerms] = useState(false)
  useEffect(() => onThemeChange(() => force((v) => v + 1)), [])

  return (
    <>
      <div class="card settings-card">
        <div class="field-group">
          <label>{t('settings.language')}</label>
          <Select
            ariaLabel={t('settings.language')}
            value={locale()}
            options={locales.map((l) => ({ value: l, label: localeNames[l] ?? l }))}
            onChange={(v) => setLocale(v as never)}
          />
        </div>

        <div class="field-group">
          <label>{t('settings.theme')}</label>
          <div class="appearance-options" role="radiogroup" aria-label={t('settings.theme')}>
            {(['light', 'dark', 'auto'] as const).map((v) => (
              <button
                key={v}
                type="button"
                role="radio"
                aria-checked={theme() === v}
                class={`seg${theme() === v ? ' on' : ''}`}
                onClick={() => setTheme(v)}
              >
                <span class="appearance-sample" data-mode={v} aria-hidden="true" />
                {t(`settings.theme.${v}`)}
              </button>
            ))}
          </div>
          <p class="hint">{t('settings.themeHelp')}</p>
        </div>

        <div class="field-group">
          <label>{t('settings.terms')}</label>
          <div>
            <button type="button" class="btn" onClick={() => setShowTerms(true)}>
              {t('settings.termsView')}
            </button>
          </div>
          <p class="hint">{t('settings.termsHelp')}</p>
        </div>
      </div>

      <div class="card settings-card">
        <h2 class="block-title">{t('settings.session')}</h2>
        <div class="field-group">
          <label>{t('token.label')}</label>
          <div>
            <button type="button" class="btn" onClick={props.onLogout}>
              {t('token.logout')}
            </button>
          </div>
          <p class="hint">{t('settings.sessionHelp')}</p>
        </div>
      </div>

      {showTerms && <TermsModal onClose={() => setShowTerms(false)} />}
    </>
  )
}

function ShortcutSection() {
  const bindings = useBindings()
  const [query, setQuery] = useState('')
  const [recording, setRecording] = useState<ShortcutID | null>(null)
  const [message, setMessage] = useState('')
  const groups: [string, ShortcutID[]][] = [
    ['nav.aria', ['guide', 'search', 'chat', 'workspace', 'control', 'plans', 'projects', 'memory', 'settings', 'notifications']],
    ['dock.start', ['goal', 'dock', 'files', 'changes', 'side']],
  ]
  function persist(next: Bindings) {
    try { saveBindings(next); setRecording(null); setMessage('') }
    catch { setMessage(t('keys.saveError')) }
  }
  function capture(e: KeyboardEvent, id: ShortcutID) {
    if (recording !== id || e.isComposing || e.keyCode === 229 || e.key === 'Tab') return
    const chord = eventChord(e)
    e.preventDefault(); e.stopPropagation()
    if (e.key === 'Escape') { setRecording(null); setMessage(''); return }
    if (['Shift','Alt','Control','Meta'].includes(e.key) || e.repeat) return
    const clear = ['Backspace','Delete'].includes(e.key) && !e.altKey && !e.ctrlKey && !e.metaKey && !e.shiftKey
    if (!chord && !clear) { setMessage(t('keys.how')); return }
    const duplicate = chord && shortcutIds.find(other => other !== id && chordOf(other,bindings) === chord)
    if (duplicate) { setMessage(t('keys.conflict', { action: t(shortcuts[duplicate][0]) })); return }
    const next = { ...bindings, [id]: chord }
    if (chord === shortcuts[id][2]) delete next[id]
    persist(next)
  }
  const needle = query.trim().toLowerCase()
  const filtered = groups.map(([name,ids]) => ({ name, ids: ids.filter(id => [t(shortcuts[id][0]), shortcutKeys(chordOf(id,bindings)).join(' '), chordOf(id,bindings)].some(text => text.toLowerCase().includes(needle))) }))
  return <div class="shortcut-sheet">
    <label class="key-search"><Icon name="search" size={17}/><input aria-label={t('keys.search')} placeholder={t('keys.search')} value={query} onInput={e => setQuery(e.currentTarget.value)} /></label>
    <p class="key-help" role="status">{message || t(recording ? 'keys.how' : 'keys.help')}</p>
    {filtered.map(({name,ids}) => ids.length > 0 && <section key={name}><h3>{t(name)}</h3><dl>{ids.map(id => <div key={id}>
      <dt><Icon name={shortcuts[id][1]} size={16} />{t(shortcuts[id][0])}</dt>
      <dd><button type="button" class="key-bind" aria-label={t(shortcuts[id][0])} aria-pressed={recording === id}
        onClick={() => { setRecording(recording === id ? null : id); setMessage('') }}
        onBlur={() => { if (recording === id) { setRecording(null); setMessage('') } }} onKeyDown={e => capture(e,id)}>
        {recording === id ? t('keys.record') : shortcutKeys(chordOf(id,bindings)).join(' ') || t('keys.none')}
      </button></dd>
    </div>)}</dl></section>)}
    {filtered.every(g => !g.ids.length) && <p>{t('settings.noMatch')}</p>}
    <footer><button type="button" class="btn" disabled={!Object.keys(bindings).length} onClick={() => persist({})}><Icon name="refresh" size={14}/>{t('keys.reset')}</button></footer>
  </div>
}

/** Browser-local opt-in; task connections retain their separate node policies. */
function TeamSection() {
  const enabled = useTeamFeature()
  return (
    <div class="collab-preferences">
      <section class="collab-visibility">
        <div class="collab-symbol"><Icon name="panel-right" size={22} /></div>
        <div><h3 id="team-feature-label">{t('settings.teamEntry')}</h3>
          <p id="team-feature-help">{t('settings.teamFeatureHelp')}</p></div>
        <button type="button" class="visibility-switch" role="switch" aria-checked={enabled}
          aria-labelledby="team-feature-label" aria-describedby="team-feature-help" onClick={() => setTeamFeatureEnabled(!enabled)} />
      </section>
      {enabled && <nav class="collab-links" aria-label={t('nav.team')}>
        {(['mine', 'spaces', 'review'] as const).map(tab => <a key={tab} href={'#/team?tab=' + tab}>
          <Icon name={({ mine: 'list-checks', spaces: 'users', review: 'shield' } as const)[tab]} size={19} />
          <span>{t('work.' + tab)}</span><Icon name="chevron-right" size={15} />
        </a>)}
      </nav>}
      <aside class="collab-note"><Icon name="shield" size={18} /><div><strong>{t('work.policyHint')}</strong>
        <p><span class="badge yellow experimental-badge">{t('team.experimental')}</span> {t('team.experimentalHelp')}</p></div></aside>
    </div>
  )
}

/** App policies (C1, GET/PUT /api/settings/app): how Panda injects itself,
 *  which agents routing prefers, the memory caps, the approval gate, and the
 *  subprocess sandbox's mode. The sandbox's platform half (backend/active) is
 *  still read-only — it reports what the OS can do; the mode is a setting.
 *
 *  The page is four blocks, one topic each: 模型注入 / 路由 / 记忆 / 安全. A
 *  header names the topic, and inside, one setting per row — a label, one
 *  clause that changes with the value, and the control. That is the shape
 *  WorkBuddy and Codex use for the same job, and the reason is density: a
 *  group caption *and* a group blurb *and* a row label *and* a row paragraph
 *  said the same thing three times over.
 *
 *  What is left is the one sentence a reader actually needs — what the
 *  *current* choice does — plus the sheet's action bar, which carries the only
 *  two verbs. 保存 stays dead until something differs from what the node
 *  holds, so "did that save?" has an answer that is not a toast you may have
 *  missed. */
function PolicySection({ actions }: { actions: SettingsActionsStore }) {
  const [form, setForm] = useState<AppSettings | null>(null)
  /** What the node holds, to tell "edited" from "saved" — and to undo. */
  const [saved, setSaved] = useState<AppSettings | null>(null)
  const [roster, setRoster] = useState<AgentInfo[]>([])
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  const [saving, setSaving] = useState(false)

  useEffect(() => {
    api
      .getAppSettings()
      .then((s) => {
        setForm(s)
        setSaved(s)
      })
      .catch((e: unknown) => setError(e instanceof Error ? e.message : String(e)))
    // The chips suggest what is actually installed; a failed roster is not an
    // error state for this form, typing a name by hand still works.
    loadAgentRoster()
      .then((list) => setRoster(list.filter((a) => a.installed)))
      .catch(() => setRoster([]))
  }, [])

  // Both are computed before the early returns: the publish hook below has to
  // run on every render, a failed load included, or the bar would keep the
  // previous tab's state.
  const edits = form && saved ? appPolicyEdits(saved, form) : null
  const dirty = edits !== null && Object.keys(edits).length > 0
  const badLimits =
    form !== null &&
    (form.memory_limits.user <= 0 ||
      form.memory_limits.memory <= 0 ||
      form.memory_limits.project <= 0)

  function patch(p: Partial<AppSettings>) {
    setForm((f) => (f ? { ...f, ...p } : f))
    setNotice('')
  }

  function setLimit(k: 'user' | 'memory' | 'project', raw: string) {
    const n = Math.max(0, Math.trunc(Number(raw) || 0))
    setForm((f) => (f ? { ...f, memory_limits: { ...f.memory_limits, [k]: n } } : f))
    setNotice('')
  }

  function setSandboxMode(mode: SandboxMode) {
    setForm((f) => (f && f.sandbox ? { ...f, sandbox: { ...f.sandbox, mode } } : f))
    setNotice('')
  }

  async function save() {
    if (!form || !edits || !dirty || saving || badLimits) return
    setSaving(true)
    setError('')
    try {
      const next = await api.patchAppSettings(edits)
      setForm((current) => {
        if (!current || current === form) return next
        // Keep only the edits made while the save was pending. Untouched
        // fields must adopt the node's reply, including saves from other tabs.
        const { memory_limits, sandbox_mode, ...laterEdits } = appPolicyEdits(form, current)
        const sandbox = next.sandbox ?? current.sandbox
        return {
          ...next,
          ...laterEdits,
          memory_limits: { ...next.memory_limits, ...memory_limits },
          sandbox: sandbox && sandbox_mode !== undefined ? { ...sandbox, mode: sandbox_mode } : next.sandbox,
        }
      })
      setSaved(next)
      setNotice(t('settings.saved'))
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setSaving(false)
    }
  }

  function discard() {
    if (saved) setForm(saved)
    setNotice('')
    setError('')
  }

  useSettingsActions(actions, {
    dirty,
    saving,
    invalid: badLimits ? t('policy.limitsInvalid') : '',
    // A failed load renders as the card below; only a failed save is the
    // bar's to report.
    error: form ? error : '',
    notice,
    save: () => void save(),
    discard,
  })

  if (error && !form) {
    return (
      <div class="card settings-card">
        <h2 class="block-title">{t('settings.policy')}</h2>
        <p class="gate-error">{error}</p>
      </div>
    )
  }
  if (!form) return null
  const current = form

  return (
    <form
      class="policy-form"
      onSubmit={(e) => {
        e.preventDefault()
        void save()
      }}
    >
      <PolicyGroup title={t('policy.group.inject')}>
        <PolicyRow
          label={t('settings.injection')}
          hint={t(`policy.hint.injection.${current.injection_model}`)}
        >
          <PolicySegmented
            label={t('settings.injection')}
            value={current.injection_model}
            options={(['auto', 'always', 'never'] as const).map((v) => ({
              value: v,
              label: t(`settings.injection.${v}`),
            }))}
            onPick={(v) => patch({ injection_model: v })}
          />
        </PolicyRow>

        <PolicyRow label={t('policy.tools')} hint={t(`policy.hint.tools.${current.tools_policy}`)}>
          <PolicySegmented
            label={t('policy.tools')}
            value={current.tools_policy}
            options={(['minimal', 'extended'] as const).map((v) => ({
              value: v,
              label: t(v === 'minimal' ? 'policy.toolsMinimal' : 'policy.toolsExtended'),
            }))}
            onPick={(v) => patch({ tools_policy: v })}
          />
        </PolicyRow>
      </PolicyGroup>

      <PolicyGroup title={t('policy.group.route')}>
        <PolicyRow label={t('settings.preferredAgents')} hint={t('settings.preferredAgentsHelp')} wide>
          <AgentChips
            value={current.preferred_agents}
            roster={roster}
            onChange={(next) => patch({ preferred_agents: next })}
          />
        </PolicyRow>
      </PolicyGroup>

      <PolicyGroup title={t('policy.group.memory')}>
        <PolicyRow label={t('settings.memoryLimits')} hint={t('settings.memoryLimitsHelp')} wide>
          <div class="policy-limits">
            {(['user', 'memory', 'project'] as const).map((k) => (
              <label class={`policy-limit${current.memory_limits[k] > 0 ? '' : ' bad'}`} key={k}>
                <span class="policy-limit-name">{t(`settings.limit.${k}`)}</span>
                <span class="policy-num">
                  <input
                    class="input"
                    type="number"
                    min={1}
                    step={1}
                    inputMode="numeric"
                    value={current.memory_limits[k] || ''}
                    aria-label={t(`settings.limit.${k}`)}
                    aria-invalid={current.memory_limits[k] <= 0}
                    onInput={(e) => setLimit(k, (e.target as HTMLInputElement).value)}
                  />
                  <span class="policy-num-suffix">{t('policy.chars')}</span>
                </span>
              </label>
            ))}
          </div>
        </PolicyRow>
      </PolicyGroup>

      <PolicyGroup title={t('policy.group.safety')}>
        <PolicyRow
          label={t('settings.approval')}
          hint={t(`policy.hint.approval.${current.approval_mode}`)}
        >
          <PolicySegmented
            label={t('settings.approval')}
            value={current.approval_mode}
            options={(['always', 'on-request', 'never'] as const).map((v) => ({
              value: v,
              label: t(`settings.approval.${v}`),
            }))}
            onPick={(v) => patch({ approval_mode: v })}
          />
        </PolicyRow>
        {current.sandbox && (
          <SandboxCard sandbox={current.sandbox} onPick={setSandboxMode} />
        )}
      </PolicyGroup>
    </form>
  )
}

function appPolicyEdits(saved: AppSettings, form: AppSettings): AppSettingsPatch {
  const edits: AppSettingsPatch = {}
  if (form.injection_model !== saved.injection_model) edits.injection_model = form.injection_model
  if (form.tools_policy !== saved.tools_policy) edits.tools_policy = form.tools_policy
  if (form.approval_mode !== saved.approval_mode) edits.approval_mode = form.approval_mode
  if (form.preferred_agents.join('\u0000') !== saved.preferred_agents.join('\u0000')) {
    edits.preferred_agents = form.preferred_agents
  }
  for (const key of ['user', 'memory', 'project'] as const) {
    if (form.memory_limits[key] !== saved.memory_limits[key]) {
      edits.memory_limits ??= {}
      edits.memory_limits[key] = form.memory_limits[key]
    }
  }
  const mode = form.sandbox?.mode
  if (mode && mode !== (saved.sandbox?.mode || 'off')) edits.sandbox_mode = mode
  return edits
}

/** One topic: a header, and the rows that answer it under it. The header is
 *  set smaller and greyer than the row labels it introduces, with the rule
 *  under it starting the block — a header, not another row. There is no icon
 *  and no caption sentence: both were saying what the row labels already say. */
function PolicyGroup(props: { title: string; children: ComponentChildren }) {
  return (
    <section class="policy-group">
      <h3 class="policy-group-title">{props.title}</h3>
      <div class="policy-group-body">{props.children}</div>
    </section>
  )
}

/** A row of the sheet: label and its live explanation on the left, the
 *  control on the right. `wide` is for controls that are themselves a row
 *  (chips, three number fields) — they take the full width under the label. */
function PolicyRow(props: {
  label: string
  hint?: string
  wide?: boolean
  children: ComponentChildren
}) {
  return (
    <div class={`policy-row${props.wide ? ' wide' : ''}`}>
      <div class="policy-row-label">
        <span class="policy-row-name">{props.label}</span>
        {props.hint && <p class="hint">{props.hint}</p>}
      </div>
      <div class="policy-row-control">{props.children}</div>
    </div>
  )
}

function PolicySegmented<T extends string>(props: {
  label: string
  value: T
  options: Array<{ value: T; label: string }>
  onPick(v: T): void
}) {
  return (
    <div class="segmented" role="radiogroup" aria-label={props.label}>
      {props.options.map((o) => (
        <button
          key={o.value}
          type="button"
          role="radio"
          aria-checked={props.value === o.value}
          class={`seg${props.value === o.value ? ' on' : ''}`}
          onClick={() => props.onPick(o.value)}
        >
          {o.label}
        </button>
      ))}
    </div>
  )
}

/** Routing preferences as pills. The value is a *set* of agent names, and a
 *  set you edit by retyping a comma-separated line is a text field pretending
 *  to be a list: one typo silently drops an agent. Enter adds, ✕ removes, and
 *  the installed roster is one click away so nobody has to remember a
 *  spelling. Order is not significant — the router gives every listed agent
 *  the same bonus. */
function AgentChips(props: {
  value: string[]
  roster: AgentInfo[]
  onChange(next: string[]): void
}) {
  const [draft, setDraft] = useState('')
  const taken = new Set(props.value.map((v) => v.toLowerCase()))
  const suggestions = props.roster
    .filter((a) => !taken.has(a.name.toLowerCase()))
    .slice(0, 6)

  function add(raw: string) {
    const name = raw.trim()
    if (!name) return
    if (props.value.length >= 16 || name === '.' || name === '..' || /[\\/]/.test(name)) {
      setDraft('')
      return
    }
    if (taken.has(name.toLowerCase())) {
      setDraft('')
      return
    }
    props.onChange([...props.value, name])
    setDraft('')
  }

  return (
    <div class="policy-chips-field">
      <div class="policy-chips">
        {props.value.map((name) => (
          <span class="policy-chip" key={name}>
            <span class="policy-chip-name">{name}</span>
            <button
              type="button"
              class="policy-chip-x"
              aria-label={`${t('common.clear')} ${name}`}
              title={`${t('common.clear')} ${name}`}
              onClick={() => props.onChange(props.value.filter((v) => v !== name))}
            >
              <Icon name="x" size={10} />
            </button>
          </span>
        ))}
        <input
          class="policy-chip-input"
          type="text"
          value={draft}
          placeholder={t('policy.agentsAdd')}
          aria-label={t('policy.agentsAdd')}
          disabled={props.value.length >= 16}
          onInput={(e) => setDraft((e.target as HTMLInputElement).value)}
          onKeyDown={(e) => {
            if (e.key !== 'Enter') return
            e.preventDefault()
            add(draft)
          }}
        />
      </div>

      {suggestions.length > 0 && (
        <div class="policy-suggest">
          <span>{t('policy.agentsSuggest')}</span>
          {suggestions.map((a) => (
            <button
              key={a.name}
              type="button"
              class="policy-suggest-chip"
              onClick={() => add(a.name)}
            >
              <Icon name="plus" size={10} />
              {a.display_name || a.name}
            </button>
          ))}
        </div>
      )}
    </div>
  )
}

/** The sandbox block: a status panel that is also steerable. `backend` and
 *  `active` stay read-only — they are facts about the platform — while `mode`
 *  is the policy its owner sets, so it is a segmented control writing the same
 *  config.yaml key `/sandbox` and `panda config sandbox set` write. Saves ride
 *  the page's single 保存, the same as every other policy row. */
function SandboxCard(props: {
  sandbox: NonNullable<AppSettings['sandbox']>
  onPick(mode: SandboxMode): void
}) {
  const sb = props.sandbox
  const mode = (sb.mode || 'off') as SandboxMode
  const configured = mode !== 'off'
  // Derive "in effect" from the *pending* mode, not from the saved `active`
  // flag: picking standard on a page that was saved as off has to light the
  // dot immediately, or the control looks inert.
  const active = configured && !!sb.backend
  const state = active ? 'on' : configured ? 'warn' : 'off'
  const desc =
    mode === 'off'
      ? t('settings.sandboxDesc')
      : mode === 'standard'
        ? t('settings.sandboxDescStandard')
        : t('settings.sandboxDescStrict')
  return (
    <div class="policy-sandbox" data-state={state}>
      <div class="policy-sandbox-head">
        <span class="policy-sandbox-dot" aria-hidden="true" />
        <span class="policy-sandbox-title">{t('settings.sandbox')}</span>
        <span class="policy-sandbox-state">
          {state === 'on'
            ? t('policy.sandboxOn')
            : state === 'warn'
              ? t('policy.sandboxNoBackend')
              : t('policy.sandboxOff')}
        </span>
        {sb.backend && <code class="policy-sandbox-mode">{t(`settings.sandboxBackend.${sb.backend}`, sb.backend)}</code>}
        <span class="policy-sandbox-pick">
          <PolicySegmented
            label={t('settings.sandbox')}
            value={mode}
            options={(['off', 'standard', 'strict'] as const).map((v) => ({
              value: v,
              label: t(`settings.sandbox.${v}`),
            }))}
            onPick={props.onPick}
          />
        </span>
      </div>
      <p class="hint">{desc}</p>
      {state === 'warn' && <p class="hint">{t('settings.sandboxDescNoBackend')}</p>}
      {sb.work_path && (
        <div class="policy-sandbox-path">
          <span>{t('policy.sandboxPath')}</span>
          <code title={sb.work_path}>{sb.work_path}</code>
        </div>
      )}
    </div>
  )
}

/** One agent's face on the settings list: the official mark on the plate its
 *  artwork is drawn for, and — for a CLI the bundle has no mark for, or a file
 *  that fails to load — the initial in the mono face. Same rule as the roster
 *  (components/team-picker.tsx) and the workspace tiles, so an agent looks the
 *  same wherever it appears. The plate travels with the artwork instead of
 *  following the theme: near-black marks only read on a light plate. */
function AgentFace(props: { name: string; label: string }) {
  const logo = agentLogo(props.name)
  const [broken, setBroken] = useState(false)
  if (logo && !broken) {
    return (
      <span class={`agent-face plate-${logo.plate}`} aria-hidden="true">
        <img
          src={`/agents/${logo.file}`}
          alt=""
          draggable={false}
          onError={() => setBroken(true)}
        />
      </span>
    )
  }
  return (
    <span class="agent-face fallback" aria-hidden="true">
      {agentInitial(props.label)}
    </span>
  )
}

/** The install command is the one string on this page that gets pasted into a
 *  shell, and it is longer than the row it sits in — so it is copied rather
 *  than selected out of an ellipsis. */
function InstallCopy(props: { text: string }) {
  const [done, setDone] = useState(false)
  const timer = useRef<number | undefined>(undefined)
  useEffect(() => () => window.clearTimeout(timer.current), [])

  async function copy() {
    window.clearTimeout(timer.current)
    try {
      await navigator.clipboard.writeText(props.text)
      setDone(true)
      timer.current = window.setTimeout(() => setDone(false), 1600)
    } catch (e: unknown) {
      const why = e instanceof Error ? e.message : String(e)
      toast(`${t('sessions.copyFailed')}: ${why}`, 'error')
    }
  }

  const label = done ? t('md.copied') : t('common.copy')
  return (
    <button
      type="button"
      class="agent-copy"
      onClick={copy}
      title={label}
      aria-label={label}
    >
      <Icon name={done ? 'check' : 'copy'} size={13} />
    </button>
  )
}

/** The sheet's header is shared by every section; the footer that carries the
 *  two verbs is the sheet's, not the pane's. */
function PaneHead({ title, onClose }: { title: string; onClose(): void }) {
  return (
    <header class="settings-pane-head">
      <h2 class="settings-pane-title">{title}</h2>
      <button
        type="button"
        class="settings-close"
        aria-label={t('common.close')}
        title={t('common.close')}
        onClick={onClose}
      >
        <Icon name="x" size={16} />
      </button>
    </header>
  )
}

/** The Agents tab is one policy with two owners. Global limits stay in a
 *  section; everything that belongs to a single agent — its two model ids and
 *  its parallel cap — lives inside that agent's own settings disclosure.
 *  One controller keeps dirty tracking, discard and the single PUT intact,
 *  and publishes them to the sheet's footer. */
function AgentsTab({ actions }: { actions: SettingsActionsStore }) {
  const ctrl = useExecutionSettings()
  useSettingsActions(actions, {
    dirty: ctrl.dirty,
    saving: ctrl.saving,
    // A failed load is the section's own problem — the limits block already
    // says so. Only a failed save belongs in the bar.
    error: ctrl.form ? ctrl.error : '',
    notice: ctrl.notice,
    save: () => void ctrl.save(),
    discard: ctrl.discard,
  })
  return (
    <div class="agents-tab">
      <ExecutionLimitsSection ctrl={ctrl} />
      <AgentsSection ctrl={ctrl} />
    </div>
  )
}

/** DOM ids for the disclosures: agent names come from a card and may contain
 *  characters that are unsafe in an id selector. */
function settingsId(name: string): string {
  return `agent-settings-${name.replace(/[^a-zA-Z0-9_-]/g, '-')}`
}

/** Agent CLIs: which coding agents the node can drive —
 *  claude code / opencode / codex — with install path, best-effort version,
 *  and a live connectivity test.
 *
 *  The row reads left to right as face · identity · state, because the face is
 *  what a reader recognises before they parse `dsh` or `agy`. The state column
 *  used to be a bordered well with its own button, which made every row three
 *  nested frames deep; it is now a pill and one action, and a failed probe's
 *  stderr drops to a full-width line underneath instead of being squeezed into
 *  a 236px column. Per-agent configuration is a gear on the row, not a grid
 *  of fieldsets further down the page. */
function AgentsSection({ ctrl }: { ctrl: ExecutionController }) {
  const [agents, setAgents] = useState<AgentInfo[] | null>(null)
  const [error, setError] = useState('')
  const [refreshing, setRefreshing] = useState(false)
  const [testing, setTesting] = useState('')
  const [results, setResults] = useState<Record<string, AgentTestResult>>({})

  useEffect(() => {
    let alive = true
    loadAgentRoster()
      .then((list) => {
        if (!alive) return
        setAgents(list)
        setError('')
      })
      .catch((e: unknown) => {
        if (alive) setError(e instanceof Error ? e.message : String(e))
      })
    return () => {
      alive = false
    }
  }, [])

  async function refresh() {
    if (refreshing) return
    setRefreshing(true)
    try {
      const list = await loadAgentRoster(true)
      setAgents(list)
      setError('')
    } catch (e: unknown) {
      const message = e instanceof Error ? e.message : String(e)
      if (agents) toast(`${t('common.refresh')}: ${message}`, 'error')
      else setError(message)
    } finally {
      setRefreshing(false)
    }
  }

  async function install(a: AgentInfo) {
    const name = a.display_name || a.name
    if (testing || !(await confirmDialog({ title: t('team.installTitle', { name }), message: t('team.installConfirm', { name }), confirmLabel: t('team.install'), danger: false }))) return
    setTesting(a.name)
    try {
      const result = await api.installAgent(a.name)
      if (!result.installed) throw new Error(result.error || t('team.installFailed'))
      await refresh()
      setResults(old => ({ ...old, [a.name]: result }))
      toast(result.ready ? t('team.ready', { name }) : t('team.needsAuth', { name, detail: result.readiness || result.error || t('team.installed') }))
    } catch (error) {
      toast(error instanceof Error ? error.message : t('team.installFailed'), 'error')
    } finally { setTesting('') }
  }

  async function test(name: string) {
    if (testing) return
    setTesting(name)
    try {
      const r = await api.testAgent(name)
      setResults((rs) => ({ ...rs, [name]: r }))
    } catch (e: unknown) {
      setResults((rs) => ({
        ...rs,
        [name]: { name, ok: false, error: e instanceof Error ? e.message : String(e) },
      }))
    } finally {
      setTesting('')
    }
  }

  if (error && !agents) {
    return (
      <div class="card settings-card">
        <h2 class="block-title">{t('settings.agents')}</h2>
        <p class="gate-error">{error}</p>
        <button type="button" class="btn small" disabled={refreshing} onClick={refresh}>
          <Icon name="refresh" />
          {t('common.retry')}
        </button>
      </div>
    )
  }
  if (!agents) {
    return (
      <div class="card settings-card agents-card" aria-busy="true">
        <div class="agents-head">
          <div class="agents-head-text">
            <h2 class="block-title">{t('settings.agents')}</h2>
            <p class="hint">{t('settings.agentsHelp')}</p>
          </div>
        </div>
        <ul class="agent-list" aria-label={t('common.loading')}>
          {[0, 1, 2].map((i) => (
            <li class="agent-row" key={i} aria-hidden="true">
              <span class="skel-avatar" />
              <span class="skel-lines">
                <span class="skel-line" style={{ width: i === 1 ? '42%' : '56%' }} />
                <span class="skel-line" style={{ width: '72%' }} />
              </span>
            </li>
          ))}
        </ul>
      </div>
    )
  }

  const installed = agents.filter((a) => a.installed).length
  // Names the policy or the node card can dispatch but the installed roster
  // does not list. They still own a row and their own settings disclosure —
  // a configurable item must never exist only as a fieldset somewhere else.
  const extras = ctrl.names.filter((name) => !agents.some((a) => a.name === name))

  return (
    <div class="card settings-card agents-card">
      <div class="agents-head">
        <div class="agents-head-text">
          <h2 class="block-title">{t('settings.agents')}</h2>
          <p class="hint">{t('settings.agentsHelp')}</p>
        </div>
        {/* Ten rows of "installed" is a column you have to read; the count is
            the same fact at a glance. */}
        <div class="agents-actions">
          <span class="agents-count">
            {t('settings.agentCount', { installed, total: agents.length + extras.length })}
          </span>
          <button
            type="button"
            class="icon-btn"
            title={t('common.refresh')}
            aria-label={t('common.refresh')}
            aria-busy={refreshing}
            disabled={refreshing}
            onClick={refresh}
          >
            {refreshing ? <span class="spinner" /> : <Icon name="refresh" />}
          </button>
        </div>
      </div>
      <ul class="agent-list">
        {agents.map((a) => {
          const r = results[a.name]
          const state = !a.installed
            ? 'missing'
            : testing === a.name
              ? 'testing'
              : !r
                ? 'idle'
                : r.ok && r.ready !== false
                  ? 'ok'
                  : 'bad'
          const label =
            state === 'missing'
              ? t('settings.agentMissing')
              : state === 'testing'
                ? t('settings.agentTesting')
                : state === 'ok'
                  ? t('settings.agentStatusOk')
                  : state === 'bad'
                    ? t('settings.agentStatusFail')
                    : t('settings.agentUntested')
          // The probe reports the version the test actually saw — only worth a
          // line when it disagrees with the one the row already lists.
          const detail =
            state === 'ok'
              ? r?.version && r.version !== a.version
                ? r.version
                : ''
              : state === 'bad'
                ? (r?.error || r?.readiness || '')
                : ''
          return (
            <li key={a.name} class={`agent-row ${state}`}>
              <AgentFace name={a.name} label={a.display_name || a.binary} />
              <div class="agent-id">
                <div class="agent-main">
                  <span class="agent-name">{a.display_name || a.binary}</span>
                  {/* The name is how you say it, the binary is how you type
                      it: the chip keeps both without a second line. */}
                  <span class="agent-bin mono">{a.binary}</span>
                </div>
                {/* The second line is the machine-readable identity: path, then
                    version. Keeping both here means one agent's long build hash
                    no longer stretches the name row out of alignment. */}
                {a.installed ? (
                  <div class="agent-meta">
                    {a.path && <span class="agent-path mono" title={a.path}>{a.path}</span>}
                    {a.version && (
                      <span class="agent-version mono" title={a.version}>{a.version}</span>
                    )}
                  </div>
                ) : a.install_hint ? (
                  <div class="agent-install">
                    <span class="agent-path mono" title={a.install_hint}>
                      {t('settings.agentInstall')} {a.install_hint}
                    </span>
                    <InstallCopy text={a.install_hint} />
                  </div>
                ) : null}
              </div>
              <div class="agent-state">
                <span class={`agent-pill ${state}`}>
                  <span class="agent-pill-dot" aria-hidden="true" />
                  {label}
                </span>
                {a.installed ? (
                  <button
                    class="btn small agent-test"
                    disabled={testing !== ''}
                    onClick={() => test(a.name)}
                  >
                    <Icon name="activity" />
                    {t('settings.agentTest')}
                  </button>
                ) : a.install_hint?.startsWith('npm install -g ') ? (
                  <button class="btn small agent-test" type="button" disabled={!!testing} onClick={() => void install(a)}>
                    {testing === a.name ? t('common.loading') : t('team.install')}
                  </button>
                ) : (
                  a.install_url && (
                    <a
                      class="btn small agent-test"
                      href={a.install_url}
                      target="_blank"
                      rel="noreferrer"
                    >
                      <Icon name="download" />
                      {t('settings.agentDownload')}
                    </a>
                  )
                )}
                <ItemSettings
                  id={settingsId(a.name)}
                  label={t('settings.itemSettingsFor', { name: a.display_name || a.binary })}
                  title={a.display_name || a.binary}
                >
                  <AgentExecutionFields ctrl={ctrl} agent={a.name} />
                </ItemSettings>
              </div>
              {detail && (
                <p class="agent-detail" title={detail}>
                  {detail}
                </p>
              )}
            </li>
          )
        })}
        {extras.map((name) => (
          <li key={`custom:${name}`} class="agent-row custom">
            <AgentFace name={name} label={name} />
            <div class="agent-id">
              <div class="agent-main">
                <span class="agent-name">{name}</span>
                <span class="agent-bin mono">{t('settings.customAgent')}</span>
              </div>
              <div class="agent-meta">
                <span class="agent-path mono" title={name}>{name}</span>
              </div>
            </div>
            <div class="agent-state">
              <span class="agent-pill">
                <span class="agent-pill-dot" aria-hidden="true" />
                {t('settings.customAgent')}
              </span>
              <ItemSettings
                id={settingsId(name)}
                label={t('settings.itemSettingsFor', { name })}
                title={name}
              >
                <AgentExecutionFields ctrl={ctrl} agent={name} />
              </ItemSettings>
            </div>
          </li>
        ))}
      </ul>
    </div>
  )
}

// The settings sheet owns the draft and the request, so changing sections
// cannot discard unsaved input or interrupt a save already in progress.
function useMCPSettings(visible: boolean) {
  const [draft, setDraft] = useState<string | null>(null)
  const [saved, setSaved] = useState<MCPSettings | null>(null)
  const [loading, setLoading] = useState(false)
  const [saving, setSaving] = useState(false)
  const [loadError, setLoadError] = useState('')
  const [saveError, setSaveError] = useState('')
  const [notice, setNotice] = useState('')
  const requesting = useRef(false)

  async function load() {
    if (requesting.current) return
    requesting.current = true
    setLoading(true)
    try {
      setSaved(await api.getMCPSettings())
      setLoadError('')
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : String(err))
    } finally {
      requesting.current = false
      setLoading(false)
    }
  }

  useEffect(() => {
    if (visible) void load()
  }, [visible])

  const command = draft ?? saved?.command ?? ''
  const dirty = draft !== null && command.trim() !== (saved?.command.trim() ?? '')

  async function save() {
    if (requesting.current || !dirty) return
    requesting.current = true
    setSaving(true)
    setSaveError('')
    setNotice('')
    try {
      const next = await api.putMCPSettings({ command: command.trim() })
      setDraft((current) => current === draft ? null : current)
      setSaved(next)
      setLoadError('')
      setNotice(t('settings.mcpSaved'))
    } catch (err) {
      setSaveError(err instanceof Error ? err.message : String(err))
    } finally {
      requesting.current = false
      setSaving(false)
    }
  }

  function discard() {
    setDraft(null)
    setSaveError('')
    setNotice('')
  }

  function edit(value: string) {
    setDraft(value)
    setNotice('')
  }

  return { command, dirty, saved, loading, saving, loadError, saveError, notice, load, save, discard, edit }
}

/** Saving validates the stdio command before hot-swapping the engine. */
function MCPSection({ actions, settings }: { actions: SettingsActionsStore; settings: ReturnType<typeof useMCPSettings> }) {
  const { command, dirty, saved, loading, saving, loadError, saveError, notice, load, save, discard, edit } = settings
  useSettingsActions(actions, {
    dirty: dirty && !loading,
    saving,
    error: saveError,
    notice,
    busyLabel: t('settings.mcpValidating'),
    save: () => void save(),
    discard,
  })

  if (!saved && !loadError) return null

  return (
    <form
      class="card settings-card mcp-card"
      onSubmit={(e) => {
        e.preventDefault()
        void save()
      }}
    >
      <div class="field-group">
        <label for="mcp-command">{t('settings.mcpCommand')}</label>
        <input
          id="mcp-command"
          class="input mono"
          type="text"
          placeholder={t('settings.mcpPlaceholder')}
          value={command}
          onInput={(e) => edit(e.currentTarget.value)}
        />
        <p class="hint">{t('settings.mcpHelp')}</p>
      </div>
      {loadError && (
        <>
          <p class="gate-error" role="alert">{loadError}</p>
          <button type="button" class="btn" onClick={() => void load()} disabled={loading || saving}>
            {t('common.retry')}
          </button>
        </>
      )}
    </form>
  )
}
