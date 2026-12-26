// SPDX-License-Identifier: AGPL-3.0-or-later
// From the repository root after make web, in a fresh CLI session:
// playwright-cli open about:blank --browser=chrome
// playwright-cli run-code --filename=tests/onboarding.browser.js
// playwright-cli close
// Serve only built assets. All API requests are intercepted, even after setup.
async page => {
  const browser = page.context().browser()
  const results = []
  for (const lang of ['zh-CN', 'en', 'ja', 'de', 'es']) {
    const mobile = lang === 'ja' || lang === 'de'
    const tab = await browser.newPage({
      locale: lang,
      colorScheme: lang === 'en' || lang === 'ja' ? 'dark' : 'light',
      reducedMotion: lang === 'de' ? 'reduce' : 'no-preference',
      viewport: mobile ? { width: lang === 'de' ? 320 : 375, height: 720 } : { width: 1280, height: 800 },
      serviceWorkers: 'block',
    })
    const check = (condition, reason) => {
      if (!condition) throw new Error(lang + ' ' + reason)
    }
    const find = selector => tab.locator(selector)
    const state = { locale: lang, terms_accepted: false, terms_version_current: 1, onboarded: false }
    const requests = [], saved = [], errors = []
    let connections = 0, failedSave = false, partnerCalls = 0
    try {
      tab.setDefaultTimeout(8000)
      tab.on('pageerror', err => errors.push(err.message))
      await tab.addInitScript(() => localStorage.setItem('openpanda.token', 'smoke'))
      await tab.route('**/*', async route => {
        const req = route.request()
        const origin = 'http://test.invalid'
        if (!req.url().startsWith(origin + '/')) return route.abort()
        const path = req.url().slice(origin.length).split('?')[0]
        const json = data => route.fulfill({ json: data })
        if (path === '/') return route.fulfill({ path: 'webui/panel/dist/app/index.html' })
        if (/^\/assets\/[a-zA-Z0-9_.-]+$/.test(path)) return route.fulfill({ path: 'webui/panel/dist/app' + path })
        if (path === '/api/onboarding') {
          Object.assign(state, req.postDataJSON() || {})
          if (state.terms_accepted) state.terms_version = 1
          if (state.onboarded) state.model_configured = true
          return json(state)
        }
        if (path === '/api/models') {
          const provider = { id: 'openai', name: 'Test', label: 'OpenAI', api_type: 'openai',
            region: 'global', base_url: 'https://example.org/v1', default_model: 'test', no_auth: false }
          return json({ active: { ...provider, alias: 'test', provider: 'openai', model: 'test' },
            current: { alias: 'test' }, models: [], providers: [provider] })
        }
        if (path === '/api/models/test') return json({ ok: ++connections > 1, error: connections === 1 ? 'offline' : '' })
        if (path === '/api/onboarding/interview') {
          requests.push(req.postDataJSON())
          return json({ reply: 'OK', changes: requests.length === 1
            ? [{ kind: 'user_name', value: 'Lin' }, { kind: 'interest', value: 'astronomy' }]
            : [{ kind: 'routine', value: 'weekly reports' }] })
        }
        if (path === '/api/assistant/memory/facts') {
          if (lang === 'zh-CN' && saved.length === 1 && !failedSave) {
            failedSave = true
            return route.fulfill({ status: 503, json: { error: 'retry' } })
          }
          saved.push(req.postDataJSON())
          return json({ ok: true, fact: { fact_id: 'test-' + saved.length } })
        }
        if (path === '/api/sessions/partner') {
          partnerCalls++
          return json({ id: 'test', title: 'Panda' })
        }
        if (path === '/api/sessions/test') return json({ id: 'test', title: 'Panda', turns: [] })
        if (['/api/tasks', '/api/sessions', '/api/agents', '/api/peers', '/api/nodes', '/api/projects'].includes(path)) return json([])
        return route.abort()
      })
      const checkLayout = async () => {
        const overflow = await find('.setup-panel, .setup-language-star, .setup-model, .setup-compose, .setup-proposal')
          .evaluateAll(nodes => nodes.filter(el => el.scrollWidth > el.clientWidth + 2 ||
            el.getBoundingClientRect().right > innerWidth + 1).map(el => el.className))
        check(!overflow.length, 'overflow in ' + overflow.join(', '))
      }
      await tab.goto('http://test.invalid/')
      await find('.setup-language-star').first().waitFor()
      const styles = await find('.setup-language-star').evaluateAll(nodes =>
        nodes.map(el => [el.className, el.children.length, getComputedStyle(el).backgroundColor,
          getComputedStyle(el.firstElementChild).color].join('/')))
      check(styles.length === 5 && new Set(styles).size === 1, 'unequal language choices')
      check(await find('.setup-language-star small, .recommended').count() === 0, 'language badge')
      if (lang === 'de') check(await find('.setup-flow').evaluate(el =>
        el.getAnimations({ subtree: true }).length === 0), 'reduced motion')
      await checkLayout()
      await find('.setup-language-star:has([lang="' + lang + '"])').click()
      await find('.wizard-terms').first().waitFor()
      await find('.setup-actions button').click()
      await find('.provider-grid > *').first().click()
      await find('#onboarding-api-key').fill('demo-api-key')
      await checkLayout()
      const connect = find('.setup-model .modal-actions button[type="button"]').last()
      await connect.click()
      await find('.test-result.bad').waitFor()
      await connect.click()
      await find('.test-result.ok').waitFor()
      await find('.setup-model button[type=submit]').click()
      const send = async message => {
        await find('.setup-compose textarea').fill(message)
        await find('.setup-compose textarea').press('Enter')
        await find('.setup-accept').waitFor()
        await checkLayout()
      }
      await send('Call me Lin. I enjoy astronomy.')
      check(requests.length === 1 && requests[0].focus === 'intro' && !saved.length, 'early save or extra call')
      if (lang === 'de') {
        await find('.setup-leave').click()
      } else {
        await find('#proposal-0').fill('Lee')
        if (lang === 'ja') await find('.setup-proposal button').last().click()
        if (lang === 'es') {
          await find('.setup-more').click()
          await find('.toast-memory .memory-bulb').waitFor()
          check(saved.length === 2, 'first turn still unsaved')
          await send('weekly reports')
          check(requests.length === 2 && requests[1].focus === 'routine' && requests[1].turns.length === 1 &&
            requests[1].turns[0].content === 'weekly reports', 'replayed private conversation')
          check(await find('.setup-more').count() === 0, 'third question')
        }
        await find('.setup-accept').click()
        if (lang === 'zh-CN') {
          await find('[role=alert]').waitFor()
          check(await find('.setup-proposal').count() === 1 && !await find('.toast-memory').count(), 'partial save')
          await find('.setup-accept').click()
        }
      }
      await tab.waitForURL('**/#/chat/test')
      check(partnerCalls === 1 && state.onboarded && state.locale === lang, 'partner navigation')
      check(saved.length === ({ de: 0, es: 3, ja: 1 }[lang] ?? 2), 'wrong memory count')
      check(saved.every(f => f.visibility === 'private'), 'nonprivate memory')
      if (saved.length) {
        check(saved[0].content.includes('Lee'), 'lost correction')
        if (saved.length > 1) check(saved[1].category === 'interest', 'lost interest')
        await find('.toast-memory .memory-bulb').waitFor()
        if (lang === 'zh-CN') check(await find('.toast-memory').innerText() === '记住了', 'memory feedback')
      }
      check(!errors.length, errors.join(', '))
      results.push({ lang, turns: requests.length, facts: saved.length })
    } finally {
      await tab.close()
    }
  }
  return results
}
