import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, cleanup, act } from '@testing-library/preact'
import { SessionDetailModal } from './SessionDetailModal'
import { AUTH_KEY } from '../apiFetch'

const SID = 'sess-tokens-1'
const json = (body, status = 200) => ({ status, ok: status < 400, json: () => Promise.resolve(body) })

// The Tokens tile is the whole prompt and the reply; the Cached tile is the
// part of the prompt the provider served from its cache.
describe('SessionDetailModal token tiles', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    vi.stubGlobal('localStorage', { getItem: (k) => (k === AUTH_KEY ? 'k' : null), setItem: vi.fn(), removeItem: vi.fn() })
  })
  afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.useRealTimers() })

  async function metrics(session) {
    vi.stubGlobal('fetch', vi.fn((url) =>
      Promise.resolve(url === '/control/sessions/' + SID ? json(session) : json({}, 404))))
    const { container } = render(<SessionDetailModal session={session} onClose={() => {}} />)
    await act(async () => { for (let i = 0; i < 12; i++) await Promise.resolve() })
    return Object.fromEntries([...container.querySelectorAll('.detail-metric')].map((m) => [
      m.querySelector('.detail-metric-label').textContent,
      m.querySelector('.detail-metric-value').textContent.replace(/\s+/g, ' ').trim(),
    ]))
  }

  it('shows the cached part of the prompt beside the total', async () => {
    const m = await metrics({ id: SID, state: 'active', request_count: 2, tokens_in: 4072, tokens_out: 60, tokens_cached: 4000 })
    expect(m.Tokens).toBe('4,072 / 60')
    expect(m.Cached).toBe('4,000 (98% of input)')
  })

  it('shows zero cached when the provider reported none', async () => {
    const m = await metrics({ id: SID, state: 'active', request_count: 1, tokens_in: 30, tokens_out: 8 })
    expect(m.Cached).toBe('0')
  })
})
