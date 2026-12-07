import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, waitFor, cleanup } from '@testing-library/preact'
import { DashboardPage } from './DashboardPage'

function json(body) {
  return { status: 200, ok: true, json: () => Promise.resolve(body), text: () => Promise.resolve(JSON.stringify(body)) }
}

const sessions = [
  { id: 'ses_db634ae67ffe1HhiRAD39wki6S', state: 'active', request_count: 3, duration: '2m53.614131292s', start_time: '2026-12-06T05:22:00Z' },
  { id: 'ses_db634a867ffe1KyA1H2yrePsNC', state: 'timeout', request_count: 1, duration: '52.850292042s', start_time: '2026-12-06T05:21:00Z' },
]

describe('DashboardPage recent sessions', () => {
  beforeEach(() => {
    vi.stubGlobal('localStorage', { getItem: vi.fn(() => 'k'), setItem: vi.fn(), removeItem: vi.fn() })
    vi.stubGlobal('fetch', vi.fn((url) => {
      if (url.endsWith('/control/sessions')) return Promise.resolve(json({ sessions, count: 2 }))
      return Promise.resolve(json({}))
    }))
  })
  afterEach(() => { cleanup(); vi.unstubAllGlobals() })

  const rows = async (container) => {
    await waitFor(() => expect(container.querySelectorAll('.dashboard-session-row')).toHaveLength(2))
    return [...container.querySelectorAll('.dashboard-session-row')].map((r) => [...r.querySelectorAll('td')].map((td) => td.textContent))
  }

  it('formats durations instead of printing Go duration strings', async () => {
    const { container } = render(<DashboardPage />)
    const durations = (await rows(container)).map((cells) => cells[3])
    expect(durations).toEqual(['2m 53s', '52s'])
  })

  it('tells sessions with a shared ID prefix apart', async () => {
    const { container } = render(<DashboardPage />)
    const ids = (await rows(container)).map((cells) => cells[0])
    expect(new Set(ids).size).toBe(2)
  })
})
