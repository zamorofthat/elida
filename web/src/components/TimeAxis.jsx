import { useLayoutEffect, useState } from 'preact/hooks'

// Keep the original desktop viewBox, but stop shrinking its text on narrow
// screens. Observe the content box because a modal can be narrower than the page.
export function useChartWidth(maxWidth) {
  const [svg, setSvg] = useState(null)
  const [width, setWidth] = useState(maxWidth)
  useLayoutEffect(() => {
    if (!svg || typeof ResizeObserver === 'undefined') return
    // Changing the viewBox also changes the SVG height. Defer the update
    // so WebKit can finish delivering the current resize notifications.
    let frame
    const observer = new ResizeObserver(([entry]) => {
      const pixels = Math.floor(entry.contentRect.width)
      cancelAnimationFrame(frame)
      if (pixels > 0) frame = requestAnimationFrame(() => setWidth(Math.min(pixels, maxWidth)))
    })
    observer.observe(svg)
    return () => {
      observer.disconnect()
      cancelAnimationFrame(frame)
    }
  }, [svg, maxWidth])
  return [setSvg, width]
}

// Both charts position samples by index. Space the ticks over the whole
// series, including both ends, so the last label never crowds its neighbor.
export function TimeAxis({ points, xScale, y }) {
  const last = points.length - 1
  const plotWidth = xScale(last) - xScale(0)
  const stride = Math.max(1, Math.ceil(64 * last / plotWidth))
  const intervals = Math.max(1, Math.min(6, Math.floor(last / stride)))
  const seconds = Date.parse(points[last].timestamp) - Date.parse(points[0].timestamp) < intervals * 60000
  const format = new Intl.DateTimeFormat(undefined, {
    hour: '2-digit', minute: '2-digit', second: seconds ? '2-digit' : undefined, hourCycle: 'h23',
  })
  let previous
  return Array.from({ length: intervals + 1 }, (_, i) => {
    const index = Math.round(i * last / intervals)
    const time = Date.parse(points[index].timestamp)
    if (!Number.isFinite(time)) return null
    const label = format.format(time)
    if (label === previous) return null
    previous = label
    return (
      <text key={index} x={xScale(index)} y={y} text-anchor="middle"
        fill="var(--text-muted)" font-size="10" font-family="'SF Mono', monospace">
        {label}
      </text>
    )
  })
}
