// SPDX-License-Identifier: AGPL-3.0-or-later
// After make web: playwright-cli run-code --filename=tests/autonomy.browser.js
// The production bundle runs against synthetic responses, never a live account.
async page => {
  const results = []
  for (const [locale, title] of Object.entries({ 'zh-CN': '自主探索', en: 'Exploration', ja: '自主探索', es: 'Exploración', de: 'Erkundung' })) {
    const tab = await page.context().browser().newPage({
      locale, serviceWorkers: 'block', colorScheme: locale === 'en' ? 'dark' : 'light',
      viewport: { width: locale === 'de' ? 320 : locale === 'ja' ? 375 : 1220, height: 850 },
    })
    const errors = []
    const check = (ok, why) => { if (!ok) throw new Error(locale + ' ' + why) }
    const layout = async () => {
      const overflow = await tab.locator('.inbox-page, .inbox-panel, .work-pulse, .work-item, .exploration, .inbox-tabs').evaluateAll(
        nodes => nodes.filter(el => el.scrollWidth > el.clientWidth + 2 || el.getBoundingClientRect().right > innerWidth + 1).map(el => el.className))
      check(!overflow.length, 'overflow ' + overflow.join(', '))
    }
    let delivered = false, revoked = false
    try {
      tab.setDefaultTimeout(5000)
      tab.on('pageerror', e => errors.push(e.message))
      await tab.addInitScript(() => localStorage.setItem('openpanda.token', 'smoke'))
      await tab.route('**/*', async route => {
        const url = route.request().url()
        if (!url.startsWith('http://test.invalid/')) return route.abort()
        const path = url.slice('http://test.invalid'.length).split('?')[0]
        const json = data => route.fulfill({ json: data })
        if (path === '/') return route.fulfill({ path: 'webui/panel/dist/app/index.html' })
        if (/^\/assets\/[a-zA-Z0-9_.-]+$/.test(path)) return route.fulfill({ path: 'webui/panel/dist/app' + path })
        if (path === '/api/onboarding') return json({ locale, terms_accepted: true, terms_version_current: 1, terms_version: 1, onboarded: true, model_configured: true })
        if (path === '/api/assistant/pulse') return json({ paused: false, cards: delivered ? [] : [
          { card_id: 'draft', kind: 'speculative_draft', title: 'Orbit review', status: 'pending', summary: 'Meeting notes', artifact_path: 'prep-1' },
        ] })
        if (path === '/api/assistant/cards/draft/accept') {
          delivered = true
          return json({ ok: true, applied_path: '/work/deliverables/prep-1' })
        }
        if (path === '/api/assistant/proactive/diagnostics') return json({
          diagnostics: { can_speak: false, reasons: [], material: { calendar_upcoming: 2, commitments_due: 3 },
            exploration: { allowed: !revoked, source_paused: revoked, background: { used: 500, limit: 10000 }, topics: revoked ? [] : [
              { topic: 'Migration', observation: 'Seasonal observation', hypothesis: 'Possibly related to temperature', interest: true, visited: 1798340537 },
              { topic: 'Urban heat', interest: false },
            ] },
          }, delivery: { runner_active: true },
        })
        if (['/api/tasks', '/api/sessions', '/api/agents', '/api/peers', '/api/nodes', '/api/projects'].includes(path)) return json([])
        return route.abort()
      })
      await tab.goto('http://test.invalid/#/inbox')
      await tab.locator('.work-item').waitFor()
      await layout()
      check((await tab.locator('.work-pulse strong').allTextContents()).join() === '1,2,3', 'work counts')
      await tab.locator('.work-item .primary').click()
      await tab.locator('.work-delivery code').waitFor()
      check(delivered && await tab.locator('.work-delivery code').innerText() === '/work/deliverables/prep-1', 'delivery receipt')
      await tab.getByRole('tab', { name: title, exact: true }).click()
      await tab.locator('.explore-path summary').click()
      await tab.getByText('Possibly related to temperature', { exact: false }).waitFor()
      check(await tab.locator('.explore-path .observed').count() === 1, 'observation count')
      check(await tab.locator('progress#explore-tokens').getAttribute('value') === '500', 'budget')
      await layout()
      revoked = true
      await tab.reload()
      await tab.locator('.exploration').waitFor()
      check(await tab.locator('.explore-path li').count() === 0, 'revoked topic visible')
      check(errors.length === 0, errors.join(', '))
      results.push(locale)
    } finally { await tab.close() }
  }
  return results
}
