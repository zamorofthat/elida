import { useState, useEffect, useRef } from 'preact/hooks'
import { apiFetch } from '../apiFetch'
import { killSessionRequest } from '../killSession'
import { fetchFlaggedSessions, frameworkFamilies } from '../flaggedSessions'
import { SearchInput } from './shared/SearchInput'
import { IconEmpty } from './shared/Icons'
import { SessionRow } from './SessionRow'
import { SessionDetailModal } from './SessionDetailModal'

export function SessionsPage() {
  const [sessions, setSessions] = useState([])
  // session id -> highest severity flagged, for live and ended sessions alike
  const [flagSeverity, setFlagSeverity] = useState({})
  const [search, setSearch] = useState('')
  const [filter, setFilter] = useState('all') // all | live | flagged
  // session id -> framework families its violations are tagged with
  const [flagFrameworks, setFlagFrameworks] = useState({})
  const [framework, setFramework] = useState('') // '' = any framework
  const [detailSession, setDetailSession] = useState(null)
  const timerRef = useRef(null)

  const fetchSessions = async () => {
    try {
      // The engine forgets a session's risk score when the session ends, so
      // flags also come from history: the same list the Flagged page shows.
      const [res, flagged] = await Promise.all([
        apiFetch('/control/sessions'),
        fetchFlaggedSessions().catch(() => null),
      ])
      const data = await res.json()
      setSessions(data.sessions || [])
      if (flagged) {
        setFlagSeverity(Object.fromEntries(flagged.map(f => [f.session_id, f.max_severity])))
        setFlagFrameworks(Object.fromEntries(flagged.map(f => [f.session_id, frameworkFamilies(f.violations)])))
      }
    } catch (err) {
      console.error('Failed to fetch sessions:', err)
    }
  }

  useEffect(() => {
    fetchSessions()
    timerRef.current = setInterval(() => {
      if (!document.hidden) fetchSessions()
    }, 5000)
    return () => clearInterval(timerRef.current)
  }, [])

  // The kill control shows a failure next to the button, so this rejects.
  const killSession = async (id, block) => {
    await killSessionRequest(id, block)
    fetchSessions()
  }

  // Filter and search
  let filtered = sessions
  if (filter === 'live') {
    filtered = filtered.filter(s => s.state === 'active')
  } else if (filter === 'flagged') {
    filtered = filtered.filter(s => (s.risk_score || 0) > 0 || s.id in flagSeverity)
    if (framework) {
      filtered = filtered.filter(s => (flagFrameworks[s.id] || []).includes(framework))
    }
  }

  if (search) {
    const term = search.toLowerCase()
    filtered = filtered.filter(s =>
      s.id?.toLowerCase().includes(term) ||
      s.client_addr?.toLowerCase().includes(term) ||
      s.state?.toLowerCase().includes(term) ||
      s.backend?.toLowerCase().includes(term) ||
      (s.backends_used && Object.keys(s.backends_used).some(b => b.toLowerCase().includes(term)))
    )
  }

  // Sort: active sessions pinned to top, then by start_time desc
  const sorted = [...filtered].sort((a, b) => {
    if (a.state === 'active' && b.state !== 'active') return -1
    if (a.state !== 'active' && b.state === 'active') return 1
    const ta = a.start_time ? new Date(a.start_time).getTime() : 0
    const tb = b.start_time ? new Date(b.start_time).getTime() : 0
    return tb - ta
  })

  const filters = [
    { id: 'all', label: 'All' },
    { id: 'live', label: 'Live' },
    { id: 'flagged', label: 'Flagged' },
  ]

  // Framework families a flagged session can be filtered by; the keys are
  // the tag prefixes in internal/framework.
  const frameworkFilters = [
    { id: '', label: 'Any' },
    { id: 'owasp-llm-2026', label: 'OWASP LLM' },
    { id: 'owasp-agentic-2026', label: 'OWASP Agentic' },
    { id: 'owasp-mcp-2025', label: 'OWASP MCP' },
    { id: 'mitre-atlas', label: 'MITRE ATLAS' },
  ]

  return (
    <div>
      <div class="sessions-toolbar">
        <div class="sessions-filters">
          {filters.map(f => (
            <button
              key={f.id}
              class={'filter-chip' + (filter === f.id ? ' active' : '')}
              onClick={() => setFilter(f.id)}
            >
              {f.label}
            </button>
          ))}
        </div>
        <SearchInput value={search} onChange={setSearch} placeholder="Search sessions..." />
      </div>
      {filter === 'flagged' && (
        <div class="sessions-filters sessions-framework-filters" aria-label="Framework">
          {frameworkFilters.map(f => (
            <button
              key={f.id || 'any'}
              class={'filter-chip' + (framework === f.id ? ' active' : '')}
              onClick={() => setFramework(f.id)}
            >
              {f.label}
            </button>
          ))}
        </div>
      )}

      <div class="sessions-list">
        {sorted.length === 0 ? (
          <div class="empty-state">
            <IconEmpty />
            <p>{search ? 'No matching sessions' : 'No sessions'}</p>
          </div>
        ) : (
          sorted.map(s => (
            <SessionRow key={s.id} session={s} flagSeverity={flagSeverity[s.id]} onKill={killSession} onViewDetail={setDetailSession} />
          ))
        )}
      </div>

      {detailSession && (
        <SessionDetailModal
          session={detailSession}
          onClose={() => setDetailSession(null)}
          onKill={async (id, block) => { await killSession(id, block); setDetailSession(null); }}
        />
      )}
    </div>
  )
}
