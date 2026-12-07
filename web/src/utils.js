export function formatBytes(bytes) {
  if (bytes === 0) return '0 B'
  const k = 1024
  const sizes = ['B', 'KB', 'MB', 'GB']
  const i = Math.floor(Math.log(bytes) / Math.log(k))
  return parseFloat((bytes / Math.pow(k, i)).toFixed(1)) + ' ' + sizes[i]
}

export function formatDuration(ms) {
  if (!ms) return '-'
  if (ms < 1000) return ms + 'ms'
  const seconds = ms / 1000
  if (seconds < 60) return seconds.toFixed(1) + 's'
  const minutes = Math.floor(seconds / 60)
  const remainingSeconds = Math.floor(seconds % 60)
  return `${minutes}m ${remainingSeconds}s`
}

export function formatDurationStr(str) {
  if (!str) return '-'
  // Handle Go duration strings like "1m5.912904792s", "45.123s", "500ms"
  // Check for standalone ms first (before the general regex eats "500m" from "500ms")
  const msOnly = str.match(/^(\d+)ms$/)
  if (msOnly) return str
  const match = str.match(/(?:(\d+)h)?(?:(\d+)m)?(?:(\d+(?:\.\d+)?)s)?/)
  if (!match) return str
  const h = parseInt(match[1]) || 0
  const m = parseInt(match[2]) || 0
  const s = Math.floor(parseFloat(match[3]) || 0)
  const ms = 0
  if (h > 0) return `${h}h ${m}m`
  if (m > 0) return `${m}m ${s}s`
  if (s > 0) return `${s}s`
  if (ms > 0) return `${ms}ms`
  return str
}

// ID_TAIL is how much of a long ID's end truncateId keeps. IDs from one
// client often share a long prefix (OpenCode's ses_db63...), so the end is
// what tells two sessions apart.
const ID_TAIL = 7

// truncateId shortens a long ID to its first `length` characters and its last
// ID_TAIL, joined by an ellipsis. An ID only a few characters longer than
// that is shown whole.
export function truncateId(id, length = 8) {
  if (!id) return '-'
  if (id.length <= length + ID_TAIL + 3) return id
  return id.slice(0, length) + '…' + id.slice(-ID_TAIL)
}

// The label shown for a session's User-Agent: its first product token, capped.
// The value is self-asserted by the caller, so it is a label and not an identity;
// `changed` marks a session whose User-Agent differed between requests.
export function userAgentInfo(metadata) {
  const full = metadata && typeof metadata.user_agent === 'string' ? metadata.user_agent : ''
  if (!full) return null
  const token = full.split(/\s+/)[0]
  const label = token.length > 40 ? token.slice(0, 39) + '\u2026' : token
  return { label, full, changed: metadata.user_agent_changed === 'true' }
}

// A risk score is a decayed, weighted float (9.999997301660365 for a session
// that is really at 10). Show it as a whole number, as the session detail does,
// and let callers pick the colour class from the same value that is shown.
export function formatRisk(score) {
  const n = Number(score)
  return Number.isFinite(n) ? Math.round(n) : 0
}

const HOUR_MS = 3600 * 1000

// hourlySeries lays timeseries points on the 24 hours ending with the hour that
// contains `now`, oldest first. Points are matched by their instant, so a
// bucket written in any UTC offset lands in the right hour; hours with no
// point are zero, and points outside the window are dropped. Charting the raw
// points spaced them by index, which drew sparse hours as if they were
// contiguous and could not draw a single hour at all.
export function hourlySeries(points, now = Date.now()) {
  const end = Math.floor(now / HOUR_MS) * HOUR_MS
  const start = end - 23 * HOUR_MS
  const byHour = new Map()
  for (const p of points || []) {
    const t = Math.floor(Date.parse(p.timestamp) / HOUR_MS) * HOUR_MS
    if (Number.isNaN(t) || t < start || t > end) continue
    byHour.set(t, (byHour.get(t) || 0) + (p.request_count || 0))
  }
  const series = []
  for (let t = start; t <= end; t += HOUR_MS) {
    series.push({ timestamp: new Date(t).toISOString(), request_count: byHour.get(t) || 0 })
  }
  return series
}
