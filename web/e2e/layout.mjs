import assert from 'node:assert/strict'
import { after, before, test } from 'node:test'
import { chromium, webkit } from 'playwright'
import { build } from 'vite'

const now = Date.UTC(2026, 11, 1, 12)
const violation = {
  type: 'violation', severity: 'critical', rule_name: 'prompt_injection_ignore_previous_instructions',
  timestamp: new Date(now).toISOString(), event_id: 'event-1',
}
const session = {
  id: 'agent-12345678-1234-5678-1234-567812345678', state: 'active',
  start_time: new Date(now - 60000).toISOString(), duration: '1m0s',
  request_count: 123, backend: 'anthropic', backends_used: { anthropic: 123 },
  tool_call_counts: { Read: 3, Bash: 2 }, tool_calls: 5,
  bytes_in: 123456, bytes_out: 34567, client_addr: '127.0.0.1:43210',
  risk_score: 35, current_action: 'throttle', metadata: { user_agent: 'claude-cli/2.1.0' },
}
const responses = {
  '/control/stats': { active: 1, total_requests: 123, capabilities: { voice: { enabled: true } } },
  '/control/sessions': { sessions: [session] },
  ['/control/sessions/' + session.id]: session,
  ['/control/sessions/' + session.id + '/risk-curve']: {
    // A stride of 8 used to put the penultimate tick right next to the last.
    points: Array.from({ length: 42 }, (_, i) => ({
      timestamp: new Date(now - (41 - i) * 60000).toISOString(), score: i,
    })),
  },
  '/control/history/timeseries': { points: [{ timestamp: new Date(now).toISOString(), request_count: 123 }] },
  ['/control/sessions/' + session.id + '/turns']: { turns: [violation] },
  ['/control/flagged/' + session.id]: { violations: [violation] },
  '/control/voice': { voice_sessions: [{ id: 'voice-' + session.id, parent_session_id: session.id, state: 'active' }] },
  '/control/history': { sessions: [session], total_count: 150 },
  '/control/flagged': {
    flagged: [{ session_id: session.id, max_severity: 'critical', violations: [violation] }],
  },
  '/control/policy': {
    rules: [
      { name: violation.rule_name, type: 'content_match', target: 'response', action: 'terminate', severity: 'critical' },
      { name: 'rate_limit_high', type: 'requests_per_minute', target: 'both', action: 'block', severity: 'critical' },
    ],
  },
}

let browser
let files
before(async () => {
  // Exercise the shipped JS and CSS without writing to Go's embedded assets.
  const { output } = await build({ logLevel: 'error', build: { write: false } })
  files = new Map(output.map(f => ['/' + f.fileName, f.type === 'asset' ? f.source : f.code]))
  const engine = process.env.LAYOUT_BROWSER || 'chromium'
  browser = await ({ chromium, webkit })[engine].launch()
})
after(() => browser?.close())

async function serve(route) {
  const path = new URL(route.request().url()).pathname
  if (path.startsWith('/control/')) return route.fulfill({ json: responses[path] ?? {} })
  const body = files.get(path === '/' ? '/index.html' : path)
  if (!body) return route.fulfill({ status: 404 })
  const contentType = path === '/' ? 'text/html' : path.endsWith('.css') ? 'text/css' : 'text/javascript'
  return route.fulfill({ body, contentType })
}

async function fits(page, selectors) {
  const overflow = await page.locator(selectors).evaluateAll(elements =>
    elements.filter(el => el.scrollWidth > el.clientWidth + 1)
      .map(el => [el.className || el.tagName, el.scrollWidth, el.clientWidth]))
  assert.deepEqual(overflow, [], 'Unexpected horizontal overflow in ' + selectors)
}

async function checkTimes(chart, previousWidth) {
  await chart.waitFor()
  const element = await chart.elementHandle()
  // A portrait viewBox can scale up in landscape before ResizeObserver runs.
  // Check the new width and measure the labels in the same browser frame.
  const snapshot = await chart.page().waitForFunction(([svg, prior]) => {
    const width = svg.viewBox.baseVal.width
    if (width === prior || !(svg.getScreenCTM()?.a >= 0.99)) return false
    const bounds = svg.getBoundingClientRect()
    const labels = [...svg.querySelectorAll('text')].filter(el => el.textContent.includes(':')).map(el => {
      const rect = el.getBoundingClientRect()
      return {
        clipped: rect.left < bounds.left - 1 || rect.right > bounds.right + 1,
        height: rect.height, x: rect.x, end: rect.right,
      }
    })
    return { labels, width }
  }, [element, previousWidth])
  const { labels, width } = await snapshot.jsonValue()
  await snapshot.dispose()
  await element.dispose()
  assert.ok(labels.length >= 2)
  for (const [i, label] of labels.entries()) {
    assert.ok(!label.clipped, 'timestamp clipped by SVG')
    assert.ok(label.height >= 9, 'timestamp too small to read')
    if (i) assert.ok(labels[i - 1].end + 2 <= label.x, 'timestamps overlap')
  }
  return width
}

async function checkRotation(chart) {
  const page = chart.page()
  const { width, height } = page.viewportSize()
  const portrait = await checkTimes(chart)
  let landscape
  try {
    await page.setViewportSize({ width: height, height: width })
    landscape = await checkTimes(chart, portrait)
    assert.ok(landscape > portrait, 'landscape measured the old portrait viewBox')
  } finally {
    await page.setViewportSize({ width, height })
  }
  assert.equal(await checkTimes(chart, landscape), portrait, 'portrait width did not recover')
}

for (const [device, width, height] of [
  ['desktop', 1440, 960], ['tablet landscape', 1024, 768], ['tablet', 820, 1180],
  ['small tablet', 768, 1024], ['phone landscape', 568, 320],
  ['phone', 390, 844], ['small phone', 320, 640],
]) {
  test(device + ' ' + width + 'x' + height, async t => {
    const touch = device !== 'desktop'
    const page = await browser.newPage({
      viewport: { width, height }, isMobile: touch, hasTouch: touch, timezoneId: 'UTC', locale: 'en-US',
    })
    t.after(() => page.close())
    page.setDefaultTimeout(4000)
    const errors = []
    page.on('pageerror', error => errors.push(error.message))
    page.on('request', request => {
      if (request.method() !== 'GET') errors.push(request.method() + ' ' + request.url())
    })
    await page.clock.setFixedTime(now)
    await page.route('**/*', serve)
    await page.goto('http://dashboard.test/')
    const nav = page.getByRole('navigation')
    const tab = name => nav.getByRole('button', { name, exact: true })
    const press = locator => touch ? locator.tap() : locator.click()
    const row = page.locator('.dashboard-session-row')
    await row.waitFor()
    await nav.locator('.topnav-active-badge').waitFor()

    await t.test('dashboard fits without horizontal scrolling', async () => {
      assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), width)
      await fits(page, '.topnav, .topnav-item, .main-content, .dashboard-panel, .kpi-card')
      assert.equal(await page.locator('.session-table thead').isVisible(), width > 700)
      const kill = await row.getByRole('button', { name: 'Kill' }).boundingBox()
      assert.ok(kill.x >= 0 && kill.x + kill.width <= width)
      if (touch) assert.ok(kill.height >= 40 && kill.width >= 40, 'touch target too small')
    })
    const requests = page.locator('.requests-chart')
    await t.test('request timestamps fit', () => checkTimes(requests))
    if (device === 'phone') {
      await t.test('request timestamps fit after rotation', () => checkRotation(requests))
    }
    await press(row.locator('td').first())
    const risk = page.locator('.risk-chart')
    await t.test('risk timestamps fit', () => checkTimes(risk))
    if (device === 'phone') {
      await t.test('risk timestamps fit after rotation', () => checkRotation(risk))
    }
    await t.test('session details and close button stay on screen', async t => {
      t.after(async () => {
        if (await page.locator('.detail-modal').isVisible()) await page.keyboard.press('Escape')
      })
      await page.locator('.turn-violation-row').waitFor()
      await page.locator('.detail-violation').waitFor()
      await fits(page, '.detail-modal, .detail-header, .detail-header-right, .detail-body, .turn-content')
      const header = page.locator('.detail-header')
      await press(header.getByRole('button', { name: 'Kill' }))
      await header.getByRole('combobox').selectOption('custom')
      await fits(page, '.detail-header, .kill-control')
      await press(header.getByRole('button', { name: 'Cancel' }))
      const close = page.getByRole('button', { name: 'Close session details' })
      const box = await close.boundingBox()
      if (width > 700) {
        const copy = await header.getByRole('button', { name: 'Copy ID' }).boundingBox()
        assert.ok(Math.abs(copy.y - box.y) < 8, 'header buttons should share a row')
      }
      assert.ok(box.x >= 0 && box.x + box.width <= width && box.y >= 0 && box.y + box.height <= height)
      await press(close)
      await page.locator('.detail-modal').waitFor({ state: 'hidden' })
    })

    await t.test('all tabs have accessible names and usable controls', async () => {
      for (const [name, content] of [
        ['Dashboard', '.dashboard-session-row'], ['Sessions', '.session-row-right'],
        ['Tool Use', '.tool-pills-cell'], ['Flagged', '.policy-violation-row'],
        ['Voice', '.data-table tbody tr'], ['History', '.data-table tbody tr'], ['Settings', '.settings-actions'],
      ]) {
        const button = tab(name)
        assert.equal(await button.count(), 1, name)
        await press(button)
        assert.equal(await button.getAttribute('aria-current'), 'page')
        await page.locator(content).first().waitFor()
        await fits(page, [
          '.main-content', '.sessions-toolbar', '.session-row', '.tooluse-chart-header',
          '.tooluse-table-header', '.tooluse-table-panel', '.panel-header', '.settings-actions',
          '.policy-violation-row', '.policy-panel',
        ].join(', '))
        if (name === 'Flagged') {
          await fits(page, '.policy-rules-table-wrap')
          const badges = page.locator('.policy-rules-table .severity-badge, .policy-action-badge')
          await badges.first().waitFor()
          const wrapped = await badges.evaluateAll(elements => elements.filter(el => {
            const range = document.createRange()
            range.selectNodeContents(el)
            return range.getClientRects().length > 1
          }).map(el => el.textContent))
          assert.deepEqual(wrapped, [], 'policy badges should stay on one line')
        }
        if (name === 'History' || name === 'Voice') {
          if (width <= 700) await fits(page, '.table-container, .panel-footer')
          await press(page.locator('.data-table tbody td').first())
          await page.locator('.modal').waitFor()
          await fits(page, '.modal, .modal-header')
          await press(page.getByRole('button', { name: /Close .*details/ }))
        }
      }
    })
    assert.deepEqual(errors, [])
  })
}
