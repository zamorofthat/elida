import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, waitFor, cleanup } from '@testing-library/preact'
import { DashboardPage } from './DashboardPage'

function json(body) {
  return { status: 200, ok: true, json: () => Promise.resolve(body), text: () => Promise.resolve(JSON.stringify(body)) }
}

// The engine forgets a flagged session when it ends. The tile must count the
// same flags the Flagged page lists: live ones plus the last 24 hours of
// history, each session once.
describe('DashboardPage flagged tile', () => {
  beforeEach(() => {
    vi.stubGlobal('localStorage', { getItem: vi.fn(() => 'k'), setItem: vi.fn(), removeItem: vi.fn() })
    vi.stubGlobal('fetch', vi.fn((url) => {
      if (url.includes('/control/history?flagged=true')) {
        return Promise.resolve(json({ sessions: [
          { id: 'live-one', violations: [{ rule_name: 'x', severity: 'warning' }] },
          { id: 'ended-secret', violations: [{ rule_name: 'secret_in_request', severity: 'critical' }] },
          { id: 'ended-inject', violations: [{ rule_name: 'prompt_injection_ignore', severity: 'warning' }] },
        ] }))
      }
      if (url.endsWith('/control/flagged')) {
        return Promise.resolve(json({ count: 1, flagged: [{ session_id: 'live-one', max_severity: 'warning', violations: [{ severity: 'warning' }] }] }))
      }
      if (url.endsWith('/control/flagged/stats')) return Promise.resolve(json({ total_flagged: 1, critical: 0 }))
      if (url.endsWith('/control/stats')) return Promise.resolve(json({ killed: 1 }))
      return Promise.resolve(json({}))
    }))
  })
  afterEach(() => { cleanup(); vi.unstubAllGlobals() })

  it('counts flags from sessions that have ended', async () => {
    const { container } = render(<DashboardPage />)
    const tile = () => [...container.querySelectorAll('.kpi-card')].find((c) => /flagged/i.test(c.textContent))
    await waitFor(() => expect(tile().textContent).toContain('3 flagged · 1 killed'))
    expect(tile().className).toContain('kpi-danger')
  })
})
