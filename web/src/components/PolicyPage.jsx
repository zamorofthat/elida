import { useState, useEffect, useRef } from 'preact/hooks'
import { apiFetch } from '../apiFetch'
import { truncateId } from '../utils'
import { SeverityBadge } from './shared/Badge'

function ExpandableSnippet({ text }) {
  const [expanded, setExpanded] = useState(false)
  const isLong = text.length > 60
  return (
    <code
      class={`policy-violation-snippet ${isLong ? 'clickable' : ''} ${expanded ? 'expanded' : ''}`}
      onClick={isLong ? () => setExpanded(!expanded) : undefined}
      title={isLong && !expanded ? 'Click to expand' : undefined}
    >
      {expanded || !isLong ? text : text.slice(0, 60) + '…'}
    </code>
  )
}

// ---------------------------------------------------------------------------
// Policy Page
// ---------------------------------------------------------------------------

// correlationSummary picks the policy correlation counters shown on the
// card; null when policy correlation is off (the key is absent).
export function correlationSummary(flaggedStats) {
  const c = flaggedStats && flaggedStats.correlation
  if (!c) return null
  return {
    sessions: c.sessions || 0, matches_recorded: c.matches_recorded || 0, events_queued: c.events_queued || 0,
    events_observed: c.events_observed || 0, sessions_evicted: c.sessions_evicted || 0, history_evicted: c.history_evicted || 0,
    tool_batches_dropped: c.tool_batches_dropped || 0,
  }
}

const SEVERITY_RANK = { info: 1, warning: 2, critical: 3 }

function maxSeverity(violations) {
  return (violations || []).reduce(
    (max, v) => ((SEVERITY_RANK[v.severity] || 0) > (SEVERITY_RANK[max] || 0) ? v.severity : max), '')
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

export function PolicyPage() {
  const [config, setConfig] = useState(null)
  const [flaggedStats, setFlaggedStats] = useState({})
  const [flagged, setFlagged] = useState([])
  const timerRef = useRef(null)

  const fetchAll = async () => {
    try {
      const since = new Date(Date.now() - 24 * 3600 * 1000).toISOString()
      const [cfgRes, statsRes, flaggedRes, historyRes] = await Promise.all([
        apiFetch('/control/policy'),
        apiFetch('/control/flagged/stats'),
        apiFetch('/control/flagged'),
        // History may be disabled (503); the live list still renders.
        apiFetch('/control/history?flagged=true&limit=100&since=' + encodeURIComponent(since)).catch(() => null),
      ])

      if (cfgRes.ok) setConfig(await cfgRes.json())
      if (statsRes.ok) setFlaggedStats(await statsRes.json())
      if (flaggedRes.ok) {
        const data = await flaggedRes.json()
        const history = historyRes && historyRes.ok ? ((await historyRes.json()).sessions || []) : []
        setFlagged(mergeFlagged(data.flagged || [], history))
      }
    } catch (err) {
      console.error('Policy fetch error:', err)
    }
  }

  useEffect(() => {
    fetchAll()
    timerRef.current = setInterval(() => {
      if (!document.hidden) fetchAll()
    }, 10000)
    return () => clearInterval(timerRef.current)
  }, [])

  // Collect all violations across flagged sessions, sorted by time desc
  const allViolations = []
  flagged.forEach(f => {
    (f.violations || []).forEach(v => {
      allViolations.push({ ...v, session_id: f.session_id })
    })
  })
  allViolations.sort((a, b) => new Date(b.timestamp) - new Date(a.timestamp))
  const recentViolations = allViolations.slice(0, 50)

  // Count violations per rule for the rules table
  const violationCounts = {}
  allViolations.forEach(v => {
    violationCounts[v.rule_name] = (violationCounts[v.rule_name] || 0) + 1
  })

  // Live and ended flagged sessions (last 24 hours), as listed below.
  const criticalCount = flagged.filter(f => f.max_severity === 'critical').length

  const rules = config?.rules || []
  const mode = config?.mode || 'unknown'
  const riskLadder = config?.risk_ladder || {}

  return (
    <div class="policy-page">

      {/* Preset card */}
      <div class="policy-preset-row">
        <div class="policy-preset-card">
          <div class="policy-preset-label">Policy Mode</div>
          <div class={'policy-preset-value' + (mode === 'enforce' ? ' enforce' : ' audit')}>
            {mode}
          </div>
        </div>
        <div class="policy-preset-card">
          <div class="policy-preset-label">Rules Loaded</div>
          <div class="policy-preset-value">{rules.length}</div>
        </div>
        <div class="policy-preset-card">
          <div class="policy-preset-label">Risk Ladder</div>
          <div class="policy-preset-value">
            {riskLadder.enabled ? 'Enabled' : 'Disabled'}
          </div>
        </div>
        <div class="policy-preset-card">
          <div class="policy-preset-label">Flagged Sessions</div>
          <div class="policy-preset-value">
            {flagged.length}
            {criticalCount > 0 && (
              <span class="policy-critical-count"> ({criticalCount} critical)</span>
            )}
          </div>
        </div>
        {correlationSummary(flaggedStats) && (() => {
          const c = correlationSummary(flaggedStats)
          return (
            <div class="policy-preset-card policy-correlation-card">
              <div class="policy-preset-label">Correlation</div>
              <div class="policy-preset-value">{c.matches_recorded}</div>
              <div class="policy-rule-desc">
                {c.sessions} sessions · {c.events_queued} events queued · {c.events_observed} observed · {c.sessions_evicted + c.history_evicted} evicted · {c.tool_batches_dropped} tool batch{c.tool_batches_dropped === 1 ? '' : 'es'} dropped
              </div>
            </div>
          )
        })()}
      </div>

      {/* Rules table */}
      <div class="policy-panel">
        <div class="policy-panel-header">
          <span class="policy-panel-title">Policy Rules</span>
          <span class="policy-panel-count">{rules.length} rules</span>
        </div>
        {rules.length === 0 ? (
          <div class="policy-empty">No rules configured</div>
        ) : (
          <div class="policy-rules-table-wrap">
            <table class="policy-rules-table">
              <thead>
                <tr>
                  <th>Rule</th>
                  <th>Type</th>
                  <th>Target</th>
                  <th>Severity</th>
                  <th>Action</th>
                  <th>Matches</th>
                </tr>
              </thead>
              <tbody>
                {rules.map((rule, i) => {
                  const matches = violationCounts[rule.name] || 0
                  return (
                    <tr key={i} class={matches > 0 ? 'policy-rule-matched' : ''}>
                      <td>
                        <div class="policy-rule-name">{rule.name}</div>
                        {rule.description && (
                          <div class="policy-rule-desc">{rule.description}</div>
                        )}
                      </td>
                      <td class="mono">{rule.type}</td>
                      <td class="mono">{rule.target || 'both'}</td>
                      <td><SeverityBadge severity={rule.severity} /></td>
                      <td>
                        <span class={'policy-action-badge action-' + (rule.action || 'flag')}>
                          {rule.action || 'flag'}
                        </span>
                      </td>
                      <td>
                        {matches > 0 ? (
                          <span class="policy-match-count">{matches}</span>
                        ) : (
                          <span class="policy-no-matches">{'\u2014'}</span>
                        )}
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>

      {/* Recent violations */}
      <div class="policy-panel">
        <div class="policy-panel-header">
          <span class="policy-panel-title">Recent Violations</span>
          <span class="policy-panel-count">{allViolations.length} total</span>
        </div>
        {recentViolations.length === 0 ? (
          <div class="policy-empty">No violations recorded</div>
        ) : (
          <div class="policy-violations-list">
            {recentViolations.map((v, i) => (
              <div key={i} class="policy-violation-row">
                <span class="policy-violation-time">
                  {v.timestamp ? new Date(v.timestamp).toLocaleTimeString() : ''}
                </span>
                <span class="mono policy-violation-session">{truncateId(v.session_id)}</span>
                <SeverityBadge severity={v.severity} />
                <span class="policy-violation-rule">{v.rule_name}</span>
                {v.matched_text && (
                  <ExpandableSnippet text={v.matched_text} />
                )}
              </div>
            ))}
          </div>
        )}
      </div>
    </div>
  )
}
