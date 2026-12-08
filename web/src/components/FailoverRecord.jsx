// FailoverRecord shows each time a session moved to another backend, why,
// and whether its traffic is translated from there on, plus what
// translation left out. Used by the live session detail and by the History
// page's session details, which read the same fields from the saved record.
export function FailoverRecord({ events, dropped }) {
  const failoverEvents = events || []
  const leftOut = Object.entries(dropped || {}).sort((a, b) => b[1] - a[1])
  return (
    <>
      {failoverEvents.length > 0 && (
        <div class="detail-failover-events">
          {failoverEvents.map((ev, i) => (
            <div key={i} class="detail-failover-event">
              <span class="detail-failover-time">{new Date(ev.time).toLocaleTimeString()}</span>
              <span class="mono">{ev.from} {'→'} {ev.to}</span>
              <span class="detail-failover-reason">{(ev.reason || '').replace(/_/g, ' ')}</span>
              {ev.translated && (
                <span class="detail-failover-translated" title="This backend speaks another API: requests and replies are translated">translated</span>
              )}
            </div>
          ))}
        </div>
      )}
      {leftOut.length > 0 && (
        <div class="detail-failover-dropped">
          Left out in translation:{' '}
          {leftOut.map(([kind, n]) => `${kind} × ${n}`).join(', ')}
        </div>
      )}
    </>
  )
}
