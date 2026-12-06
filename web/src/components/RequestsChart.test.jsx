import { describe, it, expect, afterEach } from 'vitest'
import { render, cleanup } from '@testing-library/preact'
import { RequestsChart } from './DashboardPage'
import { hourlySeries } from '../utils'

const NOW = Date.parse('2026-12-06T05:40:00Z')

describe('hourlySeries', () => {
  it('lays the points on the 24 hours ending with the current one, empty hours as zero', () => {
    const series = hourlySeries([
      { timestamp: '2026-12-06T05:00:00Z', request_count: 35 },
      { timestamp: '2026-12-06T02:00:00Z', request_count: 4 },
    ], NOW)

    expect(series).toHaveLength(24)
    expect(series[23]).toMatchObject({ timestamp: '2026-12-06T05:00:00.000Z', request_count: 35 })
    expect(series[20]).toMatchObject({ timestamp: '2026-12-06T02:00:00.000Z', request_count: 4 })
    expect(series[0].timestamp).toBe('2026-12-05T06:00:00.000Z')
    expect(series.filter((p) => p.request_count === 0)).toHaveLength(22)
  })

  it('matches a bucket by its instant, whatever offset it is written in', () => {
    const series = hourlySeries([{ timestamp: '2026-12-06T00:00:00-05:00', request_count: 7 }], NOW)

    expect(series[23].request_count).toBe(7)
  })

  it('drops points outside the window', () => {
    const series = hourlySeries([{ timestamp: '2026-12-04T05:00:00Z', request_count: 9 }], NOW)

    expect(series.every((p) => p.request_count === 0)).toBe(true)
  })
})

describe('RequestsChart', () => {
  afterEach(cleanup)

  it('draws a single busy hour instead of reporting no data', () => {
    const { container } = render(
      <RequestsChart points={[{ timestamp: '2026-12-06T05:00:00Z', request_count: 35 }]} now={NOW} />,
    )

    expect(container.querySelector('svg.requests-chart')).not.toBeNull()
    expect(container.textContent).not.toContain('No data')
  })

  it('reports no data only when no hour in the window had a request', () => {
    const { container } = render(<RequestsChart points={[]} now={NOW} />)

    expect(container.textContent).toContain('No data for the last 24 hours')
  })
})
