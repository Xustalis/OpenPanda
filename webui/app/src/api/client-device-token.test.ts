// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'

// The device-token helpers live in the browser client module, which imports
// ../i18n/index.ts (extensionful, so Node can load it). To keep this unit
// test free of a DOM/localStorage we exercise the exported header-safe check
// and the pure storage contract by stubbing globalThis.localStorage.
const store = new Map<string, string>()
;(globalThis as any).localStorage = {
  getItem: (k: string) => store.get(k) ?? null,
  setItem: (k: string, v: string) => { store.set(k, v) },
  removeItem: (k: string) => { store.delete(k) },
}

const { currentToken, isHeaderSafeToken, setToken } = await import('../api/client.ts')
const { currentDeviceToken, getDeviceToken, setDeviceToken } = await import('../api/client.ts')

describe('api client token store', () => {
  it('refuses non-header-safe tokens', () => {
    assert.equal(isHeaderSafeToken('abc123'), true)
    assert.equal(isHeaderSafeToken('bad 中文'), false)
  })

  it('stores and reads the panel token', () => {
    setToken('panel-token')
    assert.equal(currentToken(), 'panel-token')
  })

  it('keeps the device token separate from the panel token', () => {
    setDeviceToken('device-token')
    assert.equal(getDeviceToken(), 'device-token')
    assert.equal(currentDeviceToken(), 'device-token')
    assert.equal(currentToken(), 'panel-token')
  })

  it('rejects a non-header-safe device token silently', () => {
    setDeviceToken('好的')
    assert.equal(getDeviceToken(), 'device-token')
  })
})
