import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, waitFor, cleanup } from '@testing-library/preact'
import { ToolUsePage } from './ToolUsePage'

function json(body) {
  return { status: 200, ok: true, json: () => Promise.resolve(body), text: () => Promise.resolve(JSON.stringify(body)) }
}

function renderWith(sessions) {
  vi.stubGlobal('fetch', vi.fn(() => Promise.resolve(json({ sessions }))))
  return render(<ToolUsePage />)
}

const card = (container, label) => {
  const c = [...container.querySelectorAll('.scorecard')].find((el) => el.querySelector('.scorecard-label').textContent === label)
  return { value: c.querySelector('.scorecard-value').textContent, sub: c.querySelector('.scorecard-sub')?.textContent }
}

describe('ToolUsePage', () => {
  beforeEach(() => vi.stubGlobal('localStorage', { getItem: vi.fn(() => 'k'), setItem: vi.fn(), removeItem: vi.fn() }))
  afterEach(() => { cleanup(); vi.unstubAllGlobals() })

  const suite = [
    { id: 'suite-cc-tools', state: 'timeout', tool_calls: 2, tool_call_counts: { Bash: 1, Read: 1 } },
    { id: 'ses_db5e3ed5bffeP6n4XvLC5qcHOg', state: 'timeout', tool_calls: 2, tool_call_counts: { read: 1, shell: 1 } },
  ]

  it("colors OpenCode's tools by what they do, not as unknown", async () => {
    const { container } = renderWith(suite)
    await waitFor(() => expect(container.querySelectorAll('.tool-pill')).toHaveLength(4))
    const unknown = [...container.querySelectorAll('.tool-pill')].filter((p) => p.style.borderColor === 'rgb(244, 63, 94)')
    expect(unknown.map((p) => p.textContent.trim())).toEqual([])
  })

  it('reports a tie for most-used instead of picking one tool', async () => {
    const { container } = renderWith(suite)
    await waitFor(() => expect(card(container, 'Total Tool Calls').value).toBe('4'))
    expect(card(container, 'Most-used Tool')).toEqual({ value: '4-way tie', sub: '1 call each' })
  })

  it('names a clear most-used tool with a correctly counted sub-line', async () => {
    const { container } = renderWith([{ id: 'a', state: 'active', tool_calls: 3, tool_call_counts: { Read: 2, Bash: 1 } }])
    await waitFor(() => expect(card(container, 'Most-used Tool').value).toBe('Read'))
    expect(card(container, 'Most-used Tool').sub).toBe('2 calls')
    expect(card(container, 'Highest-risk Tool').sub).toBe('1 call')
  })
})
