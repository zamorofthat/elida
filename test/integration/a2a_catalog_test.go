//go:build darwin || linux

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/a2a"
	"elida/internal/cli"
	"elida/internal/session"
	"elida/internal/storage"
	"elida/internal/toolauth"
	"elida/internal/toolrunner"
)

func TestA2AManagedDelegation(t *testing.T) {
	for _, mode := range []string{"allow", "policy-denial", "approved", "parent-kill", "audit-failure", "dispatch-write-failure", "policy-at-intent", "transport-write-failure", "lost-response", "remote-unknown", "card-change", "lost-grant", "task", "task-write-failure", "task-recovery", "kill-at-card", "kill-at-reply", "kill-stalled", "stream", "stream-kill", "stream-timeout"} {
		t.Run(mode, func(t *testing.T) { exerciseDelegation(t, mode) })
	}
}

func exerciseDelegation(t *testing.T, mode string) {
	t.Helper()
	var cards, posts, delivered atomic.Int32
	failTask := mode == "task-write-failure" || mode == "task-recovery"
	kill := make(chan func(), 1)
	stream := strings.HasPrefix(mode, "stream")
	method := "SendMessage"
	if stream {
		method = "SendStreamingMessage"
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Elida-API-Key") != "" || r.Header.Get("X-Session-ID") != "" {
			t.Error("private headers at remote agent")
		}
		if r.Method == "GET" && r.RequestURI == "/.well-known/agent-card.json" {
			cards.Add(1)
			if mode == "kill-at-card" {
				(<-kill)()
			}
			raw := stockCard("https://"+r.Host+"/agent", "JSONRPC", stream)
			if mode == "card-change" {
				raw += " "
			}
			_, _ = io.WriteString(w, raw)
			return
		}
		posts.Add(1)
		var rpc struct {
			ID     string `json:"id"`
			Method string `json:"method"`
		}
		if r.Method != "POST" || r.RequestURI != "/agent" || json.UnmarshalRead(r.Body, &rpc) != nil || rpc.Method != method || rpc.ID == "" {
			t.Error("unexpected remote message")
			return
		}
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, `data: {"jsonrpc":"2.0","id":%q,"result":{"task":{"id":"t","contextId":"c","status":{"state":"TASK_STATE_WORKING"}}}}`+"\n\n", rpc.ID)
			if mode == "stream" {
				for _, state := range []string{"TASK_STATE_WORKING", "TASK_STATE_FAILED"} {
					_, _ = fmt.Fprintf(w, `data: {"jsonrpc":"2.0","id":%q,"result":{"statusUpdate":{"taskId":"t","contextId":"c","status":{"state":%q}}}}`+"\n\n", rpc.ID, state)
				}
				return
			}
		}
		if mode == "kill-stalled" || mode == "stream-kill" || mode == "stream-timeout" {
			if !stream {
				_, _ = io.WriteString(w, `{"jsonrpc":`)
			}
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
				return
			}
			limit := time.Second
			if mode == "stream-timeout" {
				limit = 4 * time.Second
			} else {
				(<-kill)()
			}
			select {
			case <-r.Context().Done():
			case <-time.After(limit):
				t.Error("local dispatch did not drop the stalled stream")
			}
			return
		}
		if mode == "kill-at-reply" {
			(<-kill)()
		}
		if mode == "task" || failTask {
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":{"task":{"id":"private-task","contextId":"private-conversation","status":{"state":"TASK_STATE_COMPLETED"},"artifacts":[{"artifactId":"private","parts":[{"text":"private output"}]}]}}}`, rpc.ID)
			return
		}
		if mode == "lost-response" {
			// The server read and counted the request, but the client receives no headers.
			panic(http.ErrAbortHandler)
		}
		if mode == "remote-unknown" {
			w.WriteHeader(502)
			return
		}
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":{"message":{"messageId":"reply","role":"ROLE_AGENT","parts":[{"mediaType":"application/json","data":{"status":"available"}}]}}}`, rpc.ID)
	}))
	defer srv.Close()
	route, raw := stockPolicy(srv.URL+"/agent", "JSONRPC", stream)
	access := catalogAllow
	switch mode {
	case "policy-denial":
		access = catalogDeny
	case "approved", "parent-kill":
		access = catalogReview
	}
	f := newAgentFixtureWithRoutes(t, "a2a", nil, &route, access)
	f.bind(t, "root", "")
	f.bind(t, "reader", "root")
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	socket := f.cfg.AgentControls.Socket
	if mode == "lost-grant" {
		socket = faultSocket(t, f, "lost_grant")
	}
	runner, err := toolrunner.NewA2AReader(toolrunner.A2AReaderConfig{
		Stream: stream, Socket: socket, Token: f.token, Job: f.ticket.JobID, Node: f.nodes["reader"], Route: route, Roots: roots,
		Policy: func(ctx context.Context) ([]byte, error) {
			if mode == "policy-at-intent" {
				// Withdraw the policy as soon as the watch claim is durable.
				var claimed bool
				if err := f.history.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_events WHERE job_id=? AND kind='a2a_dispatch_intent')`, f.ticket.JobID).Scan(&claimed); err != nil {
					t.Fatal(err)
				}
				if claimed {
					return nil, errors.New("policy withdrawn")
				}
			}
			return []byte(raw), nil
		},
		Deliver: func(status string) {
			if status != "available" {
				t.Error("invalid output")
			}
			delivered.Add(1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.runner["reader"] = runner
	proposal := f.propose(t, "reader", "read")
	op := toolauth.NewA2ARead(proposal.JobID, proposal.NodeID, proposal.TurnID, proposal.CallID, route)
	if mode == "audit-failure" {
		if _, err = f.history.DB().Exec(`CREATE TRIGGER block_grant BEFORE INSERT ON agent_events WHEN NEW.kind='read_authorized' BEGIN SELECT RAISE(ABORT,'offline'); END`); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "transport-write-failure" {
		if _, err = f.history.DB().Exec(`CREATE TRIGGER block_transport BEFORE INSERT ON agent_events WHEN NEW.kind='a2a_transport' BEGIN SELECT RAISE(ABORT,'offline'); END`); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "dispatch-write-failure" {
		if _, err = f.history.DB().Exec(`CREATE TRIGGER block_dispatch BEFORE INSERT ON agent_events WHEN NEW.kind='a2a_dispatch_intent' BEGIN SELECT RAISE(ABORT,'offline'); END`); err != nil {
			t.Fatal(err)
		}
	}
	if failTask {
		if _, err = f.history.DB().Exec(`CREATE TRIGGER block_task BEFORE INSERT ON agent_events WHEN NEW.kind='a2a_task' BEGIN SELECT RAISE(ABORT,'offline'); END`); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "kill-at-card" || mode == "kill-at-reply" || mode == "kill-stalled" || mode == "stream-kill" {
		id := f.current(t, "reader").ID
		kill <- func() {
			if stream {
				until := time.Now().Add(time.Second)
				for {
					_, observationErr := f.runs.A2ATaskStatus(session.RunnerPrincipal{Runner: "local"}, op.OperationID)
					if observationErr == nil {
						break
					}
					if time.Now().After(until) {
						t.Error("missing first stream observation")
						break
					}
					time.Sleep(time.Millisecond)
				}
			}
			if !f.manager.Kill(id) {
				t.Error("revoke reader")
			}
		}
	}
	rec, err := runner.Dispatch(t.Context(), op)
	if access == catalogReview {
		var pending *toolrunner.PendingReview
		reviews := f.queue.List()
		if !errors.As(err, &pending) || len(reviews) != 1 || reviews[0].ToolContext.A2APolicySHA256 != route.PolicySHA256 || cards.Load() != 0 || posts.Load() != 0 {
			t.Fatal("approval gate", err)
		}
		if !f.queue.ReviewAs(reviews[0].ID, "issuer", "oidc:reviewer", true) {
			t.Fatal("approval")
		}
		if mode == "parent-kill" && !f.manager.Kill(f.current(t, "root").ID) {
			t.Fatal("kill")
		}
		rec, err = pending.Retry(t.Context())
	}
	var wantCards, wantPosts, wantSuccess int32
	switch mode {
	case "allow", "approved":
		wantCards, wantPosts, wantSuccess = 1, 1, 1
		if err != nil || rec.Outcome != "succeeded" {
			t.Fatal("confirmed receipt", err)
		}
	case "task", "task-write-failure", "task-recovery":
		wantCards, wantPosts = 1, 1
		observed, lookupErr := f.runs.A2ATaskStatus(session.RunnerPrincipal{Runner: "local"}, op.OperationID)
		if rec.OperationID != op.OperationID || rec.Outcome != "unknown" {
			t.Fatal("task reported as direct delivery")
		}
		if failTask {
			if !errors.Is(err, toolrunner.ErrA2ATaskUnconfirmed) || !errors.Is(lookupErr, session.ErrToolUnavailable) {
				t.Fatal("missing history acknowledged", err, lookupErr)
			}
			if mode == "task-write-failure" {
				break
			}
			var pending *toolrunner.PendingA2AObservation
			if !errors.As(err, &pending) || !errors.Is(pending.Retry(t.Context()), toolrunner.ErrA2ATaskUnconfirmed) {
				t.Fatal("retry falsely confirmed a failed write")
			}
			if _, dropErr := f.history.DB().Exec("DROP TRIGGER block_task"); dropErr != nil {
				t.Fatal(dropErr)
			}
			for i := range 2 {
				if retryErr := pending.Retry(t.Context()); retryErr != nil {
					t.Fatal("task recovery failed", i, retryErr)
				}
			}
			observed, lookupErr = f.runs.A2ATaskStatus(session.RunnerPrincipal{Runner: "local"}, op.OperationID)
		} else if !errors.Is(err, toolrunner.ErrA2ATaskObserved) {
			t.Fatal("task acknowledgement", err)
		}
		if lookupErr != nil || observed.Number != 1 || observed.State != "TASK_STATE_COMPLETED" || len(observed.TaskRef) != 64 || len(observed.ContextRef) != 64 {
			t.Fatal("missing task", err, lookupErr)
		}
		var n int
		err = f.history.DB().QueryRow(`SELECT count(*) FROM agent_events WHERE job_id=? AND parent_id=? AND node_id=? AND operation_id=? AND kind='a2a_task' AND reason=? AND a2a_task_ref=? AND a2a_context_ref=? AND a2a_update=1 AND a2a_policy_sha256=?`, op.JobID, f.nodes["root"], op.NodeID, op.OperationID, string(observed.State), observed.TaskRef, observed.ContextRef, route.PolicySHA256).Scan(&n)
		if err != nil || n != 1 {
			t.Fatal("incorrect task evidence", n, err)
		}
	case "stream", "stream-kill", "stream-timeout":
		wantCards, wantPosts = 1, 1
		wantState, count, wantErr := "TASK_STATE_FAILED", 2, toolrunner.ErrA2ATaskObserved
		if mode != "stream" {
			wantState, count, wantErr = "TASK_STATE_WORKING", 1, toolrunner.ErrA2AUnknown
		}
		if !errors.Is(err, wantErr) || rec.OperationID != op.OperationID || rec.Outcome != "unknown" {
			t.Fatal("stream delivery", err)
		}
		var n, refs int
		var last string
		err = f.history.DB().QueryRow(`SELECT count(*),count(DISTINCT a2a_task_ref),
          max(CASE WHEN a2a_update=? THEN reason END)
          FROM agent_events WHERE job_id=? AND operation_id=? AND kind='a2a_task'`, count, op.JobID, op.OperationID).Scan(&n, &refs, &last)
		if err != nil || n != count || refs != 1 || last != wantState {
			t.Fatal("unknown or repeated stream evidence", n, refs, last, err)
		}
	case "kill-at-reply":
		wantCards, wantPosts = 1, 1
		unknown := errors.Is(err, toolrunner.ErrA2AUnknown) && rec.Outcome == "unknown"
		withheld := err == nil && rec.Outcome == "succeeded" && rec.DeliveryWithheld
		if rec.OperationID != op.OperationID || !unknown && !withheld {
			t.Fatal("delivered or inferred remote cancellation", err)
		}
	case "card-change", "kill-at-card", "dispatch-write-failure", "policy-at-intent":
		wantCards = 1
		if !errors.Is(err, toolrunner.ErrA2ANotSent) {
			t.Fatal("message sent after discovery refusal", err)
		}
	case "transport-write-failure":
		wantCards, wantPosts = 1, 1
		if err != nil || rec.Outcome != "succeeded" || !rec.DeliveryWithheld {
			t.Fatal("released despite missing transport evidence", err)
		}
	case "lost-response", "remote-unknown", "kill-stalled":
		wantCards, wantPosts = 1, 1
		if !errors.Is(err, toolrunner.ErrA2AUnknown) {
			t.Fatal("uncertain response", err)
		}
	case "lost-grant":
		if !errors.Is(err, toolrunner.ErrA2AAuthorizationUnknown) || rec.OperationID != op.OperationID || rec.Outcome != "unknown" {
			t.Fatal("missing grant evidence", err)
		}
	case "audit-failure":
		if !errors.Is(err, session.ErrToolUnavailable) {
			t.Fatal("missing audit", err)
		}
	default:
		if !errors.Is(err, session.ErrToolDenied) {
			t.Fatal("missing denial", err)
		}
	}
	wantGrants := wantCards
	if mode == "lost-grant" {
		wantGrants = 1
	}
	if wantGrants == 1 {
		if _, retryErr := runner.Dispatch(t.Context(), op); retryErr == nil {
			t.Fatal("spent grant reused")
		}
		state, lookupErr := runner.Lookup(t.Context(), op.OperationID)
		if lookupErr != nil || state.OperationID != op.OperationID || state.Outcome != rec.Outcome {
			t.Fatal("lookup disagrees with dispatch", lookupErr)
		}
	}
	if cards.Load() != wantCards || posts.Load() != wantPosts || delivered.Load() != wantSuccess || f.reads.Load() != 0 {
		t.Fatalf("cards %d posts %d delivered %d", cards.Load(), posts.Load(), delivered.Load())
	}
	var intents int32
	err = f.history.DB().QueryRow(`SELECT count(*) FROM agent_events WHERE job_id=? AND operation_id=? AND node_id=? AND parent_id=?
          AND kind='a2a_dispatch_intent' AND a2a_agent=? AND a2a_policy_sha256=? AND a2a_budget_limit=16 AND a2a_budget_used=1`,
		op.JobID, op.OperationID, op.NodeID, f.nodes["root"], route.AgentID, route.PolicySHA256).Scan(&intents)
	wantIntents := wantPosts
	if mode == "policy-at-intent" {
		wantIntents = 1
	}
	if err != nil || intents != wantIntents {
		t.Fatal("dispatch intent count", intents, wantIntents, err)
	}
	var responses, writes int32
	err = f.history.DB().QueryRow(`SELECT count(*) FILTER(WHERE reason='http_response'), count(*) FILTER(WHERE reason='request_written')
        FROM agent_events WHERE job_id=? AND operation_id=? AND kind='a2a_transport'`, op.JobID, op.OperationID).Scan(&responses, &writes)
	wantReports := wantPosts
	if mode == "transport-write-failure" {
		wantReports = 0
	}
	if err != nil || responses+writes != wantReports {
		t.Fatal("transport observation count", responses, writes, wantReports, err)
	}
	switch mode {
	case "lost-response":
		if writes != 1 {
			t.Fatal("inferred remote acknowledgement")
		}
	case "kill-at-reply", "kill-stalled":
		// Revocation can win before headers arrive.
	default:
		if writes != 0 {
			t.Fatal("missing HTTP response evidence")
		}
	}
	var grants, success int32
	err = f.history.DB().QueryRow(`SELECT count(*) FILTER(WHERE kind='read_authorized'), count(*) FILTER(WHERE kind='read_succeeded')
        FROM agent_events WHERE job_id=? AND operation_id=? AND node_id=? AND parent_id=? AND a2a_agent=? AND a2a_policy_sha256=?`, op.JobID, op.OperationID, op.NodeID, f.nodes["root"], route.AgentID, route.PolicySHA256).Scan(&grants, &success)
	wantReceipts := wantSuccess
	if (mode == "kill-at-reply" || mode == "transport-write-failure") && rec.DeliveryWithheld {
		wantReceipts = 1
	}
	if err != nil || grants != wantGrants || success != wantReceipts {
		t.Fatal("persisted grant or result disagrees", grants, success, err)
	}
	audit := f.exportA2A(t)
	var auditedIntents, auditedGrants, auditedDeliveries, auditedTransport, auditedTasks, policyDenials int32
	for _, e := range audit.Events {
		if e.OperationRef != "" && e.OperationRef != session.A2AOperationRef(op.OperationID) {
			t.Fatal("unrelated operation")
		}
		switch e.Kind {
		case "closed":
			if mode == "stream-timeout" {
				t.Fatal("grant deadline closed the session")
			}
		case "read_denied":
			if e.Reason == "a2a_policy_denied" {
				policyDenials++
			}
		case "read_authorized":
			auditedGrants++
		case "a2a_dispatch_intent":
			auditedIntents++
		case "a2a_transport":
			auditedTransport++
		case "a2a_task":
			auditedTasks++
		case "read_succeeded":
			if !e.DeliveryWithheld {
				auditedDeliveries++
			}
		}
	}
	if mode == "policy-denial" {
		state, lookupErr := runner.Lookup(t.Context(), op.OperationID)
		if lookupErr != nil || state.Outcome != "denied" || policyDenials != 1 {
			t.Fatal("missing policy refusal in live lookup or audit", policyDenials, lookupErr)
		}
	} else if policyDenials != 0 {
		t.Fatal("inferred policy refusal")
	}
	var wantTasks int32
	switch mode {
	case "stream":
		wantTasks = 2
	case "task", "task-recovery", "stream-kill", "stream-timeout":
		wantTasks = 1
	}
	if auditedTransport != wantReports || auditedTasks != wantTasks || auditedIntents != wantIntents || auditedGrants != wantGrants || auditedDeliveries != delivered.Load() {
		t.Fatal("operator history and fixture counts disagree")
	}
	if mode == "parent-kill" {
		return
	}
	before := f.primary.Load()
	f.reply.Store("plain")
	w := f.request(t, "sibling", "dev", f.body("sibling", ""), "")
	if grants == 1 {
		if w.Code != 403 || !strings.Contains(w.Body.String(), "sensitive_destination_denied") || f.primary.Load() != before || f.fallback.Load() != 0 {
			t.Fatal("model received protected traffic", w.Code)
		}
	} else if w.Code != 200 || f.primary.Load() != before+1 {
		t.Fatal("unexposed job blocked", w.Code)
	}
}

func stockCard(endpoint, binding string, stream bool) string {
	return fmt.Sprintf(`{"name":"Stock","version":"1","description":"private fixture","capabilities":{"streaming":%t},
            "supportedInterfaces":[{"protocolBinding":%q,"protocolVersion":"1.0","url":%q}],
            "defaultInputModes":["application/json"],"defaultOutputModes":["application/json"],
            "skills":[{"id":"catalog.read","name":"Read","description":"availability","tags":["inventory"]}]}`, stream, binding, endpoint)
}

func stockPolicy(endpoint, binding string, stream bool) (a2a.CatalogRoute, string) {
	expiry := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
	raw := fmt.Sprintf(`{"profile":"catalog.read/v1","agent_id":"stock","enabled":true,"expires_at":%q,"endpoint":%q,"inventory":{"streaming":%t,"binding":%q,"protocol_version":"1.0","card_sha256":"%x","skill_ids":["catalog.read"]}}`, expiry, endpoint, stream, binding, sha256.Sum256([]byte(stockCard(endpoint, binding, stream))))
	route := a2a.CatalogRoute{AgentID: "stock", PolicySHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(raw))), ExpiresAt: expiry}
	return route, raw
}

func (f *agentFixture) exportA2A(t *testing.T) storage.A2AAudit {
	t.Helper()
	var out, diag bytes.Buffer
	handled, code := cli.Main([]string{"a2a", "audit", filepath.Join(f.dir, "events.db"), f.ticket.JobID}, "test", &out, &diag)
	var audit storage.A2AAudit
	for _, raw := range []string{"shared-task", "shared-context", "private-task", "private-conversation", "private output", f.ticket.JobID} {
		if bytes.Contains(out.Bytes(), []byte(raw)) {
			t.Fatal("unredacted identifier or remote data")
		}
	}
	if !handled || code != 0 || diag.Len() != 0 || json.Unmarshal(out.Bytes(), &audit, json.RejectUnknownMembers(true)) != nil {
		t.Fatal("A2A audit export failed", code)
	}
	return audit
}

// The remote reuses both identifiers. Only the authorized operation can
// distinguish which stream ended locally and which task finished remotely.
func TestA2AConcurrentStreamAudit(t *testing.T) {
	var cards, posts, completions, deliveries atomic.Int32
	disconnected := make(chan struct{}, 2)
	complete := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.RequestURI == "/.well-known/agent-card.json" {
			cards.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, stockCard("https://"+r.Host+"/agent", "HTTP+JSON", true))
			return
		}
		if r.Method != "POST" || r.RequestURI != "/agent/message:stream" || r.Header.Get("Accept") != "text/event-stream" {
			t.Error("unexpected agent request")
			return
		}
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		posts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+`{"task":{"id":"shared-task","contextId":"shared-context","status":{"state":"TASK_STATE_WORKING"}}}`+"\n\n")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-r.Context().Done():
			disconnected <- struct{}{}
		case <-complete:
			completions.Add(1)
			_, _ = io.WriteString(w, "data: "+`{"statusUpdate":{"taskId":"shared-task","contextId":"shared-context","status":{"state":"TASK_STATE_COMPLETED"}}}`+"\n\n")
		case <-time.After(5 * time.Second):
			t.Error("stream did not close")
		}
	}))
	defer srv.Close()
	route, raw := stockPolicy(srv.URL+"/agent", "HTTP+JSON", true)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	f := newAgentFixtureWithRoutes(t, "a2a", nil, &route, catalogAllow)
	f.bind(t, "root", "")
	f.bind(t, "reader", "root")
	prepare := func(role string) toolauth.Operation {
		t.Helper()
		runner, err := toolrunner.NewA2AReader(toolrunner.A2AReaderConfig{
			Stream: true, Socket: f.cfg.AgentControls.Socket, Token: f.token, Job: f.ticket.JobID, Node: f.nodes[role], Route: route, Roots: roots,
			Policy:  func(context.Context) ([]byte, error) { return []byte(raw), nil },
			Deliver: func(string) { deliveries.Add(1) },
		})
		if err != nil {
			t.Fatal(err)
		}
		f.runner[role] = runner
		p := f.propose(t, role, "read")
		return toolauth.NewA2ARead(p.JobID, p.NodeID, p.TurnID, p.CallID, route)
	}
	parent, child := prepare("root"), prepare("reader")
	var calls sync.WaitGroup
	defer calls.Wait()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dispatch := func(role string, op toolauth.Operation) <-chan error {
		done := make(chan error, 1)
		calls.Go(func() {
			rec, err := f.runner[role].Dispatch(ctx, op)
			if rec.OperationID != op.OperationID || rec.Outcome != "unknown" {
				t.Error("claimed worker delivery or lost operation")
			}
			done <- err
		})
		return done
	}
	parentDone, childDone := dispatch("root", parent), dispatch("reader", child)
	// Revoke only once both first observations have committed.
	principal := session.RunnerPrincipal{Runner: "local"}
	for _, op := range []toolauth.Operation{parent, child} {
		for {
			if state, err := f.runs.A2ATaskStatus(principal, op.OperationID); err == nil && state.State == "TASK_STATE_WORKING" {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("missing initial task")
			case <-time.After(time.Millisecond):
			}
		}
	}
	if !f.manager.Kill(f.current(t, "reader").ID) {
		t.Fatal("kill reader")
	}
	select {
	case <-disconnected:
	case <-ctx.Done():
		t.Fatal("missing stream disconnect")
	}
	close(complete)
	childErr, parentErr := <-childDone, <-parentDone
	if !errors.Is(childErr, toolrunner.ErrA2AUnknown) || !errors.Is(parentErr, toolrunner.ErrA2ATaskObserved) {
		t.Fatal("incorrect stream outcome", childErr, parentErr)
	}
	if cards.Load() != 2 || posts.Load() != 2 || completions.Load() != 1 || deliveries.Load() != 0 {
		t.Fatal("unexpected remote requests or worker delivery")
	}
	audit := f.exportA2A(t)
	states := make(map[string][]storage.A2AAuditEvent)
	var grants, sent, responses int32
	var closed []storage.A2AAuditEvent
	for _, event := range audit.Events {
		switch event.Kind {
		case "closed":
			closed = append(closed, event)
		case "read_authorized":
			grants++
		case "a2a_dispatch_intent":
			sent++
		case "a2a_transport":
			if event.Reason == session.A2AHTTPResponse {
				responses++
			}
		case "a2a_task":
			states[event.OperationRef] = append(states[event.OperationRef], event)
		case "read_succeeded", "read_failed":
			t.Fatal("inferred a terminal receipt")
		}
	}
	p, c := states[session.A2AOperationRef(parent.OperationID)], states[session.A2AOperationRef(child.OperationID)]
	if audit.MissingSequences != 0 || grants != posts.Load() || sent != posts.Load() || responses != posts.Load() || len(states) != 2 || len(p) != 2 || len(c) != 1 {
		t.Fatal("export disagrees with independent counters")
	}
	if len(closed) != 1 || closed[0].Link != c[0].Link || closed[0].Reason != "killed" || closed[0].Budget.Used != 2 {
		t.Fatal("wrong branch or budget at revocation")
	}
	if p[0].Reason != "TASK_STATE_WORKING" || p[1].Reason != "TASK_STATE_COMPLETED" || c[0].Reason != "TASK_STATE_WORKING" ||
		p[0].TaskRef == c[0].TaskRef || p[0].ContextRef == c[0].ContextRef || c[0].Link.ParentRef != p[0].Link.NodeRef {
		t.Fatal("crossed stream identities or claimed remote cancellation")
	}
}
