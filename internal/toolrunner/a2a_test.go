package toolrunner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/a2a"
	"elida/internal/session"
	"elida/internal/toolauth"
)

func TestA2AReadCannotUseLocalRunner(t *testing.T) {
	job, node := "ar_"+rand.Text(), session.NodeID(rand.Text())
	route := a2a.CatalogRoute{AgentID: "stock", PolicySHA256: strings.Repeat("a", 64), ExpiresAt: time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)}
	op := toolauth.NewA2ARead(job, node, rand.Text(), "call", route)
	r := New("unused", "secret", job, node, func(context.Context, string) error {
		t.Fatal("reached local adapter")
		return nil
	})
	r.client.Transport = runnerTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("requested grant on local runner")
		return nil, session.ErrToolDenied
	})
	if _, err := r.Dispatch(t.Context(), op); !op.Valid() || !errors.Is(err, session.ErrToolDenied) {
		t.Fatal(err)
	}
}

func TestA2AReaderRequirements(t *testing.T) {
	cfg := A2AReaderConfig{Socket: "unused", Token: "secret", Job: "ar_" + rand.Text(), Node: session.NodeID(rand.Text()),
		Route:  a2a.CatalogRoute{AgentID: "stock", PolicySHA256: strings.Repeat("a", 64), ExpiresAt: time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)},
		Policy: func(context.Context) ([]byte, error) { t.Fatal("constructor requested policy"); return nil, nil }, Deliver: func(string) { t.Fatal("constructor delivered output") }}
	for _, edit := range []func(*A2AReaderConfig){
		func(c *A2AReaderConfig) { c.Policy = nil },
		func(c *A2AReaderConfig) { c.Deliver = nil },
		func(c *A2AReaderConfig) { c.Token = "" },
		func(c *A2AReaderConfig) {
			c.Route.ExpiresAt = time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
		},
	} {
		bad := cfg
		edit(&bad)
		if r, err := NewA2AReader(bad); r != nil || !errors.Is(err, session.ErrToolDenied) {
			t.Fatal("invalid A2A adapter", err)
		}
	}
}

func TestA2ATaskEnvelope(t *testing.T) {
	const valid = `{"task":{"id":"t","status":{"state":"TASK_STATE_SUBMITTED"}}}`
	got, err := catalogReply([]byte(valid), "HTTP+JSON", "local")
	if err != nil || got.task == nil || got.task.id != "t" || got.task.contextID != "" || got.status != "" {
		t.Fatal("initial task without context", err)
	}
	for _, body := range []string{
		`{}`, `{"task":null}`, `{"message":null,` + valid[1:],
		`{"task":{"id":"t","status":{"state":"TASK_STATE_UNSPECIFIED"}}}`,
		`{"task":{"id":"t","status":{"state":"TASK_STATE_COMPLETED","state":"TASK_STATE_WORKING"}}}`,
		`{"task":{"id":"t","contextId":null,"status":{"state":"TASK_STATE_WORKING"}}}`,
		`{"task":{"id":"t","contextId":"","status":{"state":"TASK_STATE_WORKING"}}}`,
		`{"task":{"id":"t","contextId":42,"status":{"state":"TASK_STATE_WORKING"}}}`,
		`{"task":{"id":"t","operation_id":"other","status":{"state":"TASK_STATE_WORKING"}}}`,
		`{"task":{"id":"t","status":{"state":"TASK_STATE_WORKING"}},"task":null}`,
	} {
		if result, err := catalogReply([]byte(body), "HTTP+JSON", "local"); !errors.Is(err, ErrA2AUnknown) || result.task != nil || result.status != "" {
			t.Fatalf("accepted %s", body)
		}
	}
	rpc := `{"jsonrpc":"2.0","id":"unrelated","result":` + valid + `}`
	if _, err := catalogReply([]byte(rpc), "JSONRPC", "local"); !errors.Is(err, ErrA2AUnknown) {
		t.Fatal("unrelated RPC reply")
	}
}

func TestEmptyObservationCannotReport(t *testing.T) {
	for _, pending := range []*PendingA2AObservation{nil, {}} {
		if !errors.Is(pending.Retry(t.Context()), ErrA2ATaskUnconfirmed) {
			t.Fatal("accepted empty observation")
		}
	}
}

func TestA2ACatalogAdapter(t *testing.T) {
	for _, binding := range []string{"HTTP+JSON", "JSONRPC"} {
		for _, mode := range []string{"allow", "deny", "wrong-route", "lost-grant", "expired-grant", "identity-change", "policy-drift", "card-drift", "revoked-during-discovery", "revoked-during-watch", "review", "review-drift", "wrong-id", "wrong-status", "wrong-decision", "policy-unavailable", "task", "task-accepted", "task-unconfirmed", "watch-rejected", "wrong-watch", "delivery-rejected", "transport-rejected", "stream", "stream-disconnect", "stream-unconfirmed", "stream-off", "stream-unsupported", "mixed", "task-null", "extra", "oversize", "redirect", "error", "lost-receipt"} {
			t.Run(binding+"/"+mode, func(t *testing.T) {
				runA2ACatalog(t, binding, mode)
			})
		}
	}
}

func runA2ACatalog(t *testing.T, binding, mode string) {
	t.Helper()
	var cards, posts, forbidden, decisions, receipts, deliveries atomic.Int32
	stream := strings.HasPrefix(mode, "stream") && mode != "stream-off"
	supported := strings.HasPrefix(mode, "stream") && mode != "stream-unsupported"
	var observations, reports atomic.Int32
	var dropped atomic.Pointer[session.A2ATaskUpdate]
	var dropAt int32
	switch mode {
	case "task-unconfirmed":
		dropAt = 1
	case "stream-unconfirmed":
		dropAt = 2
	}
	var revoked atomic.Bool
	bad := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forbidden.Add(1) }))
	defer bad.Close()
	card := func(endpoint string) string {
		return fmt.Sprintf(`{"name":"Catalog","description":"private","version":"1","supportedInterfaces":[{"url":%q,"protocolBinding":%q,"protocolVersion":"1.0"}],"capabilities":{"streaming":%t},"defaultInputModes":["application/json"],"defaultOutputModes":["application/json"],"skills":[{"id":"catalog.read","name":"Read","description":"stock","tags":["inventory"]}]}`, endpoint, binding, supported)
	}
	endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("credential leaked")
		}
		if r.Method == "GET" && r.RequestURI == "/.well-known/agent-card.json" {
			cards.Add(1)
			if mode == "revoked-during-discovery" {
				revoked.Store(true)
			}
			body := card("https://" + r.Host + "/catalog")
			if mode == "card-drift" {
				body += " "
			}
			_, _ = io.WriteString(w, body)
			return
		}
		posts.Add(1)
		replyCatalog(t, w, r, binding, mode, bad.URL)
	}))
	defer endpoint.Close()
	target := endpoint.URL + "/catalog"
	expiry := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
	raw := fmt.Sprintf(`{"profile":"catalog.read/v1","agent_id":"stock","enabled":true,"expires_at":%q,"endpoint":%q,"inventory":{"streaming":%t,"binding":%q,"protocol_version":"1.0","card_sha256":"%x","skill_ids":["catalog.read"]}}`, expiry, target, supported, binding, sha256.Sum256([]byte(card(target))))
	route := a2a.CatalogRoute{AgentID: "stock", PolicySHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(raw))), ExpiresAt: expiry}
	if mode == "identity-change" {
		route.AgentID = "another"
	}
	turn := rand.Text()
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Error("missing runner credential")
		}
		switch r.URL.Path {
		case "/v1/tool-turns":
			var req session.ToolTurnRequest
			if json.UnmarshalRead(r.Body, &req) != nil || req.A2A != route || !req.MCP.IsZero() {
				t.Error("wrong reservation")
			}
			_ = json.MarshalWrite(w, session.ToolTurnGrant{TurnID: turn, ExpiresAt: time.Now().Add(time.Second)})
		case "/v1/tool-operations/authorize":
			n := decisions.Add(1)
			if mode == "deny" {
				w.WriteHeader(403)
				return
			}
			if mode == "lost-grant" {
				w.WriteHeader(502)
				return
			}
			if strings.HasPrefix(mode, "review") && n == 1 {
				w.WriteHeader(403)
				_, _ = fmt.Fprintf(w, `{"error":"approval_required","approval_id":%q}`, rand.Text())
				return
			}
			var req toolauth.Request
			if json.UnmarshalRead(r.Body, &req) != nil || req.Operation.A2A != route {
				t.Error("lost operation binding")
			}
			if mode == "wrong-decision" {
				req.Nonce = rand.Text()
			}
			until := time.Now().Add(time.Second)
			if mode == "expired-grant" {
				until = time.Now().Add(-time.Second)
			}
			_ = json.MarshalWrite(w, toolauth.Decision{OperationID: req.Operation.OperationID, NodeID: req.Operation.NodeID, Decision: "allow", Binding: req.Binding(), ExpiresAt: until})
		case "/v1/tool-operations/a2a-watch":
			var q session.A2ADispatch
			if json.UnmarshalRead(r.Body, &q, json.RejectUnknownMembers(true)) != nil || !toolauth.ValidOperationID(q.OperationID) || q.Route != route {
				t.Error("watch binding")
			}
			if mode == "revoked-during-watch" {
				revoked.Store(true)
			}
			if mode == "watch-rejected" {
				w.WriteHeader(403)
				return
			}
			if mode == "wrong-watch" {
				q.OperationID = "other"
			}
			w.Header().Set("X-Elida-Operation-ID", q.OperationID)
			if http.NewResponseController(w).Flush() == nil {
				<-r.Context().Done()
			}
		case "/v1/tool-operations/a2a-transport":
			var q session.A2ATransport
			if r.Method != "POST" || json.UnmarshalRead(r.Body, &q, json.RejectUnknownMembers(true)) != nil || !toolauth.ValidOperationID(q.OperationID) || q.NodeID == "" || q.Route != route || q.Observation != "http_response" {
				t.Error("transport report")
			}
			reports.Add(1)
			if mode == "transport-rejected" {
				w.WriteHeader(503)
				return
			}
			w.WriteHeader(204)
		case "/v1/tool-operations/a2a-deliver":
			if mode == "transport-rejected" {
				t.Error("delivery check after failed transport audit")
			}
			if mode == "delivery-rejected" {
				w.WriteHeader(403)
				return
			}
			w.WriteHeader(204)
		case "/v1/tool-operations/a2a-task":
			attempt := observations.Add(1)
			number := attempt
			if dropAt != 0 && attempt > dropAt {
				number = dropAt
			}
			wantState := a2a.TaskState("TASK_STATE_WORKING")
			if number == 2 {
				wantState = "TASK_STATE_COMPLETED"
			}
			var q session.A2ATaskUpdate
			if r.Method != "POST" || json.UnmarshalRead(r.Body, &q, json.RejectUnknownMembers(true)) != nil || !toolauth.ValidOperationID(q.OperationID) || q.NodeID == "" || q.Route != route || q.TaskID != "private-task" || q.ContextID != "private-context" || q.State != wantState || int64(q.Number) != int64(number) {
				t.Error("lost task identity")
			}
			if attempt == dropAt {
				dropped.Store(&q)
				panic(http.ErrAbortHandler)
			}
			if first := dropped.Load(); first != nil && *first != q {
				t.Error("retried a different observation")
			}
			w.WriteHeader(204)
		case "/v1/tool-operations/receipt":
			receipts.Add(1)
			if mode == "lost-receipt" {
				w.WriteHeader(502)
				return
			}
			w.WriteHeader(204)
		default:
			t.Error("unexpected control request")
		}
	}))
	defer admin.Close()
	pool := x509.NewCertPool()
	pool.AddCert(endpoint.Certificate())
	pool.AddCert(bad.Certificate())
	job, node := "ar_"+rand.Text(), session.NodeID(rand.Text())
	cfg := A2AReaderConfig{Stream: stream, Socket: "unused", Token: "secret", Job: job, Node: node, Route: route, Roots: pool,
		Policy: func(context.Context) ([]byte, error) {
			if mode == "policy-unavailable" {
				return nil, errors.New("unavailable")
			}
			if mode == "policy-drift" || revoked.Load() {
				return []byte(strings.Replace(raw, target, bad.URL, 1)), nil
			}
			return []byte(raw), nil
		}, Deliver: func(status string) {
			if status != "available" {
				t.Error("unexpected output")
			}
			deliveries.Add(1)
		}}
	r, err := NewA2AReader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.base = admin.URL
	r.client.Transport = admin.Client().Transport
	grant, err := r.Reserve(t.Context(), "/v1/messages", []byte("private prompt"))
	if err != nil {
		t.Fatal(err)
	}
	op := toolauth.NewA2ARead(job, node, grant.TurnID, "call", route)
	if mode == "wrong-route" {
		op.A2A.AgentID = "other"
	}
	rec, err := r.Dispatch(t.Context(), op)
	if strings.HasPrefix(mode, "review") {
		var pending *PendingReview
		if !errors.As(err, &pending) || posts.Load() != 0 {
			t.Fatal("review bypass", err)
		}
		if mode == "review-drift" {
			revoked.Store(true)
		}
		rec, err = pending.Retry(t.Context())
	}
	if reports.Load() != posts.Load() {
		t.Fatal("unexpected transport report count", reports.Load(), posts.Load())
	}
	if (errors.Is(err, ErrA2AAuthorizationUnknown) || errors.Is(err, ErrA2AUnknown) || errors.Is(err, ErrA2ANotSent)) && (rec.OperationID != op.OperationID || rec.Outcome != "unknown") {
		t.Fatal("lost operation reference on uncertain receipt", err)
	}
	if mode == "task-accepted" || mode == "stream" || mode == "stream-disconnect" || dropAt != 0 {
		expected, count := ErrA2ATaskObserved, int32(1)
		switch {
		case dropAt != 0:
			expected, count = ErrA2ATaskUnconfirmed, dropAt
		case mode == "stream":
			count = 2
		case mode == "stream-disconnect":
			expected = ErrA2AUnknown
		}
		if !errors.Is(err, expected) || observations.Load() != count || posts.Load() != 1 || receipts.Load() != 0 || deliveries.Load() != 0 || forbidden.Load() != 0 || rec.OperationID != op.OperationID || rec.Outcome != "unknown" {
			t.Fatal("incorrect remote task observation", err)
		}
		if dropAt != 0 {
			var pending *PendingA2AObservation
			if !errors.As(err, &pending) {
				t.Fatal("lost private task retry after a dropped reply")
			}
			text := fmt.Sprintf("%v %+v %#v", err, err, err)
			if strings.Contains(text, "private-") || strings.Contains(text, "secret") || strings.Contains(text, op.OperationID) {
				t.Fatal("error exposed the private observation")
			}
			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			if !errors.Is(pending.Retry(canceled), ErrA2ATaskUnconfirmed) || observations.Load() != count {
				t.Fatal("canceled retry reached the socket")
			}
			if pending.Retry(t.Context()) != nil || observations.Load() != count+1 || posts.Load() != 1 || decisions.Load() != 1 || receipts.Load() != 0 || deliveries.Load() != 0 {
				t.Fatal("retry must only repeat the local observation")
			}
		}
		return
	}
	if observations.Load() != 0 {
		t.Fatal("unexpected task observation")
	}
	if forbidden.Load() != 0 {
		t.Fatal("unreviewed destination reached")
	}
	switch mode {
	case "delivery-rejected", "transport-rejected":
		if err != nil || !rec.DeliveryWithheld || posts.Load() != 1 || deliveries.Load() != 0 || receipts.Load() != 1 {
			t.Fatal("lost delivery check", err)
		}
		return
	case "allow", "review", "lost-receipt", "stream-off":
		if (err != nil) != (mode == "lost-receipt") || cards.Load() != 1 || posts.Load() != 1 || deliveries.Load() != 1 || receipts.Load() != 1 || rec.OperationID != op.OperationID || rec.Outcome != "succeeded" {
			t.Fatal("lost confirmed read", err)
		}
		return
	case "wrong-route", "deny":
		if !errors.Is(err, session.ErrToolDenied) || mode == "wrong-route" && decisions.Load() != 0 {
			t.Fatal("wrong denial", err)
		}
	case "lost-grant", "wrong-decision":
		if !errors.Is(err, ErrA2AAuthorizationUnknown) {
			t.Fatal(err)
		}
	case "stream-unsupported", "watch-rejected", "wrong-watch", "policy-unavailable", "policy-drift", "identity-change", "expired-grant", "card-drift", "revoked-during-discovery", "revoked-during-watch", "review-drift":
		if !errors.Is(err, ErrA2ANotSent) {
			t.Fatal("incorrectly classified grant", err)
		}
	default:
		if !errors.Is(err, ErrA2AUnknown) || posts.Load() != 1 || deliveries.Load() != 0 || receipts.Load() != 0 {
			t.Fatal("unsafe delivery or retry", err)
		}
		return
	}
	if posts.Load() != 0 || deliveries.Load() != 0 || receipts.Load() != 0 {
		t.Fatal("unauthorized task or receipt")
	}
	if mode == "stream-unsupported" || mode == "watch-rejected" || mode == "wrong-watch" || mode == "card-drift" || mode == "revoked-during-discovery" || mode == "revoked-during-watch" {
		if cards.Load() != 1 {
			t.Fatal("did not reach discovery")
		}
	} else if cards.Load() != 0 {
		t.Fatal("unapproved discovery")
	}
}

func replyCatalog(t *testing.T, w http.ResponseWriter, r *http.Request, binding, mode, redirect string) {
	t.Helper()
	path := "/catalog"
	method, suffix, accept := "SendMessage", "/message:send", "application/json"
	streaming := mode == "stream" || mode == "stream-disconnect" || mode == "stream-unconfirmed"
	if streaming {
		method, suffix, accept = "SendStreamingMessage", "/message:stream", "text/event-stream"
	}
	if r.Header.Get("Accept") != accept {
		t.Error("wrong response format")
	}
	if binding == "HTTP+JSON" {
		path += suffix
	}
	if r.Method != "POST" || r.RequestURI != path || r.Header.Get("A2A-Version") != "1.0" || r.Header.Get("Content-Type") != "application/json" {
		t.Error("invalid task request")
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
		return
	}
	var rpc struct {
		Version string         `json:"jsonrpc"`
		ID      string         `json:"id"`
		Method  string         `json:"method"`
		Params  jsontext.Value `json:"params"`
	}
	if binding == "JSONRPC" {
		if json.Unmarshal(body, &rpc, json.RejectUnknownMembers(true)) != nil || rpc.Version != "2.0" || rpc.Method != method || rpc.ID == "" {
			t.Error("invalid RPC envelope")
		}
		body = rpc.Params
	}
	var in struct {
		Message struct {
			Role  string `json:"role"`
			ID    string `json:"messageId"`
			Parts []struct {
				Media string `json:"mediaType"`
				Data  struct {
					ID string `json:"id"`
				} `json:"data"`
			} `json:"parts"`
		} `json:"message"`
		Configuration struct {
			Modes []string `json:"acceptedOutputModes"`
		} `json:"configuration"`
	}
	if json.Unmarshal(body, &in, json.RejectUnknownMembers(true)) != nil || in.Message.Role != "ROLE_USER" || len(in.Message.ID) != 26 || len(in.Message.Parts) != 1 || in.Message.Parts[0].Data.ID != "dependency-01" || in.Message.Parts[0].Media != "application/json" || len(in.Configuration.Modes) != 1 || in.Configuration.Modes[0] != "application/json" {
		t.Error("identity, arguments or metadata leaked into request")
	}
	if streaming {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, item := range []string{
			`{"task":{"id":"private-task","contextId":"private-context","status":{"state":"TASK_STATE_WORKING"}}}`,
			`{"statusUpdate":{"taskId":"private-task","contextId":"private-context","status":{"state":"TASK_STATE_COMPLETED"}}}`,
		} {
			if binding == "JSONRPC" {
				item = fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":%s}`, rpc.ID, item)
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", item)
			if mode == "stream-disconnect" {
				return
			}
		}
		return
	}
	result := `{"message":{"messageId":"response","role":"ROLE_AGENT","parts":[{"mediaType":"application/json","data":{"status":"available"}}]}}`
	switch mode {
	case "redirect":
		http.Redirect(w, r, redirect, http.StatusTemporaryRedirect)
		return
	case "error":
		w.WriteHeader(502)
		return
	case "task":
		result = `{"task":{"id":"private-task"}}`
	case "task-accepted", "task-unconfirmed":
		result = `{"task":{"id":"private-task","contextId":"private-context","status":{"state":"TASK_STATE_WORKING","message":{"parts":[{"text":"secret"}]}},"metadata":{"private":true}}}`
	case "mixed":
		result = `{"task":{"id":"private-task","status":{"state":"TASK_STATE_COMPLETED"}},` + result[1:]
	case "task-null":
		result = `{"task":null,` + result[1:]
	case "wrong-id":
		if binding == "JSONRPC" {
			rpc.ID = "foreign"
		} else {
			result = strings.Replace(result, "response", "", 1)
		}
	case "wrong-status":
		result = strings.Replace(result, "available", "internal", 1)
	case "extra":
		result = strings.Replace(result, `"status"`, `"notes":"secret","status"`, 1)
	case "oversize":
		result += strings.Repeat(" ", 32<<10)
	}
	if binding == "JSONRPC" {
		result = fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":%s}`, rpc.ID, result)
	}
	_, _ = io.WriteString(w, result)
}
