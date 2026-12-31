package runnerapi

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"time"

	"elida/internal/approval"
	"elida/internal/session"
	"elida/internal/toolauth"
)

func tools(w http.ResponseWriter, r *http.Request, service toolauth.Service, runner string) {
	runs := service.Runs
	w.Header().Set("Cache-Control", "no-store")
	p := session.RunnerPrincipal{Runner: runner}
	decode := func(dst any) bool {
		return json.UnmarshalRead(http.MaxBytesReader(w, r.Body, toolauth.MaxBody), dst, json.RejectUnknownMembers(true)) == nil
	}
	var reply any
	var err error
	switch {
	case r.Method == "POST" && r.URL.Path == "/v1/tool-turns":
		var q session.ToolTurnRequest
		if !decode(&q) || !q.Valid() {
			http.Error(w, "invalid turn", 400)
			return
		}
		reply, err = runs.ReserveToolTurn(r.Context(), p, q)
	case r.Method == "POST" && r.URL.Path == "/v1/tool-operations/authorize":
		var q toolauth.Request
		if !decode(&q) || !q.Valid() {
			http.Error(w, "invalid operation", 400)
			return
		}
		ids := r.Header.Values(approval.Header)
		if len(ids) > 1 || len(ids) == 1 && ids[0] == "" {
			http.Error(w, "invalid approval", 400)
			return
		}
		var d toolauth.Decision
		d, err = service.Authorize(r.Context(), p, q.Operation, r.Header.Get(approval.Header))
		if err == nil {
			d.Binding = q.Binding()
			reply = d
		}
	case r.Method == "POST" && r.URL.Path == "/v1/tool-operations/mcp-deliver":
		var q session.MCPDelivery
		if len(r.Header.Values(approval.Header)) != 0 || !decode(&q) || !toolauth.ValidOperationID(q.OperationID) {
			http.Error(w, "invalid MCP operation", 400)
			return
		}
		err = runs.AllowMCPDelivery(r.Context(), p, q)
		if err == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	case r.Method == "POST" && (r.URL.Path == "/v1/tool-operations/a2a-watch" || r.URL.Path == "/v1/tool-operations/a2a-deliver"):
		var q session.A2ADispatch
		if len(r.Header.Values(approval.Header)) != 0 || !decode(&q) || !toolauth.ValidOperationID(q.OperationID) {
			http.Error(w, "invalid A2A operation", 400)
			return
		}
		if r.URL.Path == "/v1/tool-operations/a2a-deliver" {
			err = runs.AllowA2ADelivery(r.Context(), p, q)
			if err == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			break
		}
		var revoked <-chan struct{}
		var until time.Time
		revoked, until, err = runs.WatchA2A(r.Context(), p, q)
		if err == nil {
			w.Header().Set("X-Elida-Operation-ID", q.OperationID)
			w.Header().Set("Content-Type", "application/octet-stream")
			if http.NewResponseController(w).Flush() != nil {
				return
			}
			select {
			case <-r.Context().Done():
			case <-revoked:
			case <-time.After(time.Until(until)):
			}
			return
		}
	case r.Method == "POST" && r.URL.Path == "/v1/tool-operations/a2a-transport":
		var report session.A2ATransport
		if len(r.Header.Values(approval.Header)) != 0 || !decode(&report) || !toolauth.ValidOperationID(report.OperationID) {
			http.Error(w, "invalid transport observation", 400)
			return
		}
		err = runs.ObserveA2ATransport(p, report)
		if err == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	case r.Method == "POST" && r.URL.Path == "/v1/tool-operations/a2a-task":
		var update session.A2ATaskUpdate
		if len(r.Header.Values(approval.Header)) != 0 || !decode(&update) || !toolauth.ValidOperationID(update.OperationID) {
			http.Error(w, "invalid task observation", 400)
			return
		}
		err = runs.ObserveA2ATask(p, update)
		if err == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	case r.Method == "POST" && r.URL.Path == "/v1/tool-operations/receipt":
		var receipt toolauth.Receipt
		if !decode(&receipt) || !receipt.ValidRead() && !receipt.ValidDraft() {
			http.Error(w, "invalid receipt", 400)
			return
		}
		err = service.Record(r.Context(), p, receipt)
		if err == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/tool-operations/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/tool-operations/")
		reply, err = service.Lookup(r.Context(), p, id)
		if errors.Is(err, session.ErrToolDenied) {
			http.NotFound(w, r)
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	var challenge *session.ReviewRequired
	switch {
	case errors.As(err, &challenge):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.MarshalWrite(w, map[string]string{"error": "approval_required", "approval_id": challenge.ID})
	case errors.Is(err, approval.ErrFull):
		http.Error(w, "approval queue full", http.StatusTooManyRequests)
	case errors.Is(err, session.ErrToolConflict):
		http.Error(w, "conflict", http.StatusConflict)
	case errors.Is(err, session.ErrToolDenied):
		http.Error(w, "denied", http.StatusForbidden)
	case err != nil:
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, reply)
	}
}
