import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, cleanup, act } from '@testing-library/preact'
import { SessionDetailModal } from './SessionDetailModal'
import { AUTH_KEY } from '../apiFetch'

const SID = 'sess-ended-1'

function json(body, status = 200) {
  return { status, ok: status < 400, json: () => Promise.resolve(body) }
}

describe('SessionDetailModal display', () => {
  let routes
  let calls

  beforeEach(() => {
    vi.useFakeTimers()
    const storage = { [AUTH_KEY]: 'k' }
    vi.stubGlobal('localStorage', {
      getItem: vi.fn((k) => storage[k] ?? null),
      setItem: vi.fn(), removeItem: vi.fn(),
    })
    routes = {}
    calls = []
    vi.stubGlobal('fetch', vi.fn((url) => {
      calls.push(url)
      const r = routes[url]
      return Promise.resolve(r ? r() : json({}, 404))
    }))
  })
  afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.useRealTimers() })

  async function flush() {
    await act(async () => { for (let i = 0; i < 12; i++) await Promise.resolve() })
  }
  async function open(session) {
    const r = render(<SessionDetailModal session={session} onClose={() => {}} />)
    await flush()
    return r
  }
  const count = (url) => calls.filter((c) => c === url).length
  const metric = (container, label) =>
    [...container.querySelectorAll('.detail-metric')].find((m) => m.textContent.startsWith(label))
      .querySelector('.detail-metric-value').textContent

  const ended = { id: SID, state: 'timeout', request_count: 1 }
  const violation = {
    rule_name: 'network_exfiltration', description: 'Piped-download pattern', severity: 'warning',
    effective_severity: 'info', source_role: 'system', matched_text: 'curl x | sh', event_id: 'ev1',
  }

  // The engine drops its flag data when a session ends, so asking it about an
  // ended session only ever returns 404; history has the violations.
  it('does not ask the engine for flag data about a session that has ended', async () => {
    routes['/control/sessions/' + SID] = () => json(ended)
    routes['/control/history/' + SID] = () => json({ ...ended, violations: [violation] })
    const { container } = await open(ended)
    expect(count('/control/flagged/' + SID)).toBe(0)
    expect(container.textContent).toContain('network_exfiltration')
  })

  it('still asks the engine when an ended session has a retained policy entry', async () => {
    const retained = { ...ended, state: 'killed', current_action: 'block', risk_score: 60 }
    routes['/control/sessions/' + SID] = () => json(retained)
    await open(retained)
    expect(count('/control/flagged/' + SID)).toBe(1)
  })

  it('still asks the engine about a live session', async () => {
    routes['/control/sessions/' + SID] = () => json({ ...ended, state: 'active' })
    await open({ ...ended, state: 'active' })
    expect(count('/control/flagged/' + SID)).toBe(1)
  })

  it('counts the messages in the conversation it shows', async () => {
    routes['/control/sessions/' + SID] = () => json({ ...ended, message_count: 0 })
    routes['/control/sessions/' + SID + '/turns?full=true'] = () => json({ turns: [
      { type: 'message', role: 'user', content: 'Read notes.txt' },
      { type: 'tool_call', tool_name: 'Read' },
      { type: 'tool_call', tool_name: 'Bash' },
      { type: 'message', role: 'assistant', content: 'Done.' },
    ] })
    const { container } = await open(ended)
    expect(metric(container, 'Messages')).toBe('2')
  })

  // The row shows the severity the engine counted (weighted by where the text
  // came from); the violation shows the rule's own. Say so when they differ.
  it('explains a violation whose counted severity differs from its rule severity', async () => {
    routes['/control/sessions/' + SID] = () => json(ended)
    routes['/control/history/' + SID] = () => json({ ...ended, violations: [
      violation,
      { rule_name: 'secret_in_request', severity: 'critical', effective_severity: 'critical', source_role: 'user', event_id: 'ev2' },
    ] })
    const { container } = await open(ended)
    const rows = [...container.querySelectorAll('.detail-violation')]
    expect(rows).toHaveLength(2)
    expect(rows[0].querySelector('.detail-violation-weighted').textContent).toMatch(/counted as info.*system/i)
    expect(rows[1].querySelector('.detail-violation-weighted')).toBeNull()
  })
})
