// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import { PandaLockup, PandaMark } from './brand/panda'
import { api, clearToken, currentToken, displayVersion, isHeaderSafeToken, onUnauthorized, setToken, type SelfInfo, type Session, type UpdateStatus } from './api/client'
import { loadPartnerSession } from './utils/partner-session'
import { onLocaleChange, t } from './i18n'
import { busSubscribeChange, useAsync, useChangeSignal, useTeamFeature } from './hooks'
import { isSelfNodeUp } from './format/node-status'
import { isTeamRoute, navigate, parseHash, type Route } from './nav'
import { onTeamFeatureChange } from './features'
import { lazy, Suspense } from 'preact/compat'
import { SessionsView, type SessionGitOperation } from './views/sessions'
import { installClickFeedback } from './components/click-feedback'
import { SidebarHistory } from './views/sidebar-history'
import { PartnerKnockToast } from './components/partner-knock'
import type { TourPhase } from './views/onboarding-guide'
import { ModelNotice, OnboardingBanner, useOnboardingState } from './views/onboarding'
import { SetupFlow } from './views/setup-flow'
import { setupRequired } from './utils/onboarding'

// Only the thread shell is on the first-paint path. The boards, settings and
// the graph are route-scoped; splitting them keeps the initial bundle from
// carrying every view a reader may never open.
const ControlView = lazy(() => import('./views/control').then((m) => ({ default: m.ControlView })))
const DetailView = lazy(() => import('./views/detail').then((m) => ({ default: m.DetailView })))
const WorkspaceView = lazy(() => import('./views/workspace').then((m) => ({ default: m.WorkspaceView })))
const TeamView = lazy(() => import('./views/team').then((m) => ({ default: m.TeamView })))
const MemoryView = lazy(() => import('./views/memory').then((m) => ({ default: m.MemoryView })))
const ProactiveInbox = lazy(() => import('./components/proactive-inbox.tsx').then((m) => ({ default: m.ProactiveInbox })))
const MobilePeerCircleView = lazy(() => import('./views/mobile/peer-circle.tsx').then((m) => ({ default: m.MobilePeerCircleView })))
const ProfileView = lazy(() => import('./views/profile').then((m) => ({ default: m.ProfileView })))
const SettingsView = lazy(() => import('./views/settings').then((m) => ({ default: m.SettingsView })))
// The same chunks, warm. A lazy view is fetched the instant the reader picks a
// destination — which means the outgoing page is already gone while the module
// is still on the wire, and the canvas sits empty for the length of a round
// trip (measured at ~90-150ms on a loopback node; a real link is worse). That
// gap, not the fade after it, is what made the rail feel sticky. Warming the
// chunks while the console is idle keeps the split intact — nothing joins the
// first paint — and lets a switch land on the next frame. The imports share
// the module registry with the `lazy()` calls above, so a warm view resolves
// without a second request.
const ROUTE_CHUNKS: Array<() => Promise<unknown>> = [
  () => import('./views/control'),
  () => import('./views/workspace'),
  () => import('./views/memory'),
  () => import('./components/proactive-inbox.tsx'),
  () => import('./views/mobile/peer-circle.tsx'),
  () => import('./views/profile'),
  () => import('./views/settings'),
  () => import('./views/detail'),
  () => import('./views/team'),
]
import { ToastHost } from './components/toast'
import { Icon } from './components/icons'
import { ConfirmHost } from './components/confirm'
import { chordOf, shortcutFor, shortcutKeys, useBindings } from './shortcuts'
import { PaletteHost, openPalette } from './components/palette'
import { NotificationBell, openNotifications } from './components/notifications'
import { PairRequestHost } from './components/pair-request-host'
import { AutonomyInvite } from './components/autonomy-invite'

/** Re-render the subtree on locale change (the whole shell is cheap). */
function useLocaleRerender(): void {
  const [, force] = useState(0)
  useEffect(() => onLocaleChange(() => force((v) => v + 1)), [])
}

/** Fetch every route chunk once the console is idle (see ROUTE_CHUNKS).
 *  Failures are swallowed: a prefetch that misses is just the old lazy
 *  behaviour, and the view will ask for its chunk again when it is opened. */
function useWarmRouteChunks(): void {
  useEffect(() => {
    let cancelled = false
    const warm = () => {
      if (cancelled) return
      for (const load of ROUTE_CHUNKS) void load().catch(() => {})
    }
    // Not every engine has requestIdleCallback (Safari); a timeout after the
    // first paint carries the same intent without a polyfill.
    if (typeof requestIdleCallback === 'function') {
      const id = requestIdleCallback(warm, { timeout: 2000 })
      return () => {
        cancelled = true
        cancelIdleCallback(id)
      }
    }
    const t = setTimeout(warm, 1200)
    return () => {
      cancelled = true
      clearTimeout(t)
    }
  }, [])
}

/** Hash-based routing: back/forward work, deep links to a task work. */
function useRoute(): Route {
  const [route, setRoute] = useState<Route>(parseHash)
  useEffect(() => {
    const on = () => setRoute(parseHash())
    addEventListener('hashchange', on)
    const stop = onTeamFeatureChange(on)
    return () => {
      removeEventListener('hashchange', on)
      stop()
    }
  }, [])
  return route
}

export function App() {
  useEffect(installClickFeedback, [])
  useLocaleRerender()
  useWarmRouteChunks()
  const bindings = useBindings()
  const route = useRoute()
  const teamEnabled = useTeamFeature()
  // currentToken, not getToken: a one-shot link (?token=…) is consumed at
  // module load and, when the browser refuses localStorage, lives only in the
  // in-memory fallback. Asking storage alone here read that fallback as "not
  // connected" and left the reader on the token page with the URL token
  // already stripped — unable to retry, unable to get in.
  const [authed, setAuthed] = useState<boolean>(currentToken() !== '')
  const [onboarding, setOnboarding, checkingSetup] = useOnboardingState(authed)
  const consoleReady = authed && !checkingSetup && !(onboarding && setupRequired(onboarding))
  const openedPartnerHome = useRef(false)
  useEffect(() => {
    if (!authed) {
      openedPartnerHome.current = false
      return
    }
    if (!onboarding?.onboarded || openedPartnerHome.current) return
    const hash = location.hash
    if (hash && hash !== '#/' && hash !== '#') return
    openedPartnerHome.current = true
    loadPartnerSession().then((s) => {
      if (s?.id && (location.hash === hash || location.hash === '' || location.hash === '#/')) {
        navigate({ view: 'sessions', id: s.id }, true)
      }
    }).catch(() => {})
  }, [authed, onboarding?.onboarded])
  const hadModel = useRef<boolean | undefined>(undefined)
  useEffect(() => {
    const configured = onboarding?.model_configured
    const firstSave = hadModel.current === false && configured === true
    hadModel.current = configured
    if (!firstSave || !consoleReady) return
    const here = location.hash
    let alive = true
    loadPartnerSession(true).then((s) => {
      if (!alive || here !== location.hash || !s?.id || s.kind !== 'primary_partner') return
      if (s.turns?.length === 1 && s.turns[0]?.idempotency_key === 'partner:icebreaker') {
        navigate({ view: 'sessions', id: s.id }, true)
      }
    }).catch(() => {})
    return () => { alive = false }
  }, [consoleReady, onboarding?.model_configured])
  const [gateError, setGateError] = useState('')
  const [menuOpen, setMenuOpen] = useState(false)
  const gitOperationRef = useRef<SessionGitOperation | null>(null)
  const [gitOperation, setGitOperation] = useState<SessionGitOperation | null>(null)
  const [lastGitChange, setLastGitChange] = useState<SessionGitOperation | null>(null)

  // The chat can unmount while a request is still running.
  async function runSessionGitOperation(operation: SessionGitOperation, perform: () => Promise<boolean>) {
    if (gitOperationRef.current) return
    gitOperationRef.current = operation
    setGitOperation(operation)
    try {
      if (await perform()) setLastGitChange(operation)
    } finally {
      gitOperationRef.current = null
      setGitOperation(null)
    }
  }
  const confirmingPlans = useRef(new Set<string>())
  const [planConfirmations, setPlanConfirmations] = useState<ReadonlySet<string>>(new Set())

  async function runPlanConfirmation(sid: string, perform: () => Promise<void>) {
    const pending = confirmingPlans.current
    if (pending.has(sid)) return
    pending.add(sid)
    setPlanConfirmations(new Set(pending))
    try {
      await perform()
    } finally {
      pending.delete(sid)
      setPlanConfirmations(new Set(pending))
    }
  }
  const [tourPhase, setTourPhase] = useState<TourPhase>(null)
  const railOpen = tourPhase ? tourPhase === 'navigation' : menuOpen
  const sidebar = useRef<HTMLElement>(null)

  // 设置 is a sheet, not a destination: opening it raises a top-layer dialog
  // over whatever you were reading and closing it drops you back there. The
  // hash still carries the route (deep links and the back button keep
  // working), so the view underneath has to be remembered rather than
  // re-derived — `#/settings` says nothing about what it was opened from.
  const lastView = useRef<Route>({ view: 'sessions', id: null })
  if (route.view !== 'settings') lastView.current = route
  // Turning off the experiment must also unmount a team page behind Settings
  // and prevent the sheet's close button from reopening it.
  if (!teamEnabled && isTeamRoute(lastView.current)) lastView.current = { view: 'sessions', id: null }
  const base: Route = route.view === 'settings' ? lastView.current : route
  const { data: selfInfo } = useAsync<SelfInfo>(() => api.self(), [authed])

  useEffect(() => onUnauthorized(() => setAuthed(false)), [])
  // A route change means the reader picked a destination; the mobile panel
  // has done its job and must not cover the page they asked for.
  useEffect(() => setMenuOpen(false), [route])
  useEffect(() => {
    if (!menuOpen) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setMenuOpen(false)
    }
    const onDown = (e: MouseEvent) => {
      if (!sidebar.current?.contains(e.target as Node)) setMenuOpen(false)
    }
    document.addEventListener('keydown', onKey)
    document.addEventListener('mousedown', onDown)
    return () => {
      document.removeEventListener('keydown', onKey)
      document.removeEventListener('mousedown', onDown)
    }
  }, [menuOpen])

  // #/reminders and #/notifications are not destinations — the bell owns that
  // surface, and a bookmark saved when it was a 设置 tab (or when it was still
  // called 提醒) still has to land somewhere useful. It drops the reader on the
  // thread with the card raised, and the URL is rewritten because the card is
  // state, not a route. Keyed on the route so a hash typed into the address bar
  // of an already-open tab works too, and gated on `authed` so a bookmark
  // opened against the token gate keeps its meaning — consuming it before the
  // bell mounted would lose the card.
  useEffect(() => {
    if (!consoleReady) return
    const path = location.hash.replace(/^#\/?/, '')
    if (!path.startsWith('reminders') && !path.startsWith('notifications')) return
    history.replaceState(null, '', '#/chat')
    requestAnimationFrame(() => openNotifications())
  }, [route, consoleReady])


  useEffect(() => {
    if (!consoleReady) return
    const handleShortcut = (event: KeyboardEvent) => {
      if (document.querySelector('dialog[open], [aria-modal=true]')) return
      if (event.target instanceof HTMLElement && (event.target.isContentEditable || event.target.closest('input, textarea, select, [role="textbox"]'))) return
      const actions = {
        guide: () => navigate({ view: 'settings', tab: 'shortcuts' }),
        plans: () => navigate({ view: 'control', tab: 'plans' }),
        projects: () => navigate({ view: 'control', tab: 'projects' }),
        memory: () => navigate({ view: 'memory' }),
        settings: () => navigate({ view: 'settings' }),
        chat: () => navigate({ view: 'sessions', id: null }),
        workspace: () => navigate({ view: 'workspace' }),
        control: () => navigate({ view: 'control' }),
        notifications: openNotifications,
      }
      const id = shortcutFor(event, bindings)
      if (id && Object.hasOwn(actions, id)) {
        event.preventDefault()
        setMenuOpen(false)
        actions[id as keyof typeof actions]()
      }
    }
    window.addEventListener('keydown', handleShortcut)
    return () => window.removeEventListener('keydown', handleShortcut)
  }, [consoleReady, bindings])

  if (!authed) {
    return (
      <TokenGate
        error={gateError}
        onConnected={() => {
          setGateError('')
          setAuthed(true)
        }}
        onRejected={() => setGateError(t('token.invalid'))}
        onUnreachable={() => setGateError(t('token.unreachable'))}
      />
    )
  }

  // 任务详情 is a drill-down of the board, so it keeps 队列·任务·项目 lit on the rail.
  const active: string = route.view === 'detail' ? 'control' : route.view === 'work' ? 'team' : route.view
  const newChatActive = route.view === 'sessions' && !route.id
  const reviewCount = useReviewCount()
  if (checkingSetup) return <main class="view-loading" aria-busy="true" />
  // Keep feedback mounted across the handoff from setup to the first chat.
  const toasts = <ToastHost placement={base.view === 'workspace' ? 'top-center' : 'bottom-right'} />
  // First-run setup is a full-screen flow before the console: the model must
  // be configured, then the conversational pass. Skipping records `onboarded`
  // too, so the shell opens with the existing terms/model notices instead.
  if (onboarding && setupRequired(onboarding)) {
    return <>{toasts}<SetupFlow state={onboarding} onState={setOnboarding} /></>
  }
  const logout = () => {
    setMenuOpen(false)
    // Disconnecting from inside the settings sheet would otherwise leave the
    // hash on #/settings: the token gate takes over, and reconnecting would
    // drop the reader straight back into the sheet they just left. Close it
    // first, so the gate hands them back the page they were reading.
    if (route.view === 'settings') navigate(lastView.current)
    clearToken()
    setAuthed(false)
  }

  const shell = (
    <div class="shell">
      <ConfirmHost />
      <PaletteHost onLogout={logout} />
      {/* Ambient, not a route: a pairing request expires in four minutes, so
          it cannot live inside 工作空间 → 连接设备 and wait to be found. */}
      <PairRequestHost />
      <aside
        ref={sidebar}
        class={`sidebar${railOpen ? ' mobile-open' : ''}`}
      >
        {/* One line of chrome at the head of the rail: the name and the one
            ambient action that works from any view. The name is a label, not a
            control — it used to open 队列·任务·项目 → 项目, which meant a stray click on
            the wordmark threw the reader out of whatever thread they were in.
            The projects board is still one click away in the rail below. No
            chevron after the name either: the head is the quietest thing in
            the column, and the search field that used to live here is now a
            magnifier, because a bordered input plus a "Ctrl K" chip made the
            head the heaviest thing in a column whose whole job is to be quiet
            enough to scan. */}
        <div class="sidebar-head">
          <div class="sidebar-workspace">
            <span class="sidebar-workspace-name">
              Open<b>Panda</b>
            </span>
          </div>
          <div class="sidebar-head-actions">
            <button
              type="button"
              class="icon-btn mobile-menu-btn"
              aria-label={t(railOpen ? 'nav.menuClose' : 'nav.menuOpen')}
              aria-expanded={railOpen}
              aria-controls="sidebar-panel"
              onClick={() => setMenuOpen((open) => !open)}
            >
              <Icon name={railOpen ? 'x' : 'menu'} />
            </button>
          </div>
        </div>
        <div class="sidebar-panel" id="sidebar-panel">
        <SidebarPartner
          activeId={route.view === 'sessions' ? route.id : null}
          onOpen={(id) => navigate({ view: 'sessions', id })}
        />

        <nav class="nav-quick" aria-label={t('nav.quickAria')}>
          <button
            type="button"
            class={`nav-item nav-new-chat${newChatActive ? ' active' : ''}`}
            aria-current={newChatActive ? 'page' : undefined}
            data-tour-target="new-chat"
            onClick={() => navigate({ view: 'sessions', id: null })}
          >
            <Icon name="square-pen" />
            <span class="nav-label">{t('sessions.new')}</span>
            {chordOf('chat', bindings) && <kbd class="nav-key">{shortcutKeys(chordOf('chat', bindings)).join(' ')}</kbd>}
          </button>
          <button
            type="button"
            class="nav-search"
            title={`${t('palette.trigger')} ${shortcutKeys(chordOf('search', bindings)).join(' ')}`}
            aria-label={t('palette.trigger')}
            onClick={() => {
              setMenuOpen(false)
              openPalette()
            }}
          >
            <Icon name="search" />
            <span class="nav-search-label">{t('palette.trigger')}</span>
            {chordOf('search', bindings) && <kbd class="nav-key">{shortcutKeys(chordOf('search', bindings)).join(' ')}</kbd>}
          </button>
          <div class={`nav-item nav-destination${active === 'control' ? ' active' : ''}`}>
            <a href="#/control?tab=queue" data-tour-target="control" class="nav-destination-link" aria-current={active === 'control' ? 'page' : undefined}>
              <Icon name="list-checks" />
              <span class="nav-label">{t('work.mine')}</span>
            </a>
            {reviewCount > 0 && (
              <button
                type="button"
                class="nav-badge"
                title={t('queue.col.review')}
                aria-label={`${t('queue.col.review')} · ${reviewCount}`}
                onClick={() => navigate({ view: 'control', tab: 'queue', review: true })}
              >
                {reviewCount > 99 ? '99+' : reviewCount}
              </button>
            )}
          </div>
          <a
            href="#/inbox"
            class={`nav-item${route.view === 'inbox' ? ' active' : ''}`}
            aria-current={route.view === 'inbox' ? 'page' : undefined}
          >
            <Icon name="target" />
            <span class="nav-label">{t('nav.autonomy')}</span>
          </a>
          <details class="nav-more" open={route.view === 'workspace' || route.view === 'team' || route.view === 'memory' || route.view === 'circle'}>
            <summary class={`nav-item nav-more-summary${route.view === 'workspace' || route.view === 'team' || route.view === 'memory' || route.view === 'circle' ? ' active' : ''}`}>
              <Icon name="more-horizontal" />
              <span class="nav-label">{t('nav.more')}</span>
            </summary>
          <a
            href="#/workspace"
            data-tour-target="workspace"
            class={`nav-item${active === 'workspace' ? ' active' : ''}`}
            aria-current={active === 'workspace' ? 'page' : undefined}
          >
            <Icon name="devices" />
            <span class="nav-label">{t('nav.workspace')}</span>
          </a>
          {teamEnabled && (
            <a
              href="#/team?tab=mine"
              class={`nav-item${active === 'team' ? ' active' : ''}`}
              aria-current={active === 'team' ? 'page' : undefined}
              title={`${t('nav.team')} · ${t('team.experimental')}`}
            >
              <Icon name="users" />
              <span class="nav-label">{t('nav.team')}</span>
              <span class="badge yellow experimental-badge">{t('team.experimental')}</span>
            </a>
          )}
          {/* 记忆 closes the block: what the node has learned is something you
              go and read, not a knob — so it is a destination here rather than
              a tab buried in 设置. 技能 stayed in the sheet because installing
              one *is* configuration. */}
          <a
            href="#/memory"
            data-tour-target="memory"
            class={`nav-item${active === 'memory' ? ' active' : ''}`}
            aria-current={active === 'memory' ? 'page' : undefined}
          >
            <Icon name="orbit" />
            <span class="nav-label">{t('nav.memory')}</span>
          </a>
          <a
            href="#/circle"
            class={`nav-item${active === 'circle' ? ' active' : ''}`}
            aria-current={active === 'circle' ? 'page' : undefined}
          >
            <Icon name="message" />
            <span class="nav-label">{t('partner.circleTitle')}</span>
          </a>
          </details>
        </nav>

        <nav class="primary-nav" aria-label={t('nav.aria')}>
          {/* The rail's tail, not a row inside it. The history is what the rail
              is for, and 对话 above it only named the list again — so the row
              is gone and the list is always visible instead of folded. It
              scrolls with the nav, so a long history never pushes the
              destinations out of reach. */}
          <SidebarHistory
            workspace={route.view === 'sessions' ? route.ws || route.project : undefined}
            activeId={route.view === 'sessions' ? route.id : null}
            onOpenSession={(id) => navigate({ view: 'sessions', id: id || null })}
            onNewChat={(ws) => navigate({ view: 'sessions', id: null, ws })}
          />
        </nav>

        <div class="sidebar-footer">
          {/* The tail is one row: the node chip, then the gear that opens 设置.
              设置 lost its label on purpose — a word as long as
              "Einstellungen" was costing half a row in a 255px rail to say
              something a gear already says, and the icon matches the head's
              search button. 断开连接 is not here any more: it is a session
              verb, and the sheet that describes the session is where it now
              lives (设置 → 通用 → 连接). The update chip stacks above the row
              when the updater has news, so "what I run" and "what I could
              run" read as one block. The no-model card is the same kind of
              standing fact and stacks there too, above the update chip. */}
          <ModelNotice state={onboarding} />
          <UpdateNotice self={selfInfo} />
          <div class="sidebar-foot">
            <SidebarNode self={selfInfo} current={active === 'profile'} />
            <NotificationBell />
            <a
              href="#/settings"
              class={`icon-btn sidebar-gear${active === 'settings' ? ' active' : ''}`}
              title={t('nav.settings')}
              aria-label={t('nav.settings')}
              aria-current={active === 'settings' ? 'page' : undefined}
            >
              <Icon name="gear" />
            </a>
          </div>
        </div>
        </div>
      </aside>
      <main class="main">
        <OnboardingBanner state={onboarding} onState={setOnboarding} onPhase={setTourPhase} />
        <AutonomyInvite visible={!!onboarding?.model_configured && tourPhase === null} />
        <Suspense fallback={<div class="view-loading" aria-busy="true" />}>
        {base.view === 'sessions' && (
          <SessionsView
            activeId={base.id}
            gitOperation={gitOperation}
            lastGitChange={lastGitChange}
            runGitOperation={runSessionGitOperation}
            confirmingPlan={base.id !== null && planConfirmations.has(base.id)}
            runPlanConfirmation={runPlanConfirmation}
            tourActive={tourPhase !== null}
            project={base.project ?? null}
            ws={base.ws ?? null}
            needsModel={onboarding ? !onboarding.model_configured : false}
            onOpenSession={(id) => navigate({ view: 'sessions', id: id || null, project: base.project })}
            onExitProject={() => {
              api.exitProject().catch(() => {})
              navigate({ view: 'sessions', id: null, project: null })
            }}
            onLogout={logout}
          />
        )}
        {base.view === 'control' && (
          <ControlView
            tab={base.tab ?? 'queue'}
            project={base.project}
            focusReview={!!base.review}
            onSelectTab={(tab) => navigate({ view: 'control', tab })}
            onOpen={(id) => navigate({ view: 'detail', id })}
            onOpenSession={(id) => navigate({ view: 'sessions', id })}
            onNewChat={(project) => {
              if (project) api.enterProject(project).catch(() => {})
              navigate({ view: 'sessions', id: null, project })
            }}
            onOpenProject={(name) => {
              api.enterProject(name).catch(() => {})
              navigate({ view: 'sessions', id: null, project: name })
            }}
            onOpenQueue={(name) => navigate({ view: 'control', tab: 'queue', project: name })}
          />
        )}
        {base.view === 'detail' && (
          <DetailView
            id={base.id}
            onBack={() => navigate({ view: 'control', tab: 'queue' })}
            onOpenSession={(sid) => navigate({ view: 'sessions', id: sid })}
            onOpenTask={(tid) => navigate({ view: 'detail', id: tid })}
          />
        )}
        {teamEnabled && base.view === 'team' && <TeamView tab={base.tab || 'spaces'} />}
        {teamEnabled && base.view === 'work' && <TeamView taskKey={base.key} connection={base.connection} />}
        {base.view === 'memory' && <MemoryView />}
        {base.view === 'inbox' && <ProactiveInbox tab={base.tab} />}
        {base.view === 'circle' && <MobilePeerCircleView />}
        {base.view === 'workspace' && <WorkspaceView />}
        {base.view === 'profile' && <ProfileView />}
        {route.view === 'settings' && (
          <SettingsView
            initialSection={route.tab ?? undefined}
            onSelectTab={(tab) => navigate({ view: 'settings', tab })}
            onClose={() => navigate(lastView.current, true)}
            onLogout={logout}
          />
        )}
        </Suspense>
      </main>
    </div>
  )
  return (
    <>
      {toasts}
      <PartnerKnockToast
        activeView={route.view}
        activeSessionId={route.view === 'sessions' ? route.id : null}
        onOpenPartner={(id) => navigate({ view: 'sessions', id })}
      />
      {shell}
    </>
  )
}

/** The rail's update chip: "a newer build exists" (or "the update check gave
 *  up") is a standing fact about this node, so it lives with the other
 *  standing facts in the rail's tail — directly above the node chip, at the
 *  same width — instead of as a full-width bar across the top of every view.
 *  Up there it pushed the page down for news nobody had asked to read, and
 *  the changelog it carried ran the length of the window; here it is a
 *  two-line teaser beside the version it would replace.
 *
 *  It used to collapse itself after 15 seconds. A chip in the rail is not
 *  competing with the page the way a top banner was, and a notice that hides
 *  on its own is a notice nobody reads — so it stays until dismissed, and
 *  设置 → 系统 still owns the full state either way. */
function UpdateNotice({ self }: { self: SelfInfo | null }) {
  const [dismissed, setDismissed] = useState(false)
  const up: UpdateStatus | undefined = self?.update
  if (!up || dismissed) return null
  const paused = up.degraded || (up.stage === 'idle' && !!up.error)
  if (!paused && !up.available) return null
  const close = (
    <button
      class="rail-update-close"
      onClick={() => setDismissed(true)}
      aria-label={t('ui.update.degraded.close')}
    >×</button>
  )
  if (paused) {
    return (
      <div class="rail-update rail-update-warn" role="status">
        <div class="rail-update-head">
          <Icon name="bell-off" class="rail-update-ico" />
          <span class="rail-update-title">{t('ui.update.degraded.title')}</span>
          {close}
        </div>
        <p class="rail-update-sub">{up.error || t('ui.update.degraded.sub')}</p>
        <a class="rail-update-cta" href="#/settings?tab=system">{t('ui.update.degraded.cta')}</a>
      </div>
    )
  }
  // New version available is a rarer, softer path. The updater's `notes` is a
  // changelog index — "**Release notes:** English · [简体中文](…)" followed by
  // the whole section — so it stays on 设置 → 系统, where UpdateNotes renders it
  // as a fold-out. In a 255px rail it was three lines of markdown punctuation
  // and a truncated GitHub URL; the one-line summary says more.
  return (
    <div class="rail-update rail-update-info" role="status">
      <div class="rail-update-head">
        <Icon name="download" class="rail-update-ico" />
        <span class="rail-update-title">
          {t('ui.update.available.title', { version: displayVersion(up.latest, up.latest_codename) })}
        </span>
        {close}
      </div>
      <p class="rail-update-sub">{t('ui.update.available.sub')}</p>
      <a class="rail-update-cta" href="#/settings?tab=system">{t('ui.update.available.cta')}</a>
    </div>
  )
}

/** Sidebar footer's node chip: this machine's name, a running/off status
 *  dot, and the running version — the at-a-glance answer to "is my node up,
 *  and what am I on?". It opens the profile page, which is where those three
 *  facts live in full, alongside the build's codename and its usage
 *  calendar. It used to point at Settings → System, which answered "what am
 *  I on" but buried the identity two tabs deep and had nothing to say about
 *  what this node had actually been doing. */
/** Permanently pinned standalone Panda Assistant window entry in the sidebar,
 *  kept outside project-grouped history so it never lands under "未归属项目" and
 *  never scrolls out of reach. */
function SidebarPartner({
  activeId,
  onOpen,
}: {
  activeId: string | null
  onOpen(id: string): void
}) {
  useLocaleRerender()
  const [partner, setPartner] = useState<Session | null>(null)
  const [name, setName] = useState('Panda')
  const [bio, setBio] = useState('')

  useEffect(() => {
    let alive = true
    loadPartnerSession()
      .then((s) => {
        if (alive && s?.id) setPartner(s)
      })
      .catch(() => {})
    api.nodeProfile()
      .then((res) => {
        if (!alive) return
        if (res.profile?.display_name) setName(res.profile.display_name)
        if (res.profile?.bio) setBio(res.profile.bio)
      })
      .catch(() => {})
    return () => {
      alive = false
    }
  }, [])

  useEffect(() => {
    let alive = true
    let lastSessionFP: string | undefined
    let lastAsstFP: string | undefined
    const stop = busSubscribeChange((ev) => {
      const reconnect = ev.kinds.includes('reconnect')
      if (!reconnect && lastSessionFP === undefined && lastAsstFP === undefined) {
        lastSessionFP = ev.sessionFP
        lastAsstFP = ev.assistantFP
        return
      }
      const sessionFPChanged = lastSessionFP !== undefined && ev.sessionFP !== lastSessionFP
      const sessionChanged = reconnect || sessionFPChanged
      const asstChanged = reconnect || ev.assistantFP !== lastAsstFP
      lastSessionFP = ev.sessionFP
      lastAsstFP = ev.assistantFP
      if (sessionChanged) {
        loadPartnerSession(sessionFPChanged)
          .then((s) => {
            if (alive && s?.id) setPartner(s)
          })
          .catch(() => {})
      }
      if (asstChanged) {
        api.nodeProfile()
          .then((res) => {
            if (!alive) return
            if (res.profile?.display_name) setName(res.profile.display_name)
            if (res.profile?.bio !== undefined) setBio(res.profile.bio)
          })
          .catch(() => {})
      }
    })
    return () => {
      alive = false
      stop()
    }
  }, [])

  async function openPartner() {
    if (partner?.id) {
      onOpen(partner.id)
      return
    }
    try {
      const s = await api.partnerSession()
      if (s?.id) {
        setPartner(s)
        onOpen(s.id)
      }
    } catch {
      /* ignore transient fetch failure */
    }
  }

  const isActive = Boolean(partner?.id && activeId === partner.id)
  const unread = partner?.unread_count ?? 0
  const label = name || partner?.title || 'Panda'

  return (
    <div class="sidebar-partner">
      <button
        type="button"
        class={`nav-partner${isActive ? ' active' : ''}`}
        aria-current={isActive ? 'page' : undefined}
        onClick={() => void openPartner()}
      >
        <span class="nav-partner-avatar" aria-hidden="true">
          <PandaMark size={16} />
          <span class="nav-partner-dot" />
        </span>
        <span class="nav-partner-text">
          <span class="nav-partner-name">{label}</span>
          <span class="nav-partner-sub">{bio || t('partner.quietLine')}</span>
        </span>
        {unread > 0 ? (
          <span class="nav-partner-unread" aria-label={t('partner.unread', { count: unread })}>
            {unread > 9 ? '9+' : unread}
          </span>
        ) : (
          <Icon name="pin" size={12} class="nav-partner-pin" />
        )}
      </button>
    </div>
  )
}

function SidebarNode({ self, current }: { self: SelfInfo | null; current: boolean }) {
  useLocaleRerender()
  if (!self) return null
  const name = self.node_name || self.hostname
  if (!name) return null
  // Green means connected, not "a daemon holds the identity lock": `panda
  // web` serves the node itself, so `node_running` alone left this dot grey
  // on a node that was online and heartbeating.
  const up = isSelfNodeUp(self)
  // The rail is 255px wide, so a long hostname ellipsises here. The title has
  // to carry both halves: naming only the connection state left the truncated
  // name unknowable on hover.
  return (
    <a
      href="#/profile"
      class="sidebar-node"
      aria-current={current ? 'page' : undefined}
      title={`${name} · ${t(up ? 'sidebar.node.up' : 'sidebar.node.down')}`}
    >
      <span class="sidebar-brand-mark">
        <PandaMark size={19} />
        <span class={`dot${up ? '' : ' off'}`} aria-hidden />
      </span>
      <span class="mono sidebar-node-name">{name}</span>
      <span class="ver mono" title={displayVersion(self.version, self.codename)}>
        {displayVersion(self.version)}
      </span>
    </a>
  )
}

/** Pending-approval count for the Queue nav badge — the approval centre's
 *  ambient signal. Rides the shared event bus: this used to open its own
 *  /api/events stream, which is exactly the one-connection-per-subscriber
 *  design hooks.ts replaced (and it doubled the app's steady-state SSE
 *  connections, against a server that caps them). */
function useReviewCount(): number {
  const [n, setN] = useState(0)
  const tick = useChangeSignal()
  useEffect(() => {
    let alive = true
    api
      .tasks({ state: 'review' })
      .then((ts) => alive && setN(ts.length))
      .catch(() => {})
    return () => {
      alive = false
    }
  }, [tick])
  return n
}



/** First-run screen: ask for the panel token, validate it against /api/tasks. */
function TokenGate(props: {
  error: string
  onConnected(): void
  onRejected(): void
  onUnreachable(): void
}) {
  const [token, setTokenInput] = useState('')
  const [busy, setBusy] = useState(false)
  const [copied, setCopied] = useState(false)

  async function copyCommand() {
    try {
      await navigator.clipboard.writeText('panda web')
      setCopied(true)
      setTimeout(() => setCopied(false), 1600)
    } catch {
      // Clipboard may be unavailable (insecure context); the command stays
      // visible for the reader to type.
    }
  }

  async function submit(e: Event) {
    e.preventDefault()
    const candidate = token.trim()
    if (!candidate || busy) return
    // A token carrying a Chinese character or a full-width space cannot go
    // into an Authorization header: fetch() throws a TypeError before the
    // request leaves the browser, and the catch below would report the panel
    // as unreachable. Treat it as a bad paste instead.
    if (!isHeaderSafeToken(candidate)) {
      props.onRejected()
      return
    }
    setBusy(true)
    try {
      // The candidate is validated against a cheap authenticated endpoint
      // BEFORE setToken persists it — a rejected or unreachable token must
      // never land in storage, or the next reload briefly boots "authed"
      // into a storm of 401s.
      const res = await fetch('/api/tasks', {
        headers: { Authorization: `Bearer ${candidate}` },
      })
      if (res.ok) {
        setToken(candidate)
        props.onConnected()
      } else if (res.status === 401 || res.status === 403) {
        props.onRejected()
      } else {
        // 5xx or an unexpected status: the panel answered but the token's
        // validity is undecided — call it unreachable, not invalid.
        props.onUnreachable()
      }
    } catch {
      // Network failure: same undecided state, and the fetch rejection is
      // handled here rather than escaping the submit handler.
      props.onUnreachable()
    } finally {
      setBusy(false)
    }
  }

  return (
    <div class="gate">
      <form class="gate-card" onSubmit={submit}>
        <PandaLockup width={260} />
        <h1 class="gate-title">{t('token.title')}</h1>
        <p class="gate-lede">{t('token.description')}</p>
        <div class="gate-command">
          <span class="gate-command-label">{t('token.commandLabel')}</span>
          <div class="gate-command-row">
            <code>panda web</code>
            <button type="button" class="btn small" onClick={copyCommand}>
              {t(copied ? 'token.copied' : 'common.copy')}
            </button>
          </div>
        </div>
        <p class="gate-or">{t('token.or')}</p>
        <label for="token">{t('token.label')}</label>
        <input
          id="token"
          class="input"
          type="password"
          value={token}
          onInput={(e) => setTokenInput((e.target as HTMLInputElement).value)}
          autocomplete="off"
        />
        {props.error && <p class="gate-error">{props.error}</p>}
        <button class="btn primary" type="submit" disabled={busy || !token.trim()}>
          {t('token.submit')}
        </button>
        <p class="gate-hint dim">{t('token.hint')}</p>
      </form>
    </div>
  )
}
