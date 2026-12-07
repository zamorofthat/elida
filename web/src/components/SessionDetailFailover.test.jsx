import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, cleanup, act } from '@testing-library/preact'
import { SessionDetailModal } from './SessionDetailModal'
import { AUTH_KEY } from '../apiFetch'

const SID = 'sess-failover-1'

function json(body, status = 200) {
  return { status, ok: status < 400, json: () => Promise.resolve(body) }
}

describe('SessionDetailModal failover record', () => {
  let routes

  beforeEach(() => {
    vi.useFakeTimers()
    const storage = { [AUTH_KEY]: 'k' }
    vi.stubGlobal('localStorage', {
      getItem: vi.fn((k) => storage[k] ?? null),
      setItem: vi.fn(), removeItem: vi.fn(),
    })
    routes = {}
    vi.stubGlobal('fetch', vi.fn((url) => {
      const r = routes[url]
      return Promise.resolve(r ? r() : json({}, 404))
    }))
  })
  afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.useRealTimers() })

  async function open(session) {
    routes['/control/sessions/' + SID] = () => json(session)
    const r = render(<SessionDetailModal session={session} onClose={() => {}} />)
    await act(async () => { for (let i = 0; i < 12; i++) await Promise.resolve() })
    return r
  }

  const base = {
    id: SID, state: 'active', request_count: 3, backend: 'local',
    backends_used: { anthropic: 1, local: 2 }, pinned_backend: 'local',
  }

  it('shows each switch, why it happened, and that the session is now translated', async () => {
    const { container } = await open({
      ...base,
      failover_events: [
        { time: '2026-12-07T10:15:00Z', from: 'anthropic', to: 'local', reason: 'server_error', translated: true },
      ],
      translation_dropped: { thinking: 4, cache_control: 12 },
    })
    const events = container.querySelectorAll('.detail-failover-event')
    expect(events.length).toBe(1)
    expect(events[0].textContent).toContain('anthropic')
    expect(events[0].textContent).toContain('local')
    expect(events[0].textContent).toContain('server error')
    expect(events[0].querySelector('.detail-failover-translated')).not.toBeNull()
    const dropped = container.querySelector('.detail-failover-dropped').textContent
    expect(dropped).toContain('thinking')
    expect(dropped).toContain('4')
    expect(dropped).toContain('cache_control')
    expect(container.textContent).toContain('Pinned to local')
  })

  it('does not mark a same-format switch as translated', async () => {
    const { container } = await open({
      ...base,
      failover_events: [{ time: '2026-12-07T10:15:00Z', from: 'anthropic', to: 'local', reason: 'timeout', translated: false }],
    })
    expect(container.querySelectorAll('.detail-failover-event').length).toBe(1)
    expect(container.querySelector('.detail-failover-translated')).toBeNull()
    expect(container.querySelector('.detail-failover-dropped')).toBeNull()
  })

  it('shows the record of an ended session from history', async () => {
    const ended = { id: SID, state: 'timeout', request_count: 3, backend: 'local' }
    routes['/control/history/' + SID] = () => json({
      ...ended,
      failover_events: [{ time: '2026-12-07T10:15:00Z', from: 'anthropic', to: 'local', reason: 'timeout', translated: true }],
      translation_dropped: { thinking: 2 },
    })
    const r = render(<SessionDetailModal session={ended} onClose={() => {}} />)
    await act(async () => { for (let i = 0; i < 12; i++) await Promise.resolve() })
    const events = r.container.querySelectorAll('.detail-failover-event')
    expect(events.length).toBe(1)
    expect(events[0].querySelector('.detail-failover-translated')).not.toBeNull()
    expect(r.container.querySelector('.detail-failover-dropped').textContent).toContain('thinking')
  })

  it('shows no failover record for a session that never switched', async () => {
    const { container } = await open({ ...base, pinned_backend: '' })
    expect(container.querySelectorAll('.detail-failover-event').length).toBe(0)
  })
})
