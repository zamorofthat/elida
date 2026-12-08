import { describe, it, expect } from 'vitest'
import { formatDuration, formatDurationStr, formatBytes, truncateId, userAgentInfo, formatRisk } from './utils'

describe('formatDuration', () => {
  it('returns dash for 0', () => {
    expect(formatDuration(0)).toBe('-')
  })

  it('returns dash for null/undefined', () => {
    expect(formatDuration(null)).toBe('-')
    expect(formatDuration(undefined)).toBe('-')
  })

  it('formats milliseconds', () => {
    expect(formatDuration(50)).toBe('50ms')
    expect(formatDuration(999)).toBe('999ms')
  })

  it('formats seconds', () => {
    expect(formatDuration(1000)).toBe('1.0s')
    expect(formatDuration(5500)).toBe('5.5s')
    expect(formatDuration(59999)).toBe('60.0s')
  })

  it('formats minutes and seconds', () => {
    expect(formatDuration(60000)).toBe('1m 0s')
    expect(formatDuration(90000)).toBe('1m 30s')
    expect(formatDuration(3661000)).toBe('61m 1s')
  })

  it('formats hours as minutes', () => {
    expect(formatDuration(7200000)).toBe('120m 0s')
  })
})

describe('formatDurationStr', () => {
  it('returns dash for null/undefined/empty', () => {
    expect(formatDurationStr(null)).toBe('-')
    expect(formatDurationStr(undefined)).toBe('-')
    expect(formatDurationStr('')).toBe('-')
  })

  it('parses Go duration with minutes and seconds', () => {
    expect(formatDurationStr('1m5.912904792s')).toBe('1m 5s')
  })

  it('parses hours and minutes', () => {
    expect(formatDurationStr('2h30m')).toBe('2h 30m')
  })

  it('parses milliseconds', () => {
    expect(formatDurationStr('500ms')).toBe('500ms')
  })

  it('parses seconds', () => {
    expect(formatDurationStr('45s')).toBe('45s')
    expect(formatDurationStr('45.123s')).toBe('45s')
  })

  it('returns original string for unrecognized format', () => {
    expect(formatDurationStr('bogus')).toBe('bogus')
  })
})

describe('formatBytes', () => {
  it('formats 0 bytes', () => {
    expect(formatBytes(0)).toBe('0 B')
  })

  it('formats bytes', () => {
    expect(formatBytes(500)).toBe('500 B')
    expect(formatBytes(1)).toBe('1 B')
  })

  it('formats kilobytes', () => {
    expect(formatBytes(1024)).toBe('1 KB')
    expect(formatBytes(1536)).toBe('1.5 KB')
  })

  it('formats megabytes', () => {
    expect(formatBytes(1048576)).toBe('1 MB')
    expect(formatBytes(2621440)).toBe('2.5 MB')
  })

  it('formats gigabytes', () => {
    expect(formatBytes(1073741824)).toBe('1 GB')
  })
})

describe('truncateId', () => {
  it('returns dash for null/undefined', () => {
    expect(truncateId(null)).toBe('-')
    expect(truncateId(undefined)).toBe('-')
  })

  it('shows an ID that fits whole, with no ellipsis', () => {
    expect(truncateId('abc')).toBe('abc')
    expect(truncateId('suite-cc-secret')).toBe('suite-cc-secret')
    expect(truncateId('suite-cc-instrfile')).toBe('suite-cc-instrfile')
  })

  // IDs from one client share a long prefix (OpenCode: ses_db63...), so the
  // end of the ID is what tells two sessions apart.
  it('keeps the start and the end of a long ID', () => {
    expect(truncateId('ses_db631c428ffe0GyF02UiosYxhn')).toBe('ses_db63…iosYxhn')
    expect(truncateId('ses_db634ae67ffe1HhiRAD39wki6S')).not.toBe(truncateId('ses_db634a867ffe1KyA1H2yrePsNC'))
  })

  it('keeps more of the start with a custom length', () => {
    expect(truncateId('ses_db631c428ffe0GyF02UiosYxhn', 12)).toBe('ses_db631c42…iosYxhn')
    expect(truncateId('abcdefghijklmnopqrstuvwxyz', 4)).toBe('abcd…tuvwxyz')
  })
})

describe("userAgentInfo", () => {
  it("returns null when the session has no user agent", () => {
    expect(userAgentInfo(undefined)).toBeNull()
    expect(userAgentInfo({})).toBeNull()
    expect(userAgentInfo({ user_agent: "" })).toBeNull()
  })

  it("uses the first product token as the label and keeps the full value", () => {
    expect(userAgentInfo({ user_agent: "claude-code/2.1 (external, cli)" })).toEqual({
      label: "claude-code/2.1",
      full: "claude-code/2.1 (external, cli)",
      changed: false,
    })
  })

  it("flags a user agent that changed during the session", () => {
    expect(userAgentInfo({ user_agent: "curl/8.4", user_agent_changed: "true" }).changed).toBe(true)
    expect(userAgentInfo({ user_agent: "curl/8.4", user_agent_changed: "false" }).changed).toBe(false)
  })

  it("caps a very long single token", () => {
    const long = "x".repeat(80)
    expect(userAgentInfo({ user_agent: long }).label.length).toBeLessThanOrEqual(40)
  })
})

describe("formatRisk", () => {
  it("rounds a float score to a whole number", () => {
    expect(formatRisk(9.999997301660365)).toBe(10)
    expect(formatRisk(14.4)).toBe(14)
    expect(formatRisk(14.5)).toBe(15)
  })

  it("treats missing, zero and non-numeric scores as 0", () => {
    expect(formatRisk(0)).toBe(0)
    expect(formatRisk(null)).toBe(0)
    expect(formatRisk(undefined)).toBe(0)
    expect(formatRisk("x")).toBe(0)
  })

  it("rounds a score below 0.5 down to 0 so the row can hide it", () => {
    expect(formatRisk(0.3)).toBe(0)
  })
})
