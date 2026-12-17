import { apiFetch } from './apiFetch'

const SEVERITY_RANK = { info: 1, warning: 2, critical: 3 }

// maxSeverity mirrors the engine's calculateMaxSeverity: the highest
// source-weighted severity among violations that contributed risk. Rows stored
// before the weighted severity was kept fall back to the rule's own.
function maxSeverity(violations) {
  return (violations || [])
    .filter(v => !v.evidence_only)
    .map(v => v.effective_severity || v.severity)
    .reduce((max, sev) => ((SEVERITY_RANK[sev] || 0) > (SEVERITY_RANK[max] || 0) ? sev : max), 'info')
}

// frameworkFamilies returns the distinct framework families (the part of each
// tag before ":", such as "owasp-llm-2026") the violations are tagged with.
export function frameworkFamilies(violations) {
  const families = new Set()
  for (const v of violations || []) {
    for (const tag of v.frameworks || []) {
      const i = tag.indexOf(':')
      if (i > 0) families.add(tag.slice(0, i))
    }
  }
  return [...families]
}

// mergeFlagged combines the engine's live flagged sessions with flagged
// sessions from the last 24 hours of history. The engine forgets a flagged
// session when it ends, so without history every flag left this page five
// idle minutes after its session. A session in both is shown once, live.
export function mergeFlagged(live, history) {
  const seen = new Set(live.map(f => f.session_id))
  const ended = (history || [])
    .filter(s => !seen.has(s.id) && (s.violations || []).length > 0)
    .map(s => ({ session_id: s.id, violations: s.violations, max_severity: maxSeverity(s.violations), ended: true }))
  return [...live, ...ended]
}

// fetchFlaggedSessions returns the flagged sessions the Flagged page and the
// dashboard show: live ones plus the last 24 hours of history. It returns
// null when the live list could not be read.
export async function fetchFlaggedSessions() {
  const since = new Date(Date.now() - 24 * 3600 * 1000).toISOString()
  const [liveRes, historyRes] = await Promise.all([
    apiFetch('/control/flagged'),
    // History may be disabled (503); the live list still counts.
    apiFetch('/control/history?flagged=true&limit=100&since=' + encodeURIComponent(since)).catch(() => null),
  ])
  if (!liveRes.ok) return null
  const live = (await liveRes.json()).flagged || []
  const history = historyRes && historyRes.ok ? ((await historyRes.json()).sessions || []) : []
  return mergeFlagged(live, history)
}
