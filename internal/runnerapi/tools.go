package runnerapi

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"

	"elida/internal/session"
	"elida/internal/toolauth"
)

func tools(w http.ResponseWriter, r *http.Request, runs *session.AgentRuns, runner string) {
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
		service := toolauth.Service{Runs: runs}
		var d toolauth.Decision
		d, err = service.Authorize(r.Context(), p, q.Operation)
		if err == nil {
			d.Binding = q.Binding()
			reply = d
		}
	case r.Method == "POST" && r.URL.Path == "/v1/tool-operations/receipt":
		var receipt toolauth.Receipt
		if !decode(&receipt) || !toolauth.ValidOperationID(receipt.OperationID) || (receipt.Outcome != "succeeded" && receipt.Outcome != "failed") {
			http.Error(w, "invalid receipt", 400)
			return
		}
		err = runs.RecordRead(p, receipt.OperationID, receipt.Outcome)
		if err == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/tool-operations/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/tool-operations/")
		state, ok := runs.ReadState(p, id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		reply = toolauth.Receipt{OperationID: id, Outcome: state}
	default:
		http.NotFound(w, r)
		return
	}
	switch {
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
