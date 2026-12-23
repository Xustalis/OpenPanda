// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useMemo, useRef, useState } from 'preact/hooks'
import { locale, localeNames, locales, setLocale, t, type Locale } from '../i18n'
import { navigateView, visibleNavViews } from '../nav'
import { useTeamFeature } from '../hooks'
import { setTheme, theme, type Theme } from '../theme'
import { shortcutFor, useBindings } from '../shortcuts'
import { rank } from './fuzzy'
import { Icon, type IconName } from './icons'
import { useModalFocus } from './modal-focus'
import { openNotifications } from './notifications'

// ⌘K command palette. Every destination and appearance switch in the console
// reachable from one keystroke, so learning the sidebar's tree is optional
// rather than required — the fastest path to "Reminders" should be typing
// "rem", not remembering which of four collapsed groups it lives under.
//
// The command list is derived from nav.ts, not written out again here: a view
// added to the sidebar is in the palette the same day.

// Exported so the chat composer's `/` completion can borrow the same command
// list instead of maintaining a second one.
export interface Command {
  id: string
  /** Localized section heading, shown above the row in the unfiltered list. */
  group: string
  /** Localized label — the primary thing the query is matched against. */
  label: string
  /** The row's glyph. Every command has one: a column of bare labels gave the
   *  list no silhouette to scan, and the rest of the console leads every row
   *  with a 16px mark. */
  icon: IconName
  /** Extra English search terms, so `queue` finds 队列 in any locale. */
  alias?: string
  /** Right-aligned note: the current value of a setting, mostly. */
  hint?: string
  /** This row *is* the current value (the active theme, the active locale).
   *  Drawn as a check rather than a "✓" glyph so it matches the icon column. */
  checked?: boolean
  run(): void
}

let openFn: (() => void) | null = null

/** Open the palette from anywhere (the sidebar's trigger button). No-op until
 *  the host is mounted, which matches ConfirmHost's contract. */
export function openPalette(): void {
  openFn?.()
}

/** Mount once in the app shell, below the sidebar so it can cover it. */
export function PaletteHost({ onLogout }: { onLogout(): void }) {
  const bindings = useBindings()
  const teamEnabled = useTeamFeature()
  const [open, setOpen] = useState(false)
  const [query, setQuery] = useState('')
  const [cursor, setCursor] = useState(0)
  const input = useRef<HTMLInputElement>(null)
  const list = useRef<HTMLDivElement>(null)
  const dialog = useRef<HTMLDivElement>(null)

  // Focus trap: focus lands in the box on open, Tab cycles inside the
  // palette only, and closing restores focus to whatever opened it.
  useModalFocus(dialog, open)

  useEffect(() => {
    openFn = () => setOpen(true)
    return () => {
      openFn = null
    }
  }, [])

  // ⌘K / Ctrl+K anywhere, including from inside the chat composer — the whole
  // point is that it works without first reaching for the mouse. A modal
  // dialog (设置) is the exception: it lives in the top layer, so a palette
  // raised behind it would be invisible while stealing the keyboard.
  useEffect(() => {
    const on = (e: KeyboardEvent) => {
      if (shortcutFor(e, bindings) === 'search') {
        if (document.querySelector('dialog[open], [aria-modal=true]:not(.palette)')) return
        e.preventDefault()
        setOpen((v) => !v)
      }
    }
    addEventListener('keydown', on)
    return () => removeEventListener('keydown', on)
  }, [bindings])

  // A fresh open is a fresh search (the trap puts the caret in the box).
  useEffect(() => {
    if (!open) return
    setQuery('')
    setCursor(0)
  }, [open])

  const commands = useMemo(() => (open ? buildCommands(onLogout) : []), [open, onLogout, teamEnabled])
  const shown = useMemo(
    () => rank(commands, query.trim(), (c) => [c.label, c.alias ?? '']),
    [commands, query],
  )
  // Ranking reorders on every keystroke; the highlight follows the top hit
  // rather than whatever row happens to sit at the old index.
  useEffect(() => setCursor(0), [query])

  const grouped = query.trim() === ''

  // The unfiltered list keeps its headings; a filtered one is a single ranked
  // run, because a section label over two hits is noise. Sections are built
  // from `shown` and keep each row's index in it, so the cursor stays an index
  // into the flat ranking rather than into whatever the DOM happens to show.
  // (Above the early return: a hook may not be skipped on the closed render.)
  const sections = useMemo(() => {
    if (!grouped) return [{ group: '', rows: shown.map((cmd, i) => ({ cmd, i })) }]
    const out: Array<{ group: string; rows: Array<{ cmd: Command; i: number }> }> = []
    for (const [i, cmd] of shown.entries()) {
      const tail = out[out.length - 1]
      if (tail && tail.group === cmd.group) tail.rows.push({ cmd, i })
      else out.push({ group: cmd.group, rows: [{ cmd, i }] })
    }
    return out
  }, [grouped, shown])

  if (!open) return null

  function runAt(i: number) {
    const cmd = shown[i]
    if (!cmd) return
    setOpen(false)
    cmd.run()
  }

  function onKeyDown(e: KeyboardEvent) {
    const step = (d: number) => {
      e.preventDefault()
      if (shown.length === 0) return
      const next = (cursor + d + shown.length) % shown.length
      setCursor(next)
      // Keep the highlight on screen — the list scrolls, the selection must
      // not slide out from under the arrow keys.
      list.current?.querySelector(`[data-idx="${next}"]`)?.scrollIntoView({ block: 'nearest' })
    }
    if (e.key === 'ArrowDown' || (e.ctrlKey && e.key === 'n')) return step(1)
    if (e.key === 'ArrowUp' || (e.ctrlKey && e.key === 'p')) return step(-1)
    if (e.key === 'Enter' && !e.isComposing && e.keyCode !== 229) {
      e.preventDefault()
      runAt(cursor)
      return
    }
    if (e.key === 'Escape') {
      e.preventDefault()
      setOpen(false)
    }
  }

  return (
    <div
      class="palette-backdrop"
      onClick={(e) => {
        if (e.target === e.currentTarget) setOpen(false)
      }}
    >
      <div ref={dialog} class="palette" role="dialog" aria-modal="true" aria-label={t('palette.title')}>
        <div class="palette-head">
          <Icon name="search" size={16} />
          <input
            ref={input}
            class="palette-input"
            type="text"
            role="combobox"
            aria-expanded="true"
            aria-controls="palette-list"
            aria-autocomplete="list"
            placeholder={t('palette.placeholder')}
            value={query}
            onInput={(e) => setQuery((e.target as HTMLInputElement).value)}
            onKeyDown={onKeyDown}
          />
        </div>
        <div class="palette-list" id="palette-list" role="listbox" ref={list}>
          {sections.map((sec) => (
            <div
              key={sec.group || 'results'}
              class="palette-section"
              role="group"
              aria-label={sec.group || undefined}
            >
              {sec.group && (
                <div class="palette-group" aria-hidden="true">
                  {sec.group}
                </div>
              )}
              {sec.rows.map(({ cmd, i }) => (
                <button
                  key={cmd.id}
                  data-idx={i}
                  class={`palette-item${i === cursor ? ' active' : ''}`}
                  role="option"
                  aria-selected={i === cursor}
                  onMouseMove={() => setCursor(i)}
                  onClick={() => runAt(i)}
                >
                  <Icon name={cmd.icon} size={16} />
                  <span class="palette-label">{cmd.label}</span>
                  {cmd.checked ? (
                    <Icon name="check" size={14} class="palette-check" />
                  ) : (
                    cmd.hint && <span class="palette-hint">{cmd.hint}</span>
                  )}
                </button>
              ))}
            </div>
          ))}
          {shown.length === 0 && <p class="palette-empty">{t('palette.noMatch')}</p>}
        </div>
        <div class="palette-foot">
          <span>
            <kbd>↑</kbd>
            <kbd>↓</kbd> {t('palette.footMove')}
          </span>
          <span>
            <kbd>↵</kbd> {t('palette.footRun')}
          </span>
          <span class="palette-foot-end">
            <kbd>esc</kbd> {t('palette.footClose')}
          </span>
        </div>
      </div>
    </div>
  )
}

/** The command list, rebuilt on each open so labels follow the locale and the
 *  appearance/language hints show what is currently selected. */
export function buildCommands(onLogout: () => void): Command[] {
  const go = t('palette.group.go')
  // Keyed by view, not by the board it opens: 队列·任务·项目 hosts two boards
  // under one destination, so the keywords split per tab (`queue …` still finds
  // the kanban, `plans …` still finds the pipelines) instead of piling onto one
  // row and matching every query twice.
  const goAliases: Record<string, string> = {
    sessions: 'chat sessions threads conversation',
    control: 'control queue tasks board kanban approvals review',
    'control:plans': 'control plans pipeline stages',
    'control:projects': 'control projects workspaces repos directories',
    workspace: 'workspace map topology devices graph network fleet wiring',
    team: 'team people members collaborators',
    memory: 'memory knowledge graph store brain dreams topics daily projects',
    circle: 'circle peer notes group panda companions shares',
    autonomy: 'autonomy proactive tempo grants budget guardrails schedule',
    settings: 'settings preferences config',
  }
  // The tabs 队列·任务·项目 absorbed still answer to their old names. The alias
  // above is English-only by convention; without this a zh/ja/es/de user who
  // types 任务队列 (or its translation) gets no hit, because the row is now
  // labelled 队列·任务·项目. Search, not display: the label stays the merged name.
  const formerName: Record<string, string> = {
    control: t('nav.queue'),
    'control:plans': t('nav.plans'),
    'control:projects': t('nav.projects'),
  }
  // The glyph each destination wears. The rail's own marks where it has one
  // (工作空间, 队列·任务·项目, 团队, 记忆, 设置) and the board's tab marks for the
  // two boards that are tabs rather than rows — a palette row and the row it
  // stands for should be recognisably the same place.
  const viewIcon: Record<string, IconName> = {
    sessions: 'message',
    workspace: 'devices',
    control: 'kanban',
    'control:plans': 'route',
    'control:projects': 'folder',
    team: 'users',
    memory: 'orbit',
    circle: 'message',
    autonomy: 'sparkles',
    profile: 'user',
    settings: 'gear',
  }
  // Hiding a rail row is not enough: ⌘K is a second way into every view, and
  // a disabled feature must not stay reachable by typing "team".
  const cmds: Command[] = visibleNavViews()
    .map(([view, key]) => ({
      id: `go:${view}`,
      group: go,
      label: t(key),
      hint: view === 'team' ? t('team.experimental') : undefined,
      icon: viewIcon[view] ?? 'arrow-right',
      alias: [goAliases[view] ?? view, formerName[view] ?? ''].filter(Boolean).join(' '),
      run: () => navigateView(view),
    }))

  // 通知 is a card behind the rail's bell, not a destination — but "notify",
  // "alarm" and the old "reminder" are all how you would ask for it, and
  // typing any of them has to find it. It rides the go group because that is
  // the group a reader looks in.
  cmds.push({
    id: 'action:notifications',
    group: go,
    label: t('nav.notifications'),
    icon: 'bell',
    alias: 'notifications notify alerts alarm inbox devices pairing reminder reminders',
    run: openNotifications,
  })

  const settingsTabs: Array<{ tab: string; key: string; icon: IconName; alias: string }> = [
    { tab: 'general', key: 'settings.group.general', icon: 'gear', alias: 'general language theme appearance session logout terms' },
    { tab: 'shortcuts', key: 'settings.shortcuts', icon: 'keyboard', alias: 'shortcuts hotkeys keybindings keyboard' },
    { tab: 'models', key: 'settings.model', icon: 'cpu', alias: 'models model llm config ai' },
    { tab: 'team', key: 'nav.team', icon: 'users', alias: 'experimental team tasks collaboration enable disable' },
    { tab: 'policy', key: 'settings.policy', icon: 'shield', alias: 'policy security rules permissions' },
    { tab: 'autonomy', key: 'nav.autonomy', icon: 'sparkles', alias: 'autonomy proactive tempo grants budget guardrails' },
    { tab: 'commitments', key: 'nav.commitments', icon: 'check', alias: 'commitments promises waiting reply overdue ledger' },
    { tab: 'agents', key: 'settings.group.agents', icon: 'bot', alias: 'agents subagents roles execution limits' },
    { tab: 'channels', key: 'settings.channels', icon: 'plug', alias: 'channels mobile weixin wechat feishu telegram qq dingtalk' },
    { tab: 'mcp', key: 'settings.mcp', icon: 'plug', alias: 'mcp tools servers integrations' },
    { tab: 'skills', key: 'nav.skills', icon: 'sparkles', alias: 'skills capabilities plugins tools hub import' },
    { tab: 'system', key: 'nav.system', icon: 'activity', alias: 'system status health audit metrics telemetry' },
  ]
  for (const s of settingsTabs) {
    cmds.push({
      id: `settings:${s.tab}`,
      group: t('nav.settings'),
      label: t(s.key),
      // The settings sheet's own rail icons, so a row here and a row there are
      // visibly the same section.
      icon: s.icon,
      alias: s.alias,
      run: () => navigateView(`settings:${s.tab}`),
    })
  }

  const themes: Array<[Theme, string, IconName]> = [
    ['light', 'settings.theme.light', 'sun'],
    ['dark', 'settings.theme.dark', 'moon'],
    ['auto', 'settings.theme.auto', 'monitor'],
  ]
  for (const [value, key, icon] of themes) {
    cmds.push({
      id: `theme:${value}`,
      // Reuses the settings page's own wording — two names for one switch is
      // exactly the kind of thing that makes a console feel bigger than it is.
      group: t('settings.theme'),
      label: t(key),
      icon,
      alias: `theme appearance ${value}`,
      checked: theme() === value,
      run: () => setTheme(value),
    })
  }

  for (const l of locales) {
    cmds.push({
      id: `lang:${l}`,
      group: t('palette.group.language'),
      label: localeNames[l],
      icon: 'globe',
      alias: `language locale ${l}`,
      checked: locale() === l,
      run: () => setLocale(l as Locale),
    })
  }

  cmds.push({
    id: 'session:logout',
    group: t('palette.group.account'),
    label: t('token.logout'),
    icon: 'log-out',
    alias: 'logout sign out token',
    run: onLogout,
  })
  return cmds
}
