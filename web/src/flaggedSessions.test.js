import { describe, it, expect } from 'vitest'
import { mergeFlagged } from './flaggedSessions'

// An ended session's severity is worked out here from its stored violations.
// It must match what the engine reported while the session was live.
describe('mergeFlagged severity of ended sessions', () => {
  const severityOf = (violations) => mergeFlagged([], [{ id: 's', violations }])[0].max_severity

  it('uses the source-weighted severity when history has it', () => {
    expect(severityOf([{ rule_name: 'network_exfiltration', severity: 'warning', effective_severity: 'info' }])).toBe('info')
  })

  it('falls back to the rule severity on rows stored before the weighted one', () => {
    expect(severityOf([{ rule_name: 'secret_in_request', severity: 'critical' }])).toBe('critical')
  })

  it('ignores evidence-only violations, as the engine does', () => {
    expect(severityOf([
      { rule_name: 'injection_elevated', severity: 'critical', evidence_only: true },
      { rule_name: 'prompt_injection_ignore', severity: 'warning', effective_severity: 'warning' },
    ])).toBe('warning')
  })

  it('takes the highest weighted severity across violations', () => {
    expect(severityOf([
      { severity: 'warning', effective_severity: 'info' },
      { severity: 'critical', effective_severity: 'critical' },
    ])).toBe('critical')
  })
})
