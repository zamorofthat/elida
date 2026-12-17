import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, waitFor, cleanup, fireEvent } from '@testing-library/preact'
import { SessionsPage } from './SessionsPage'

function json(body) {
  return { status: 200, ok: true, json: () => Promise.resolve(body), text: () => Promise.resolve(JSON.stringify(body)) }
}

// The policy engine forgets a session's risk score when the session ends, so
// an ended session arrives with no risk_score. Its flags are still in
// history, and the Sessions page must go on showing them.
describe('SessionsPage flagged sessions', () => {
  beforeEach(() => {
    vi.stubGlobal('localStorage', { getItem: vi.fn(() => 'k'), setItem: vi.fn(), removeItem: vi.fn() })
    vi.stubGlobal('fetch', vi.fn((url) => {
      if (url.includes('/control/history?flagged=true')) {
        return Promise.resolve(json({ sessions: [
          { id: 'ended-secret', violations: [{ rule_name: 'secret_in_request', severity: 'critical' }] },
          { id: 'ended-inject', violations: [{ rule_name: 'prompt_injection_ignore', severity: 'warning' }] },
        ] }))
      }
      if (url.endsWith('/control/flagged')) {
        return Promise.resolve(json({ flagged: [{ session_id: 'live-flagged', max_severity: 'warning', violations: [{ severity: 'warning' }] }] }))
      }
      if (url.endsWith('/control/sessions')) {
        return Promise.resolve(json({ sessions: [
          { id: 'live-flagged', state: 'active', risk_score: 35, request_count: 1, start_time: '2026-12-06T20:00:04Z' },
          { id: 'ended-secret', state: 'timeout', request_count: 1, start_time: '2026-12-06T20:00:03Z' },
          { id: 'ended-inject', state: 'timeout', request_count: 1, start_time: '2026-12-06T20:00:02Z' },
          { id: 'ended-clean', state: 'timeout', request_count: 1, start_time: '2026-12-06T20:00:01Z' },
        ] }))
      }
      return Promise.resolve(json({}))
    }))
  })
  afterEach(() => { cleanup(); vi.unstubAllGlobals() })

  const rowFor = (container, id) =>
    [...container.querySelectorAll('.session-row')].find((r) => r.querySelector(`[title="${id}"]`))
  const shownIds = (container) =>
    [...container.querySelectorAll('.session-row-id')].map((el) => el.getAttribute('title'))

  it('keeps ended flagged sessions under the Flagged filter', async () => {
    const { container, getByText } = render(<SessionsPage />)
    await waitFor(() => expect(shownIds(container)).toHaveLength(4))
    fireEvent.click(getByText('Flagged'))
    await waitFor(() => expect(shownIds(container)).toEqual(['live-flagged', 'ended-secret', 'ended-inject']))
  })

  it('marks an ended flagged session with its severity', async () => {
    const { container } = render(<SessionsPage />)
    await waitFor(() => expect(rowFor(container, 'ended-secret').className).toContain('risk-high'))
    expect(rowFor(container, 'ended-secret').querySelector('.session-row-flag').textContent).toMatch(/critical/i)
    expect(rowFor(container, 'ended-inject').className).toContain('risk-med')
    expect(rowFor(container, 'ended-inject').querySelector('.session-row-flag').textContent).toMatch(/warning/i)
  })

  it('leaves live risk scores and unflagged sessions as they were', async () => {
    const { container } = render(<SessionsPage />)
    await waitFor(() => expect(rowFor(container, 'ended-secret').className).toContain('risk-high'))
    expect(rowFor(container, 'live-flagged').querySelector('.session-row-risk').textContent).toBe('35')
    expect(rowFor(container, 'live-flagged').querySelector('.session-row-flag')).toBeNull()
    expect(rowFor(container, 'ended-clean').className).not.toMatch(/risk-/)
    expect(rowFor(container, 'ended-clean').querySelector('.session-row-flag')).toBeNull()
  })
})

describe('SessionsPage framework filter', () => {
  beforeEach(() => {
    vi.stubGlobal('localStorage', { getItem: vi.fn(() => 'k'), setItem: vi.fn(), removeItem: vi.fn() })
    vi.stubGlobal('fetch', vi.fn((url) => {
      if (url.includes('/control/history?flagged=true')) {
        return Promise.resolve(json({ sessions: [
          { id: 'ended-mcp', violations: [{ rule_name: 'mcp07_initialize_without_auth', severity: 'warning', frameworks: ['owasp-mcp-2025:MCP07'] }] },
        ] }))
      }
      if (url.endsWith('/control/flagged')) {
        return Promise.resolve(json({ flagged: [
          { session_id: 'live-atlas', max_severity: 'critical', violations: [{ severity: 'critical', frameworks: ['owasp-llm-2026:LLM03', 'mitre-atlas:AML.T0053'] }] },
          { session_id: 'live-untagged', max_severity: 'warning', violations: [{ severity: 'warning' }] },
        ] }))
      }
      if (url.endsWith('/control/sessions')) {
        return Promise.resolve(json({ sessions: [
          { id: 'live-atlas', state: 'active', risk_score: 10, request_count: 1, start_time: '2026-12-06T20:00:04Z' },
          { id: 'live-untagged', state: 'active', risk_score: 5, request_count: 1, start_time: '2026-12-06T20:00:03Z' },
          { id: 'ended-mcp', state: 'timeout', request_count: 1, start_time: '2026-12-06T20:00:02Z' },
          { id: 'ended-clean', state: 'timeout', request_count: 1, start_time: '2026-12-06T20:00:01Z' },
        ] }))
      }
      return Promise.resolve(json({}))
    }))
  })
  afterEach(() => { cleanup(); vi.unstubAllGlobals() })

  const shownIds = (container) =>
    [...container.querySelectorAll('.session-row-id')].map((el) => el.getAttribute('title'))
  const frameworkChips = (container) =>
    [...container.querySelectorAll('.sessions-framework-filters .filter-chip')].map((el) => el.textContent)

  it('offers the framework filter only under Flagged', async () => {
    const { container, getByText } = render(<SessionsPage />)
    await waitFor(() => expect(shownIds(container)).toHaveLength(4))
    expect(frameworkChips(container)).toEqual([])
    fireEvent.click(getByText('Flagged'))
    await waitFor(() => expect(frameworkChips(container)).toEqual(['Any', 'OWASP LLM', 'OWASP Agentic', 'OWASP MCP', 'MITRE ATLAS']))
    fireEvent.click(getByText('Live'))
    await waitFor(() => expect(frameworkChips(container)).toEqual([]))
  })

  it('shows only flagged sessions with a violation tagged in the chosen framework', async () => {
    const { container, getByText } = render(<SessionsPage />)
    await waitFor(() => expect(shownIds(container)).toHaveLength(4))
    fireEvent.click(getByText('Flagged'))
    await waitFor(() => expect(shownIds(container)).toEqual(['live-atlas', 'live-untagged', 'ended-mcp']))
    fireEvent.click(getByText('MITRE ATLAS'))
    await waitFor(() => expect(shownIds(container)).toEqual(['live-atlas']))
    fireEvent.click(getByText('OWASP MCP'))
    await waitFor(() => expect(shownIds(container)).toEqual(['ended-mcp']))
    fireEvent.click(getByText('Any'))
    await waitFor(() => expect(shownIds(container)).toEqual(['live-atlas', 'live-untagged', 'ended-mcp']))
  })
})
