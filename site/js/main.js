// SPDX-License-Identifier: AGPL-3.0-or-later

// Site wiring: chrome (progress, nav state), the mobile index, scroll reveals,
// counters, the FAQ accordion, copy buttons, the install switcher, pointer
// tilt, and the section parallax. The 3D starfield lives in scene.js and owns
// its own lifecycle (canvas, WebGL fallback, resize).
//
// The page content works without this module; animation is optional.

import { initLangToggle, lang, onLangChange, ui } from './i18n.js'

const $ = (id) => document.getElementById(id)
const fine = matchMedia('(pointer: fine)').matches
const calm = matchMedia('(prefers-reduced-motion: reduce)').matches
const canObserve = typeof IntersectionObserver === 'function'

/* ── language ──────────────────────────────────────────────────────────── */
// i18n.js has already translated the document by the time this module runs
// (it applies on import); here we only wire the toggle and re-render the
// strings this file owns — the palette and its toasts.

initLangToggle()

/* ── scroll progress ───────────────────────────────────────────────────── */

const progress = $('scroll-progress')?.firstElementChild
function paintProgress() {
  if (!progress) return
  const max = document.documentElement.scrollHeight - innerHeight
  const pct = max > 0 ? Math.min(1, Math.max(0, scrollY / max)) : 0
  progress.style.width = (pct * 100).toFixed(2) + '%'
}

/* ── nav ───────────────────────────────────────────────────────────────── */

const nav = $('site-nav')
function paintNav() {
  nav?.classList.toggle('solid', scrollY > 40)
}

// rAF-throttled scroll work: one frame for progress, nav and parallax.
let scrollQueued = false
function onScroll() {
  if (scrollQueued) return
  scrollQueued = true
  requestAnimationFrame(() => {
    scrollQueued = false
    paintProgress()
    paintNav()
    paintParallax()
  })
}
addEventListener('scroll', onScroll, { passive: true })
paintProgress()
paintNav()

/* ── nav: current section ──────────────────────────────────────────────── */

// The nav is site-level now, so only its in-page entry (FAQ, written as
// index.html#faq to stay valid on the other pages) can follow the scroll spy.
const navLinks = [...document.querySelectorAll('.nav-links a')].filter((a) => {
  const href = a.getAttribute('href') || ''
  return href.startsWith('#') || href.startsWith('index.html#')
})
const linkFor = new Map(navLinks.map((a) => [a.getAttribute('href').split('#')[1], a]))

if (canObserve && navLinks.length) {
  // Observe every section, not just the ones the nav links to: the page runs
  // longer than the nav (capabilities, proof, scales have no entry), and
  // watching only the linked sections left the last one lit while the reader
  // was three sections past it.
  const sections = [...document.querySelectorAll('main section[id], main header[id]')]
  const spy = new IntersectionObserver((entries) => {
    for (const entry of entries) {
      if (!entry.isIntersecting) continue
      const link = linkFor.get(entry.target.id)
      for (const other of navLinks) other.classList.remove('on')
      link?.classList.add('on')
    }
  }, { rootMargin: '-45% 0px -50% 0px', threshold: 0 })

  for (const section of sections) spy.observe(section)
}

// A skip link or ⌘K jump only moves keyboard focus if its target can hold it.
// #why carries tabindex="-1" in the markup for the no-JS path; this covers the
// remaining destinations without putting them in the ordinary tab sequence.
for (const el of document.querySelectorAll('main section[id], main header[id]')) {
  if (!el.hasAttribute('tabindex')) el.setAttribute('tabindex', '-1')
}

/* ── mobile index ──────────────────────────────────────────────────────── */

const menuBtn = $('menu-toggle')
const menu = $('mobile-menu')

// The sheet is aria-modal, so the chrome behind it leaves the tab order too,
// nav included. The toggle itself stays reachable — it is the visible close
// control, and inert inherited from an ancestor cannot be undone by a child.
const menuInertHosts = [
  document.querySelector('.skip-link'),
  document.querySelector('main'),
  document.querySelector('.site-footer'),
  ...[...document.querySelectorAll('.site-nav a, .site-nav button')].filter((el) => el !== menuBtn),
].filter(Boolean)

function setMenu(open) {
  if (!menu || !menuBtn) return
  const wasOpen = !menu.hidden
  if (wasOpen === open) return
  menu.hidden = !open
  menuBtn.setAttribute('aria-expanded', String(open))
  document.body.style.overflow = open ? 'hidden' : ''
  // The menu is paper, the nav above it is transparent: without this the nav
  // keeps its white-on-dark colours and disappears into the sheet.
  document.body.classList.toggle('menu-open', open)
  // The sheet covers the page; keep Tab and screen readers on it. Browsers
  // without inert simply ignore the attribute. Skipping the no-op case also
  // keeps a palette-owned inert state intact when resize closes the menu.
  if (open) {
    for (const host of menuInertHosts) host.setAttribute('inert', '')
    menu.querySelector('a')?.focus({ preventScroll: true })
  } else {
    for (const host of menuInertHosts) host.removeAttribute('inert')
    if (menu.contains(document.activeElement)) menuBtn.focus({ preventScroll: true })
  }
}

menuBtn?.addEventListener('click', () => setMenu(menu.hidden))
menu?.querySelectorAll('a').forEach((a) => a.addEventListener('click', () => setMenu(false)))
// The brand sits above the sheet and still links to #top; a click should put
// the reader back on the page, not scroll behind an open menu.
document.querySelector('.site-nav .brand')?.addEventListener('click', () => setMenu(false))
addEventListener('keydown', (e) => { if (e.key === 'Escape') setMenu(false) })
matchMedia('(min-width: 901px)').addEventListener('change', (e) => { if (e.matches) setMenu(false) })

/* ── scroll reveals ────────────────────────────────────────────────────── */
// Animate on entry, without hiding anything while waiting for the observer.
if (canObserve && !calm) {
  const revealIO = new IntersectionObserver((entries) => {
    for (const entry of entries) {
      if (!entry.isIntersecting) continue
      entry.target.classList.add('in')
      revealIO.unobserve(entry.target)
    }
  }, { threshold: 0.12, rootMargin: '0px 0px -6% 0px' })

  const groups = '.wall-grid, .cap-grid, .flow-grid, .stat-grid, .track, .scales-grid, .faq-list'
  for (const group of document.querySelectorAll(groups)) {
    [...group.children].forEach((el, i) => {
      if (el.classList.contains('reveal')) el.style.animationDelay = Math.min(i * 70, 420) + 'ms'
    })
  }
  document.querySelectorAll('.reveal').forEach((el) => revealIO.observe(el))
}

/* ── counters ──────────────────────────────────────────────────────────── */
// The digits in the markup are the final values; the animation only replaces
// them once the block is in view, so a crawler or a no-JS reader sees 2,760.

function runCounter(el) {
  const to = Number(el.dataset.count)
  if (!Number.isFinite(to) || to === 0) return
  const prefix = el.dataset.prefix || ''
  const suffix = el.dataset.suffix || ''
  const dur = 1400
  const start = performance.now()

  const tick = (now) => {
    const p = Math.min(1, (now - start) / dur)
    // easeOutExpo: fast out of the gate, long settle.
    const eased = p === 1 ? 1 : 1 - Math.pow(2, -10 * p)
    el.textContent = prefix + Math.round(to * eased) + suffix
    if (p < 1) requestAnimationFrame(tick)
  }
  requestAnimationFrame(tick)
}

if (canObserve && !calm) {
  const counterIO = new IntersectionObserver((entries) => {
    for (const entry of entries) {
      if (!entry.isIntersecting) continue
      counterIO.unobserve(entry.target)
      runCounter(entry.target)
    }
  }, { threshold: 0.6 })
  document.querySelectorAll('[data-count]').forEach((el) => counterIO.observe(el))
}

/* ── FAQ accordion ─────────────────────────────────────────────────────── */
// <details> is the fallback: without JS the summary toggles natively. With JS
// the body animates to its measured height and only one item stays open.

const faqs = [...document.querySelectorAll('.faq')]

// transitionend is the happy path; the timer is the guard. Without it a
// reduced-motion user (0.01ms transitions, no reliable event) or an
// interrupted toggle would leave <details> stuck mid-state.
function onHeightSettled(body, done) {
  let fired = false
  const finish = () => {
    if (fired) return
    fired = true
    body.removeEventListener('transitionend', onEnd)
    done()
  }
  const onEnd = (e) => { if (e.propertyName === 'height') finish() }
  body.addEventListener('transitionend', onEnd)
  setTimeout(finish, 520)
}

function openFaq(item, instant) {
  const body = item.querySelector('.faq-body')
  if (!body) { item.open = true; return }
  item.open = true
  if (instant || calm) { body.style.height = ''; return }
  body.style.height = '0px'
  requestAnimationFrame(() => { body.style.height = body.scrollHeight + 'px' })
  onHeightSettled(body, () => { body.style.height = '' })
}

function closeFaq(item, instant) {
  const body = item.querySelector('.faq-body')
  if (!body) { item.open = false; return }
  if (instant || calm) { item.open = false; body.style.height = ''; return }
  body.style.height = body.scrollHeight + 'px'
  requestAnimationFrame(() => { body.style.height = '0px' })
  onHeightSettled(body, () => {
    item.open = false
    body.style.height = ''
  })
}

for (const item of faqs) {
  const summary = item.querySelector('summary')
  summary?.addEventListener('click', (e) => {
    e.preventDefault()
    if (item.open) {
      closeFaq(item)
      return
    }
    // Accordion: closing the others keeps the column scannable.
    for (const other of faqs) if (other !== item && other.open) closeFaq(other)
    openFaq(item)
  })
}

/* ── copy buttons ──────────────────────────────────────────────────────── */

async function writeClipboard(text) {
  try {
    await navigator.clipboard.writeText(text)
    return true
  } catch {
    // Insecure origins and older Safari have no async clipboard.
    const ta = document.createElement('textarea')
    ta.value = text
    ta.setAttribute('readonly', '')
    ta.style.cssText = 'position:fixed;top:-1000px;opacity:0'
    document.body.appendChild(ta)
    ta.select()
    const ok = document.execCommand('copy')
    ta.remove()
    return ok
  }
}

document.querySelectorAll('.copy-btn').forEach((btn) => {
  btn.addEventListener('click', async () => {
    const source = $(btn.dataset.copyTarget || '')
    if (!source) return
    if (!(await writeClipboard(source.textContent.trim()))) return
    btn.classList.add('copied')
    clearTimeout(btn._copiedTimer)
    btn._copiedTimer = setTimeout(() => btn.classList.remove('copied'), 1400)
  })
})

/* ── tablist keyboard contract ─────────────────────────────────────────── */
// Both tablists are short and horizontal. WAI-ARIA expects one tab stop for the
// group, arrow keys to move inside it, and Home/End at the ends. The markup
// carries the initial tabindex so the same holds before this module loads.
function markTabs(tabs, active) {
  for (const tab of tabs) {
    const on = tab === active
    tab.setAttribute('aria-selected', String(on))
    tab.setAttribute('tabindex', on ? '0' : '-1')
  }
}

function wireTabKeys(tabs, activate) {
  tabs.forEach((tab, i) => {
    tab.addEventListener('keydown', (e) => {
      let next = null
      if (e.key === 'ArrowRight' || e.key === 'ArrowDown') next = (i + 1) % tabs.length
      else if (e.key === 'ArrowLeft' || e.key === 'ArrowUp') next = (i - 1 + tabs.length) % tabs.length
      else if (e.key === 'Home') next = 0
      else if (e.key === 'End') next = tabs.length - 1
      if (next === null) return
      e.preventDefault()
      activate(tabs[next])
      tabs[next].focus()
    })
  })
}

/* ── install switcher ──────────────────────────────────────────────────── */
// Each tab carries its own command, so the markup stays the single source. All
// three share one command panel, whose label follows the active tab.

const installCmd = $('install-command')
const installPrompt = installCmd?.parentElement.querySelector('.prompt')
const installPanel = $('install-command-panel')
const installTabs = [...document.querySelectorAll('.install-tab')]

function setInstall(tab) {
  for (const other of installTabs) other.classList.toggle('active', other === tab)
  markTabs(installTabs, tab)
  if (installPanel && tab.id) installPanel.setAttribute('aria-labelledby', tab.id)
  if (!installCmd || !tab.dataset.cmd) return
  installCmd.textContent = tab.dataset.cmd
  if (installPrompt && tab.dataset.prompt) installPrompt.textContent = tab.dataset.prompt
}

for (const tab of installTabs) tab.addEventListener('click', () => setInstall(tab))
wireTabKeys(installTabs, setInstall)
if (installTabs.length) markTabs(installTabs, installTabs.find((t) => t.classList.contains('active')) || installTabs[0])

/* ── hero install: pick the command for this platform ──────────────────── */
// The install section has explicit tabs; the hero has one pill, so it picks
// the Windows PowerShell command on Windows and keeps the Unix one elsewhere.

const heroPill = $('hero-install')
const heroCmd = $('hero-command')
const heroPrompt = $('hero-prompt')
if (heroPill && heroCmd) {
  const isWindows = /win/i.test(navigator.platform || navigator.userAgent || '')
  const cmd = isWindows ? heroPill.dataset.cmdWin : heroPill.dataset.cmdUnix
  if (cmd) heroCmd.textContent = cmd
  if (heroPrompt && isWindows && heroPill.dataset.promptWin) heroPrompt.textContent = heroPill.dataset.promptWin
}

/* ── pointer tilt ──────────────────────────────────────────────────────── */
// A few degrees, only for fine pointers: enough that the diagrams feel like
// objects on the page, not enough to smear the type.

if (fine && !calm) {
  const tilts = [...document.querySelectorAll('.cap, .wall, .topo, .console-frame')]
  for (const el of tilts) {
    el.classList.add('tilt')
    const max = el.classList.contains('topo') ? 3.2 : el.classList.contains('console-frame') ? 1.8 : 2.2

    el.addEventListener('pointermove', (e) => {
      const r = el.getBoundingClientRect()
      const px = (e.clientX - r.left) / r.width
      const py = (e.clientY - r.top) / r.height
      el.classList.add('is-tilting')
      el.classList.remove('is-settling')
      el.style.setProperty('--rx', ((0.5 - py) * max * 2).toFixed(2) + 'deg')
      el.style.setProperty('--ry', ((px - 0.5) * max * 2).toFixed(2) + 'deg')
      el.style.setProperty('--mx', px * 100 + '%')
      el.style.setProperty('--my', py * 100 + '%')
    })
    el.addEventListener('pointerleave', () => {
      el.classList.remove('is-tilting')
      el.classList.add('is-settling')
      el.style.setProperty('--rx', '0deg')
      el.style.setProperty('--ry', '0deg')
      clearTimeout(el._settle)
      el._settle = setTimeout(() => el.classList.remove('is-settling'), 620)
    })
  }
}

/* ── section parallax ──────────────────────────────────────────────────── */

const scales = $('scales')
const scalesEarth = scales?.querySelector('.scales-earth')

function paintParallax() {
  if (!scalesEarth || !scales || calm) return
  const r = scales.getBoundingClientRect()
  if (r.bottom < -200 || r.top > innerHeight + 200) return
  const p = (innerHeight - r.top) / (innerHeight + r.height)
  const shift = (p - 0.5) * -110
  scalesEarth.style.transform =
    `translate3d(0, ${shift.toFixed(1)}px, 0) scale(${(1 + (p - 0.5) * 0.08).toFixed(3)})`
}

/* ── github ────────────────────────────────────────────────────────────── */

fetch('https://api.github.com/repos/Xustalis/OpenPanda')
  .then((r) => (r.ok ? r.json() : null))
  .then((repo) => {
    if (repo?.stargazers_count == null) return
    for (const id of ['gh-stars', 'gh-stars-hero']) {
      const badge = $(id)
      if (!badge) continue
      badge.textContent = `★ ${repo.stargazers_count}`
      badge.hidden = false
    }
  })
  .catch(() => { /* rate-limited or offline — the link still works */ })

/* ── optional backgrounds ──────────────────────────────────────────────── */
// Neither canvas should block navigation, language or the product tabs.
if (canObserve) {
  const canvas = $('orbit-canvas')
  if (canvas) {
    import('./scene.js')
      .then(({ initHero }) => initHero(canvas))
      .catch(() => document.body.classList.add('no-webgl'))
  }
  import('./dust.js')
    .then(({ initDust }) => initDust())
    .catch(() => { /* The section backdrops also work without dust. */ })
}

/* ── product views ─────────────────────────────────────────────────────── */
// One run, two witnesses: the console answers "what is happening", the terminal
// answers "how do I drive it". Panels toggle with [hidden] so the console keeps
// its DOM — and its tilt listeners — while the terminal is on screen.

const viewTabs = [...document.querySelectorAll('.view-tab')]
const viewPanels = [...document.querySelectorAll('.product-view [data-panel]')]

function setView(name) {
  const active = viewTabs.find((t) => t.dataset.view === name) || viewTabs[0]
  for (const tab of viewTabs) tab.classList.toggle('on', tab === active)
  markTabs(viewTabs, active)
  for (const panel of viewPanels) {
    const on = panel.dataset.panel === name
    panel.hidden = !on
    if (on && active.id) panel.setAttribute('aria-labelledby', active.id)
  }
}

for (const tab of viewTabs) tab.addEventListener('click', () => setView(tab.dataset.view))
wireTabKeys(viewTabs, (tab) => setView(tab.dataset.view))
if (viewTabs.length) markTabs(viewTabs, viewTabs.find((t) => t.classList.contains('on')) || viewTabs[0])

// The hero's demo link jumps to #product; select the terminal tab and start
// the recording so the visitor lands on the thing that was promised.
for (const link of document.querySelectorAll('[data-demo-play]')) {
  link.addEventListener('click', () => {
    setView('term')
    const video = document.querySelector('#view-term video')
    if (video) video.play().catch(() => { /* autoplay may be blocked; controls remain */ })
  })
}

/* ── toast ─────────────────────────────────────────────────────────────── */
// Only the palette needs it: a copy action otherwise gives no feedback at all.

let toastEl = null
let toastTimer = 0
function showToast(text) {
  if (!toastEl) {
    toastEl = document.createElement('div')
    toastEl.className = 'toast'
    toastEl.setAttribute('role', 'status')
    document.body.append(toastEl)
  }
  toastEl.textContent = text
  // Force a reflow so a second toast inside the same frame still animates.
  void toastEl.offsetWidth
  toastEl.classList.add('show')
  clearTimeout(toastTimer)
  toastTimer = setTimeout(() => toastEl.classList.remove('show'), 1700)
}

/* ── ⌘K palette ────────────────────────────────────────────────────────── */
// A literal table, not a scan of the DOM: it lets each section carry the words
// people actually type ("价格", "dtn", "star") instead of only its title.
//
// Labels and hints are bilingual and the filter runs over both languages at
// once, so "install" finds 安装 in Chinese and "许可" finds Licensing in
// English — the palette is one index for the whole page, not one per locale.

const REPO = 'https://github.com/Xustalis/OpenPanda'
const INSTALL_SH =
  'curl -fsSL https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.sh | sh'

const COMMANDS = [
  { kind: 'sec', label: { zh: '四堵墙', en: 'Four Walls' }, hint: { zh: '01 · 为什么需要多智能体', en: '01 · why multi-agent at all' }, kv: 'why four walls 痛点 问题 动机 motivation', go: '#why' },
  { kind: 'sec', label: { zh: '星状 → 图状', en: 'Star → Graph' }, hint: { zh: '02 · 组织方式', en: '02 · how the work is organised' }, kv: 'graph star 拓扑 架构 中心 topology architecture', go: '#graph' },
  { kind: 'sec', label: { zh: '产品', en: 'Product' }, hint: { zh: '03 · 一句话进，一张网出', en: '03 · one sentence in, a network out' }, kv: 'product console 控制台 终端 cli 演示 demo', go: '#product' },
  { kind: 'sec', label: { zh: '薄宪法', en: 'Thin Constitution' }, hint: { zh: '04 · 冻结关系，不冻结认知', en: '04 · freeze relations, not cognition' }, kv: 'constitution trust 信任 身份 授权 边界 identity authorisation boundary', go: '#constitution' },
  { kind: 'sec', label: { zh: '能力', en: 'Capabilities' }, hint: { zh: '05 · 每条边都有协议', en: '05 · every edge has a protocol' }, kv: 'capabilities 功能 dtn 审批 路由 记忆 approval routing memory', go: '#capabilities' },
  { kind: 'sec', label: { zh: '实证', en: 'Proof' }, hint: { zh: '06 · 三台真机，不是演示', en: '06 · three real machines, not a demo' }, kv: 'proof 测试 数据 真机 内存 tests memory benchmarks', go: '#proof' },
  { kind: 'sec', label: { zh: '三个尺度', en: 'Three Scales' }, hint: { zh: '07 · 桌面 / 集群 / 深空', en: '07 · desk / fleet / deep space' }, kv: 'scales space 深空 卫星 机器人 satellite robot', go: '#scales' },
  { kind: 'sec', label: { zh: '路线图', en: 'Roadmap' }, hint: { zh: '08 · 飞行计划', en: '08 · flight plan' }, kv: 'roadmap 版本 计划 release version', go: '#roadmap' },
  { kind: 'sec', label: { zh: '许可', en: 'Licensing' }, hint: { zh: '09 · 开源，但不假装免费', en: '09 · open source, not pretend-free' }, kv: 'license 价格 授权 商业 agpl 收费 purchase pricing commercial', go: '#license' },
  { kind: 'sec', label: { zh: '常见问题', en: 'FAQ' }, hint: { zh: '10 · 你可能想问的', en: '10 · things you might ask' }, kv: 'faq 问答 问题 gpu 平台 platform questions', go: '#faq' },
  { kind: 'sec', label: { zh: '安装', en: 'Install' }, hint: { zh: '11 · 四条命令入轨', en: '11 · four commands to orbit' }, kv: 'install 下载 download 开始 上手 setup', go: '#install' },
  { kind: 'act', label: { zh: '复制安装命令', en: 'Copy install command' }, hint: { zh: 'curl … install.sh | sh', en: 'curl … install.sh | sh' }, kv: 'copy 复制 curl shell unix', copy: INSTALL_SH },
  { kind: 'act', label: { zh: '复制 Homebrew 命令', en: 'Copy Homebrew command' }, hint: { zh: 'brew tap … && brew install', en: 'brew tap … && brew install' }, kv: 'brew homebrew copy 复制 macos', copy: 'brew tap Xustalis/openpanda && brew install openpanda' },
  { kind: 'link', label: { zh: 'GitHub 仓库', en: 'GitHub repository' }, hint: { zh: 'github.com/Xustalis/OpenPanda', en: 'github.com/Xustalis/OpenPanda' }, kv: 'github repo star 源码 收藏 source', url: REPO },
  { kind: 'link', label: { zh: '项目现状', en: 'Project status' }, hint: { zh: 'docs/status.md · 已知边界', en: 'docs/status.md · known boundaries' }, kv: 'status 边界 现状 未完成 boundaries unfinished', url: REPO + '/blob/main/docs/status.md' },
  { kind: 'link', label: { zh: '更新日志', en: 'Changelog' }, hint: { zh: 'CHANGELOG.md', en: 'CHANGELOG.md' }, kv: 'changelog 版本 更新 改动 changes', url: REPO + '/blob/main/CHANGELOG.md' },
  { kind: 'link', label: { zh: '版本发布', en: 'Releases' }, hint: { zh: 'releases · 安装包与校验值', en: 'releases · archives and checksums' }, kv: 'releases 下载 sha256 安装包 download', url: REPO + '/releases' },
  { kind: 'link', label: { zh: '安全策略', en: 'Security policy' }, hint: { zh: 'SECURITY.md', en: 'SECURITY.md' }, kv: 'security 漏洞 安全 报告 vulnerability report', url: REPO + '/blob/main/SECURITY.md' },
  { kind: 'link', label: { zh: '商业授权 / 合作', en: 'Commercial licence / partnership' }, hint: { zh: 'fing2024@outlook.com', en: 'fing2024@outlook.com' }, kv: 'contact 邮件 email 合作 投资 授权 partnership investment licence', url: 'mailto:fing2024@outlook.com?subject=OpenPanda' },
]

const palette = $('palette')
const palInput = $('palette-input')
const palList = $('palette-list')
const palCount = $('palette-count')
let palItems = []
let palActive = 0
let palReturn = null

// The palette's scrim sits above the whole page; keep the chrome behind it
// out of the tab order and the accessibility tree while it is open.
const chromeHosts = [document.querySelector('.skip-link'), document.querySelector('.site-nav'), document.querySelector('main'), document.querySelector('.site-footer')].filter(Boolean)
function setChromeInert(on) {
  for (const host of chromeHosts) {
    if (on) host.setAttribute('inert', '')
    else host.removeAttribute('inert')
  }
}

function filterCommands(query) {
  const needle = query.trim().toLowerCase()
  // Empty query: the eleven sections, in reading order. Everything else is one
  // keystroke away and listing it unfiltered would bury the structure.
  if (!needle) return COMMANDS.slice(0, 11)
  const hits = []
  for (const cmd of COMMANDS) {
    const hay = [cmd.label.zh, cmd.label.en, cmd.hint.zh, cmd.hint.en, cmd.kv]
      .join(' ')
      .toLowerCase()
    const at = hay.indexOf(needle)
    if (at !== -1) hits.push({ cmd, at })
  }
  // Prefix matches first, then everything else in table order.
  hits.sort((a, b) => a.at - b.at)
  return hits.slice(0, 9).map((h) => h.cmd)
}

function renderPalette(query) {
  if (!palList) return
  const copy = ui()
  const code = lang() === 'en' ? 'en' : 'zh'
  palItems = filterCommands(query)
  palActive = 0
  palList.replaceChildren()

  if (!palItems.length) {
    const empty = document.createElement('li')
    empty.className = 'palette-empty'
    empty.textContent = copy.empty
    palList.append(empty)
  } else {
    palItems.forEach((cmd, i) => {
      const row = document.createElement('li')
      row.className = 'palette-item' + (i === 0 ? ' on' : '')
      row.id = 'pal-' + i
      row.dataset.index = String(i)
      row.setAttribute('role', 'option')
      row.setAttribute('aria-selected', String(i === 0))

      const kind = document.createElement('span')
      kind.className = 'pi-kind'
      kind.textContent = copy.kinds[cmd.kind]
      const label = document.createElement('span')
      label.className = 'pi-label'
      label.textContent = cmd.label[code]
      const hint = document.createElement('span')
      hint.className = 'pi-hint'
      hint.textContent = cmd.hint[code]

      row.append(kind, label, hint)
      palList.append(row)
    })
  }

  if (palCount) palCount.textContent = palItems.length ? copy.count(palItems.length) : ''
  if (palInput) palInput.setAttribute('aria-activedescendant', palItems.length ? 'pal-0' : '')
}

function paintActive(next) {
  const rows = palList ? [...palList.querySelectorAll('.palette-item')] : []
  if (!rows.length) return
  palActive = (next + rows.length) % rows.length
  rows.forEach((row, i) => {
    const on = i === palActive
    row.classList.toggle('on', on)
    row.setAttribute('aria-selected', String(on))
  })
  rows[palActive].scrollIntoView({ block: 'nearest' })
  palInput?.setAttribute('aria-activedescendant', rows[palActive].id)
}

function openPalette() {
  if (!palette) return
  // Two overlays at once would fight over the scroll lock and the Escape key.
  setMenu(false)
  palReturn = document.activeElement
  palette.hidden = false
  document.body.classList.add('palette-open')
  setChromeInert(true)
  if (palInput) palInput.value = ''
  renderPalette('')
  requestAnimationFrame(() => palInput?.focus())
}

function closePalette(restoreFocus = true) {
  if (!palette || palette.hidden) return
  palette.hidden = true
  document.body.classList.remove('palette-open')
  setChromeInert(false)
  if (restoreFocus && palReturn instanceof HTMLElement) palReturn.focus()
  palReturn = null
}

async function runCommand(cmd) {
  if (!cmd) return
  closePalette(false)

  if (cmd.go) {
    const target = document.querySelector(cmd.go)
    if (target) {
      target.scrollIntoView({ behavior: calm ? 'auto' : 'smooth', block: 'start' })
      // Every jump destination carries tabindex="-1", so this moves the
      // reading position for screen readers rather than only the viewport.
      target.focus({ preventScroll: true })
    }
    try { history.replaceState(null, '', cmd.go) } catch { /* file:// */ }
    return
  }
  if (cmd.url) {
    // mailto: belongs to the same tab; window.open on it lands on a blank tab
    // in several browsers.
    if (/^mailto:/i.test(cmd.url)) location.href = cmd.url
    else window.open(cmd.url, '_blank', 'noopener')
    return
  }
  if (cmd.copy) {
    const ok = await writeClipboard(cmd.copy)
    showToast(ok ? ui().copied : ui().copyFail)
  }
}

palInput?.addEventListener('input', () => renderPalette(palInput.value))
palInput?.addEventListener('keydown', (e) => {
  if (e.key === 'ArrowDown') { e.preventDefault(); paintActive(palActive + 1) }
  else if (e.key === 'ArrowUp') { e.preventDefault(); paintActive(palActive - 1) }
  else if (e.key === 'Enter') { e.preventDefault(); runCommand(palItems[palActive]) }
})
// The input is the dialog's only focusable control; Tab must not walk into the
// page behind the overlay.
palette?.addEventListener('keydown', (e) => {
  if (e.key === 'Tab' && !palette.hidden) e.preventDefault()
})

palList?.addEventListener('click', (e) => {
  const row = e.target.closest('.palette-item')
  if (row) runCommand(palItems[Number(row.dataset.index)])
})
palList?.addEventListener('pointerover', (e) => {
  const row = e.target.closest('.palette-item')
  if (!row) return
  const i = Number(row.dataset.index)
  if (i !== palActive) paintActive(i)
})
palette?.querySelector('[data-palette-close]')?.addEventListener('click', () => closePalette())
$('nav-k')?.addEventListener('click', openPalette)

// The palette is rendered from the table above, so it does not follow the DOM
// translation — repaint it in place when the language changes underneath it.
onLangChange(() => {
  if (palette && !palette.hidden) renderPalette(palInput?.value ?? '')
})

addEventListener('keydown', (e) => {
  if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
    e.preventDefault()
    palette?.hidden ? openPalette() : closePalette()
    return
  }
  if (e.key === 'Escape' && palette && !palette.hidden) {
    e.preventDefault()
    closePalette()
    return
  }
  // "/" is the other convention. Never steal it from a field the user is in.
  if (e.key !== '/' || !palette?.hidden) return
  const el = e.target
  const typing =
    el instanceof HTMLElement &&
    (/^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName) || el.isContentEditable)
  if (typing || e.metaKey || e.ctrlKey || e.altKey) return
  e.preventDefault()
  openPalette()
})

/* ── 02 · interactive star vs OpenPanda mesh simulation ────────────────── */
const simStage = $('graph-sim-stage')
const simCanvas = $('graph-sim-canvas')
const btnSimFault = $('btn-sim-fault')
const statusLeft = $('sim-status-left')
const statusRight = $('sim-status-right')

if (simCanvas) {
  let simFault = false
  let simVisible = false
  let simRaf = 0

  const simCopy = () => (lang() === 'en' ? {
    btnNormal: 'Simulate Cloud Outage',
    btnFault: 'Restore Cloud Online',
    leftNormal: 'Centralised star: single cloud hub — when it drops, the whole fleet stalls',
    leftFault: 'Cloud hub offline → all 6 devices unreachable, even inside the LAN',
    rightNormal: 'OpenPanda: direct LAN peers + cloud relay across sites (DTN buffer on outage)',
    rightFault: 'Cloud relay offline → LAN peers stay autonomous, cross-site queued in DTN',
    starHead: 'Centralised Star Hub',
    meshHead: 'OpenPanda P2P Mesh',
    hubOn: 'HUB',
    hubOff: 'OFF',
    lost: 'Lost',
    lanA: 'LAN A · Direct P2P',
    lanB: 'LAN B · Remote LAN',
    dtn: 'DTN Outbox Queue',
    workers: ['MacBook', 'Linux', 'GPU Box', 'Cloud VM', 'Windows', 'Edge SBC'],
    nodes: ['MacBook · Origin', 'Linux Peer', 'Windows', 'Cloud Relay · Blind', 'GPU Box', 'Edge SBC'],
    relayOff: 'Relay offline · queued',
    leg1Normal: '→ Green: direct LAN peers / cross-site via blind relay',
    leg2Normal: '→ Gold: E2E encrypted return · independent verification',
    leg1Fault: '⇢ Dashed: cross-site tasks buffered in DTN until reconnect',
    leg2Fault: '→ Green/Gold: LAN A & B stay autonomous locally',
  } : {
    btnNormal: '模拟节点断开',
    btnFault: '恢复节点在线',
    leftNormal: '传统星状：单点云中心，离线则全网停摆',
    leftFault: '云端中心离线 → 6 台全部失联，内网也停摆',
    rightNormal: 'OpenPanda：同网直连 + 跨网经云中继（断线 DTN 暂存）',
    rightFault: '云中继离线 → 内网自治照常跑，跨网 DTN 暂存',
    starHead: '中心化星状架构',
    meshHead: 'OpenPanda 跨机协同网',
    hubOn: '中心',
    hubOff: '离线',
    lost: '失联',
    lanA: '局域网 A · 内网直连',
    lanB: '局域网 B · 异地内网',
    dtn: 'DTN 暂存队列',
    workers: ['MacBook', 'Linux', 'GPU 主机', '云服务器', 'Windows', '开发板'],
    nodes: ['MacBook·发起', 'Linux 共享机', 'Windows', '云中继·盲转发', 'GPU 工作站', '边缘开发板'],
    relayOff: '云中继离线·待重放',
    leg1Normal: '→ 绿色：同网直连 / 跨网经云中继转发',
    leg2Normal: '→ 金色：端到端加密回传 · 独立复核签收',
    leg1Fault: '⇢ 虚线：发往云端任务进 DTN 暂存，恢复重放',
    leg2Fault: '→ 绿/金：局域网 A/B 内网自治照常派发签收',
  })

  function fitSimCanvas() {
    const dpr = Math.min(window.devicePixelRatio || 1, 2)
    const w = Math.max(320, Math.round(simCanvas.clientWidth || 960))
    const h = Math.max(240, Math.round(simCanvas.clientHeight || 420))
    if (simCanvas.width !== Math.round(w * dpr) || simCanvas.height !== Math.round(h * dpr)) {
      simCanvas.width = Math.round(w * dpr)
      simCanvas.height = Math.round(h * dpr)
    }
    const ctx = simCanvas.getContext('2d')
    if (!ctx) return null
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0)
    return { ctx, w, h }
  }

  function quadPt(p1, cp, p2, t) {
    const inv = 1 - t
    return {
      x: inv * inv * p1.x + 2 * inv * t * cp.x + t * t * p2.x,
      y: inv * inv * p1.y + 2 * inv * t * cp.y + t * t * p2.y,
    }
  }

  function drawPill(ctx, text, x, y, color, bg = 'rgba(255,254,251,0.95)', fontSize = 12.5) {
    ctx.font = `500 ${fontSize}px "Inter", "PingFang SC", system-ui, sans-serif`
    const m = ctx.measureText(text)
    const padX = 6
    const pillH = fontSize + 6
    ctx.fillStyle = bg
    ctx.beginPath()
    ctx.roundRect(x - m.width / 2 - padX, y - pillH * 0.62, m.width + padX * 2, pillH, 4)
    ctx.fill()
    ctx.fillStyle = color
    ctx.textAlign = 'center'
    ctx.fillText(text, x, y + 2)
  }

  function syncSimChrome() {
    const c = simCopy()
    simStage?.classList.toggle('is-fault-mode', simFault)
    if (btnSimFault) {
      btnSimFault.classList.toggle('is-fault', simFault)
      btnSimFault.setAttribute('aria-pressed', String(simFault))
      btnSimFault.textContent = simFault ? c.btnFault : c.btnNormal
    }
    if (statusLeft) {
      statusLeft.textContent = simFault ? c.leftFault : c.leftNormal
      statusLeft.classList.toggle('is-danger', simFault)
    }
    if (statusRight) {
      statusRight.textContent = simFault ? c.rightFault : c.rightNormal
    }
  }

  function drawUnifiedSim(t) {
    const info = fitSimCanvas()
    if (!info) return
    const { ctx, w, h } = info
    const c = simCopy()
    const compact = w < 720
    const labelSize = compact ? 10.5 : 12.5
    ctx.clearRect(0, 0, w, h)

    // Subtle precision dot grid
    ctx.fillStyle = 'rgba(42, 34, 22, 0.065)'
    for (let gx = 20; gx < w; gx += 24) {
      for (let gy = 20; gy < h; gy += 24) {
        ctx.fillRect(gx, gy, 1.2, 1.2)
      }
    }

    const mid = w * 0.45
    ctx.beginPath()
    ctx.moveTo(mid, 18)
    ctx.lineTo(mid, h - 18)
    ctx.strokeStyle = 'rgba(42, 34, 22, 0.13)'
    ctx.lineWidth = 1
    ctx.stroke()

    ctx.font = `600 ${compact ? 12 : 14}px "Inter", "PingFang SC", system-ui, sans-serif`
    ctx.textAlign = 'left'
    ctx.fillStyle = '#787165'
    ctx.fillText(c.starHead, 20, 30)
    ctx.fillStyle = '#0d6c4e'
    ctx.fillText(c.meshHead, mid + 20, 30)

    // Left panel: Centralised Star
    const scx = mid * 0.5
    const scy = h * 0.53
    const sWorkers = [
      { x: mid * 0.22, y: h * 0.25, lbl: c.workers[0] },
      { x: mid * 0.78, y: h * 0.25, lbl: c.workers[1] },
      { x: mid * 0.14, y: h * 0.53, lbl: c.workers[2] },
      { x: mid * 0.86, y: h * 0.53, lbl: c.workers[3] },
      { x: mid * 0.22, y: h * 0.81, lbl: c.workers[4] },
      { x: mid * 0.78, y: h * 0.81, lbl: c.workers[5] },
    ]

    sWorkers.forEach((wk, i) => {
      ctx.beginPath()
      ctx.moveTo(scx, scy)
      ctx.lineTo(wk.x, wk.y)
      ctx.lineWidth = 1.5
      if (simFault) {
        ctx.setLineDash([5, 5])
        ctx.strokeStyle = 'rgba(180, 59, 59, 0.42)'
      } else {
        ctx.setLineDash([])
        ctx.strokeStyle = 'rgba(42, 34, 22, 0.20)'
      }
      ctx.stroke()
      ctx.setLineDash([])

      if (!simFault && !calm) {
        const prog = ((t * 0.00036) + i * 0.17) % 1
        const px = scx + (wk.x - scx) * prog
        const py = scy + (wk.y - scy) * prog
        ctx.beginPath()
        ctx.arc(px, py, 3, 0, Math.PI * 2)
        ctx.fillStyle = '#443f37'
        ctx.fill()
      }
    })

    const wR = compact ? 10 : 12.5
    sWorkers.forEach((wk, i) => {
      ctx.beginPath()
      ctx.arc(wk.x, wk.y, wR, 0, Math.PI * 2)
      ctx.fillStyle = simFault ? '#ede7da' : '#fffefb'
      ctx.fill()
      ctx.strokeStyle = simFault ? 'rgba(180, 59, 59, 0.45)' : 'rgba(42, 34, 22, 0.30)'
      ctx.lineWidth = 1.5
      ctx.stroke()

      const lblY = (i === 0 || i === 1) ? wk.y - (wR + 10) : wk.y + (wR + 15)
      drawPill(ctx, wk.lbl, wk.x, lblY, simFault ? '#938c80' : '#443f37', 'rgba(255,254,251,0.95)', labelSize)
      if (simFault) {
        const errY = (i === 0 || i === 1) ? wk.y + (wR + 13) : wk.y - (wR + 9)
        drawPill(ctx, c.lost, wk.x, errY, '#b43b3b', 'rgba(251,234,234,0.95)', labelSize)
      }
    })

    const hubR = compact ? 19 : 22
    ctx.beginPath()
    ctx.arc(scx, scy, hubR + 7, 0, Math.PI * 2)
    ctx.strokeStyle = simFault ? 'rgba(180, 59, 59, 0.26)' : 'rgba(23, 21, 18, 0.14)'
    ctx.lineWidth = 1
    ctx.stroke()

    ctx.beginPath()
    ctx.arc(scx, scy, hubR, 0, Math.PI * 2)
    ctx.fillStyle = simFault ? '#fbeaea' : '#171512'
    ctx.fill()
    ctx.strokeStyle = simFault ? '#b43b3b' : '#171512'
    ctx.lineWidth = 2
    ctx.stroke()
    ctx.font = `600 ${compact ? 11 : 12.5}px "Inter", "PingFang SC", system-ui, sans-serif`
    ctx.textAlign = 'center'
    ctx.fillStyle = simFault ? '#b43b3b' : '#faf7f0'
    ctx.fillText(simFault ? c.hubOff : c.hubOn, scx, scy + 4)

    // Right panel: OpenPanda P2P Mesh (LAN A + Cloud Relay + LAN B)
    const rw = w - mid
    const lanAX = mid + rw * 0.05, lanAY = h * 0.13, lanAW = rw * 0.38, lanAH = h * 0.75
    const lanBX = mid + rw * 0.67, lanBY = h * 0.13, lanBW = rw * 0.28, lanBH = h * 0.75

    function drawLanZone(x, y, zw, zh, title) {
      ctx.save()
      ctx.fillStyle = 'rgba(13, 108, 78, 0.032)'
      ctx.strokeStyle = 'rgba(13, 108, 78, 0.26)'
      ctx.lineWidth = 1.2
      ctx.setLineDash([5, 5])
      ctx.beginPath()
      ctx.roundRect(x, y, zw, zh, 10)
      ctx.fill()
      ctx.stroke()
      ctx.setLineDash([])
      ctx.font = `600 ${compact ? 9.5 : 11}px "Inter", "PingFang SC", system-ui, sans-serif`
      ctx.fillStyle = '#0d6c4e'
      ctx.textAlign = 'left'
      ctx.fillText(title, x + 9, y + 16)
      ctx.restore()
    }

    drawLanZone(lanAX, lanAY, lanAW, lanAH, c.lanA)
    drawLanZone(lanBX, lanBY, lanBW, lanBH, c.lanB)

    const mNodes = [
      { x: mid + rw * 0.15, y: h * 0.52, lbl: c.nodes[0], code: 'N1', role: 'origin' },
      { x: mid + rw * 0.34, y: h * 0.29, lbl: c.nodes[1], code: 'N2', role: 'lanA' },
      { x: mid + rw * 0.34, y: h * 0.74, lbl: c.nodes[2], code: 'N3', role: 'lanA' },
      { x: mid + rw * 0.55, y: h * 0.52, lbl: c.nodes[3], code: 'RLY', role: 'relay' },
      { x: mid + rw * 0.81, y: h * 0.31, lbl: c.nodes[4], code: 'N4', role: 'lanB' },
      { x: mid + rw * 0.81, y: h * 0.72, lbl: c.nodes[5], code: 'N5', role: 'lanB' },
    ]

    const meshUnderlay = [
      [0, 1], [0, 2], [1, 2],
      [4, 5],
      [0, 3], [1, 3], [2, 3],
      [3, 4], [3, 5],
    ]
    meshUnderlay.forEach(([a, b]) => {
      const p1 = mNodes[a], p2 = mNodes[b]
      ctx.beginPath()
      ctx.moveTo(p1.x, p1.y)
      ctx.lineTo(p2.x, p2.y)
      ctx.setLineDash([2, 5])
      ctx.strokeStyle = 'rgba(42, 34, 22, 0.11)'
      ctx.lineWidth = 1
      ctx.stroke()
      ctx.setLineDash([])
    })

    const nodeR = compact ? 13 : 16
    function drawDirectedEdge(aIdx, bIdx, opts) {
      const p1 = mNodes[aIdx], p2 = mNodes[bIdx]
      const dx = p2.x - p1.x, dy = p2.y - p1.y
      const dist = Math.hypot(dx, dy) || 1
      const ux = dx / dist, uy = dy / dist
      const nx = -uy, ny = ux
      const padStart = nodeR + 6, padEnd = nodeR + 8
      const curve = opts.curve || 0

      const sx = p1.x + ux * padStart + nx * (curve * 0.16)
      const sy = p1.y + uy * padStart + ny * (curve * 0.16)
      const ex = p2.x - ux * padEnd + nx * (curve * 0.16)
      const ey = p2.y - uy * padEnd + ny * (curve * 0.16)
      const cx = (sx + ex) * 0.5 + nx * curve
      const cy = (sy + ey) * 0.5 + ny * curve

      ctx.beginPath()
      ctx.moveTo(sx, sy)
      ctx.quadraticCurveTo(cx, cy, ex, ey)
      ctx.strokeStyle = opts.color
      ctx.lineWidth = opts.width || 2
      if (opts.dash) ctx.setLineDash(opts.dash)
      else ctx.setLineDash([])
      ctx.stroke()
      ctx.setLineDash([])

      const ang = Math.atan2(ey - cy, ex - cx)
      const headLen = opts.headLen || 8
      ctx.beginPath()
      ctx.moveTo(ex, ey)
      ctx.lineTo(ex - headLen * Math.cos(ang - 0.42), ey - headLen * Math.sin(ang - 0.42))
      ctx.lineTo(ex - headLen * Math.cos(ang + 0.42), ey - headLen * Math.sin(ang + 0.42))
      ctx.closePath()
      ctx.fillStyle = opts.arrowColor || opts.color
      ctx.fill()

      if (opts.animate && !calm) {
        const speed = opts.speed || 0.00040
        const prog = ((t * speed) + (opts.phase || 0)) % 1
        const pt = quadPt({ x: sx, y: sy }, { x: cx, y: cy }, { x: ex, y: ey }, prog)
        ctx.beginPath()
        ctx.arc(pt.x, pt.y, 6, 0, Math.PI * 2)
        ctx.fillStyle = opts.glowColor || 'rgba(13, 108, 78, 0.18)'
        ctx.fill()
        ctx.beginPath()
        ctx.arc(pt.x, pt.y, 3, 0, Math.PI * 2)
        ctx.fillStyle = opts.dotColor || '#0d6c4e'
        ctx.fill()
      }
    }

    if (!simFault) {
      drawDirectedEdge(0, 1, { color: 'rgba(13, 108, 78, 0.58)', arrowColor: '#0d6c4e', width: 2.0, animate: true, phase: 0.00 })
      drawDirectedEdge(0, 2, { color: 'rgba(13, 108, 78, 0.58)', arrowColor: '#0d6c4e', width: 2.0, animate: true, phase: 0.22 })
      drawDirectedEdge(0, 3, { color: 'rgba(13, 108, 78, 0.68)', arrowColor: '#0d6c4e', width: 2.1, curve: -12, animate: true, phase: 0.10 })
      drawDirectedEdge(3, 4, { color: 'rgba(13, 108, 78, 0.68)', arrowColor: '#0d6c4e', width: 2.1, animate: true, phase: 0.45 })
      drawDirectedEdge(4, 5, { color: 'rgba(13, 108, 78, 0.58)', arrowColor: '#0d6c4e', width: 2.0, animate: true, phase: 0.72 })
      drawDirectedEdge(5, 3, {
        color: 'rgba(180, 134, 68, 0.78)', arrowColor: '#b48644', dotColor: '#b48644',
        glowColor: 'rgba(180, 134, 68, 0.22)', width: 2.0, curve: 12, animate: true, phase: 0.25,
      })
      drawDirectedEdge(3, 0, {
        color: 'rgba(180, 134, 68, 0.78)', arrowColor: '#b48644', dotColor: '#b48644',
        glowColor: 'rgba(180, 134, 68, 0.22)', width: 2.0, curve: 14, animate: true, phase: 0.65,
      })
    } else {
      drawDirectedEdge(0, 1, { color: 'rgba(13, 108, 78, 0.84)', arrowColor: '#0d6c4e', width: 2.2, animate: true, speed: 0.00048, phase: 0.00 })
      drawDirectedEdge(1, 2, { color: 'rgba(13, 108, 78, 0.80)', arrowColor: '#0d6c4e', width: 2.1, animate: true, speed: 0.00048, phase: 0.35 })
      drawDirectedEdge(2, 0, {
        color: 'rgba(180, 134, 68, 0.82)', arrowColor: '#b48644', dotColor: '#b48644',
        glowColor: 'rgba(180, 134, 68, 0.24)', width: 2.1, animate: true, speed: 0.00044, phase: 0.68,
      })
      drawDirectedEdge(4, 5, { color: 'rgba(13, 108, 78, 0.82)', arrowColor: '#0d6c4e', width: 2.1, curve: -10, animate: true, speed: 0.00048, phase: 0.15 })
      drawDirectedEdge(5, 4, {
        color: 'rgba(180, 134, 68, 0.80)', arrowColor: '#b48644', dotColor: '#b48644',
        glowColor: 'rgba(180, 134, 68, 0.24)', width: 2.0, curve: -10, animate: true, speed: 0.00044, phase: 0.65,
      })
      drawDirectedEdge(0, 3, { color: 'rgba(188, 91, 56, 0.84)', arrowColor: '#bc5b38', width: 2.0, dash: [6, 5], curve: -10, animate: false })
      drawDirectedEdge(3, 4, { color: 'rgba(188, 91, 56, 0.36)', arrowColor: 'rgba(188, 91, 56, 0.48)', width: 1.4, dash: [4, 6], animate: false })
      drawDirectedEdge(5, 3, { color: 'rgba(188, 91, 56, 0.80)', arrowColor: '#bc5b38', width: 1.9, dash: [6, 5], curve: 10, animate: false })
      drawPill(ctx, c.dtn, (mNodes[0].x + mNodes[3].x) * 0.5 + 14, mNodes[0].y - 16, '#bc5b38', 'rgba(253,242,236,0.97)', labelSize)
    }

    mNodes.forEach((n, idx) => {
      const off = simFault && idx === 3
      const isRelay = n.role === 'relay'
      const isOrigin = n.role === 'origin'
      const r = isRelay ? nodeR + 1.5 : nodeR

      ctx.beginPath()
      ctx.arc(n.x, n.y, r + 4.5, 0, Math.PI * 2)
      ctx.strokeStyle = off
        ? 'rgba(188, 91, 56, 0.32)'
        : (isRelay ? 'rgba(180, 134, 68, 0.36)' : 'rgba(13, 108, 78, 0.16)')
      ctx.lineWidth = isRelay ? 1.4 : 1
      if (isRelay) ctx.setLineDash([3, 3])
      ctx.stroke()
      ctx.setLineDash([])

      ctx.beginPath()
      ctx.arc(n.x, n.y, r, 0, Math.PI * 2)
      ctx.fillStyle = off ? '#fdf2ec' : (isOrigin ? '#0d6c4e' : (isRelay ? '#131f33' : '#fffefb'))
      ctx.fill()
      ctx.strokeStyle = off ? '#bc5b38' : (isRelay ? '#b48644' : '#0d6c4e')
      ctx.lineWidth = 2
      ctx.stroke()

      ctx.font = `600 ${compact ? 9.5 : 11}px "IBM Plex Mono", ui-monospace, monospace`
      ctx.textAlign = 'center'
      ctx.fillStyle = off ? '#bc5b38' : (isOrigin ? '#ffffff' : (isRelay ? '#e7cca0' : '#0d6c4e'))
      ctx.fillText(off ? c.hubOff : n.code, n.x, n.y + 3.5)

      const isTop = (idx === 1 || idx === 4)
      const ly = isTop ? n.y - (r + 12) : n.y + (r + 15)
      drawPill(ctx, off ? c.relayOff : n.lbl, n.x, ly, off ? '#bc5b38' : (isRelay ? '#8c6326' : '#171512'), 'rgba(255,254,251,0.95)', labelSize)
    })

    if (!compact) {
      ctx.font = '500 11px "Inter", "PingFang SC", system-ui, sans-serif'
      ctx.textAlign = 'right'
      ctx.fillStyle = simFault ? '#bc5b38' : '#0d6c4e'
      ctx.fillText(simFault ? c.leg1Fault : c.leg1Normal, w - 14, h - 22)
      ctx.fillStyle = '#0d6c4e'
      ctx.fillText(simFault ? c.leg2Fault : c.leg2Normal, w - 14, h - 7)
      ctx.textAlign = 'left'
    }
  }

  function simLoop(now) {
    if (!simVisible || calm) { simRaf = 0; return }
    drawUnifiedSim(now)
    simRaf = requestAnimationFrame(simLoop)
  }

  function toggleSimFault() {
    simFault = !simFault
    syncSimChrome()
    drawUnifiedSim(performance.now())
  }

  btnSimFault?.addEventListener('click', toggleSimFault)
  simCanvas.addEventListener('click', toggleSimFault)
  addEventListener('resize', () => drawUnifiedSim(performance.now()), { passive: true })

  onLangChange(() => {
    syncSimChrome()
    drawUnifiedSim(performance.now())
  })

  if (canObserve) {
    const simObs = new IntersectionObserver((entries) => {
      simVisible = entries.some((e) => e.isIntersecting)
      if (simVisible) {
        drawUnifiedSim(performance.now())
        if (!calm && !simRaf) simRaf = requestAnimationFrame(simLoop)
      } else if (simRaf) {
        cancelAnimationFrame(simRaf)
        simRaf = 0
      }
    }, { threshold: 0.05 })
    simObs.observe(simCanvas)
  } else {
    simVisible = true
    drawUnifiedSim(performance.now())
    if (!calm) simRaf = requestAnimationFrame(simLoop)
  }
  syncSimChrome()
}
