// SPDX-License-Identifier: AGPL-3.0-or-later
import assert from 'node:assert/strict'
import { afterEach, beforeEach, test } from 'node:test'
import { navigate, navigateView, parseHash, visibleNavViews } from './nav.ts'
import { setTeamFeatureEnabled } from './features.ts'

let previousStorage: PropertyDescriptor | undefined
let previousLocation: PropertyDescriptor | undefined
beforeEach(() => {
  previousStorage = Object.getOwnPropertyDescriptor(globalThis, 'localStorage')
  previousLocation = Object.getOwnPropertyDescriptor(globalThis, 'location')
  const values = new Map<string, string>()
  Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: {
    getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => values.set(key, value),
  } })
  Object.defineProperty(globalThis, 'location', { configurable: true, value: { hash: '' } })
})
afterEach(() => {
  setTeamFeatureEnabled(false)
  if (previousStorage) Object.defineProperty(globalThis, 'localStorage', previousStorage)
  else Reflect.deleteProperty(globalThis, 'localStorage')
  if (previousLocation) Object.defineProperty(globalThis, 'location', previousLocation)
  else Reflect.deleteProperty(globalThis, 'location')
})

test('disabled collaboration bookmarks open its settings while execution tasks stay available', () => {
  for (const hash of [
    '#/team', '#/team?tab=mine', '#/team?tab=review', '#/work', '#/work/tasks',
    '#/work/tasks/instance%2Fworkspace%2Fspace%2Ftask?connection=account', '#/todo', '#/todos',
  ]) {
    location.hash = hash
    assert.deepEqual(parseHash(), { view: 'settings', tab: 'team' }, hash)
  }
  location.hash = '#/task/kernel-id'
  assert.deepEqual(parseHash(), { view: 'detail', id: 'kernel-id' })
  location.hash = '#/control'
  assert.equal(parseHash().view, 'control')
})

test('navigation and routes immediately follow both directions of the opt-in', () => {
  assert.equal(visibleNavViews().some(([view]) => view === 'team'), false)
  assert.equal(visibleNavViews().some(([view]) => view === 'settings'), true)
  setTeamFeatureEnabled(true)
  assert.equal(visibleNavViews().some(([view]) => view === 'team'), true)
  location.hash = '#/team?tab=review'
  assert.deepEqual(parseHash(), { view: 'team', tab: 'review' })
  setTeamFeatureEnabled(false)
  assert.equal(visibleNavViews().some(([view]) => view === 'team'), false)
  assert.deepEqual(parseHash(), { view: 'settings', tab: 'team' })
})

test('no palette destination silently falls back to the thread list', () => {
  // ⌘K and the rail jump by bare view name, and navigate() writes the view's hash.
  // A destination parseHash cannot read therefore lands on the thread list
  // instead of failing loudly — which is how 承诺账本 shipped reachable only as
  // a 设置 tab. Every destination must survive the round trip; a redirect to
  // another real view (autonomy → 设置) is fine, a fall-through is not.
  for (const [view] of visibleNavViews()) {
    navigateView(view)
    const parsed = parseHash()
    if (view === 'sessions') {
      assert.equal(parsed.view, 'sessions', view)
      continue
    }
    assert.notEqual(parsed.view, 'sessions', view + ' fell through to the thread list')
  }
  location.hash = '#/commitments'
  assert.deepEqual(parseHash(), { view: 'inbox', tab: 'commitments' })
  location.hash = '#/settings?tab=commitments'
  assert.deepEqual(parseHash(), { view: 'inbox', tab: 'commitments' })
  location.hash = '#/inbox'
  assert.deepEqual(parseHash(), { view: 'inbox', tab: 'cards' })
  location.hash = '#/inbox?tab=exploration'
  assert.deepEqual(parseHash(), { view: 'inbox', tab: 'exploration' })
  location.hash = '#/inbox?tab=commitments'
  assert.deepEqual(parseHash(), { view: 'inbox', tab: 'commitments' })
})

test('business details retain full account-scoped keys and execution bookmarks', () => {
  setTeamFeatureEnabled(true)
  navigate({ view: 'work', key: 'instance/workspace/space/task', connection: 'device-account' })
  assert.deepEqual(parseHash(), { view: 'work', key: 'instance/workspace/space/task', connection: 'device-account' })
  for (const hash of ['#/todo', '#/todos']) {
    location.hash = hash
    assert.deepEqual(parseHash(), { view: 'team', tab: 'mine' })
  }
  location.hash = '#/task/kernel-id'
  assert.deepEqual(parseHash(), { view: 'detail', id: 'kernel-id' })
  location.hash = '#/team'
  assert.deepEqual(parseHash(), { view: 'team', tab: 'spaces' })
})
