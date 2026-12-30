package runnerapi

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/a2a"
	"elida/internal/mcpcatalog"
	"elida/internal/session"
)

func TestA2AWatchSocket(t *testing.T) {
	route := a2a.CatalogRoute{AgentID: "stock-private", PolicySHA256: strings.Repeat("a", 64), ExpiresAt: time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)}
	f := reviewWithRoutes(t, false, mcpcatalog.Registration{}, route)
	if w := f.attempt(f.op); w.Code != 200 {
		t.Fatalf("grant %d", w.Code)
	}
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handle(w, r, f.service, "local-runner")
	}))
	defer control.Close()
	dispatch := session.A2ADispatch{OperationID: f.op.OperationID, NodeID: f.op.NodeID, Route: route}
	body, err := json.Marshal(dispatch)
	if err != nil {
		t.Fatal(err)
	}
	post := func(path string, data []byte) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), "POST", control.URL+"/v1/tool-operations/"+path, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := control.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	check := func(path string, data []byte, want int) {
		t.Helper()
		resp := post(path, data)
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != want {
			t.Fatalf("%s: got %d, want %d", path, resp.StatusCode, want)
		}
	}
	check("a2a-watch", []byte("{}"), 400)
	check("a2a-deliver", body, 403)
	watch := post("a2a-watch", body)
	defer func() { _ = watch.Body.Close() }()
	if watch.StatusCode != 200 || watch.Header.Get("X-Elida-Operation-ID") != f.op.OperationID {
		t.Fatal("unbound revocation stream")
	}
	check("a2a-watch", body, 409)
	check("a2a-deliver", body, 403)
	report, marshalErr := json.Marshal(session.A2ATransport{A2ADispatch: dispatch, Observation: session.A2AHTTPResponse})
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	check("a2a-transport", []byte("{}"), 400)
	check("a2a-transport", body, 403)
	check("a2a-transport", report, 204)
	check("a2a-transport", report, 204)
	check("a2a-deliver", body, 204)
	check("a2a-deliver", body, 403)
}

func TestA2AReview(t *testing.T) {
	for _, mode := range []string{"policy-review", "local-review", "policy-change", "unavailable", "denied", "direct"} {
		t.Run(mode, func(t *testing.T) {
			expiry := time.Now().UTC().Add(time.Minute)
			agent := a2a.CatalogRoute{AgentID: "stock-private", PolicySHA256: strings.Repeat("a", 64), ExpiresAt: expiry.Format(time.RFC3339Nano)}
			f := reviewWithRoutes(t, false, mcpcatalog.Registration{}, agent)
			switch mode {
			case "direct":
				if w := f.attempt(f.op); w.Code != 200 {
					t.Fatalf("direct read %d", w.Code)
				}
				return
			case "local-review":
				f.service.Policy = nil
				f.service.ReviewAll = true
			case "denied":
				f.reply.Store(`{"result":{"decision":"deny","revision":"r1"}}`)
				if w := f.attempt(f.op); w.Code != 403 || len(f.service.Queue.List()) != 0 {
					t.Fatalf("policy denial %d", w.Code)
				}
				return
			case "unavailable":
				f.service.ReviewAll = true
				f.service.Queue = nil
				if w := f.attempt(f.op); w.Code != 503 {
					t.Fatalf("missing queue %d", w.Code)
				}
				return
			default:
				f.reply.Store(`{"result":{"decision":"require_approval","revision":"r1"}}`)
			}
			id := f.open(t)
			list := f.service.Queue.List()
			if len(list) != 1 || list[0].Target != "a2a-catalog" || list[0].Expires.After(expiry) || list[0].ToolContext.MCPServer != "" {
				t.Fatal("missing or ambiguous A2A review")
			}
			data, err := json.Marshal(list[0].ToolContext)
			if err != nil || !strings.Contains(string(data), `"a2a_agent":"stock-private"`) || !strings.Contains(string(data), `"a2a_policy_sha256":"`+agent.PolicySHA256+`"`) {
				t.Fatal("missing operator pin", err)
			}
			if f.service.Queue.ReviewAs(id, "issuer", "oidc:alice", true) || !f.service.Queue.ReviewAs(id, "issuer", "oidc:bob", true) {
				t.Fatal("expected an independent reviewer")
			}
			before := f.queries.Load()
			changed := f.op
			changed.A2A.PolicySHA256 = strings.Repeat("b", 64)
			if w := f.attempt(changed, id); w.Code != 403 || f.queries.Load() != before {
				t.Fatalf("changed route reached policy or grant %d", w.Code)
			}
			if mode == "policy-change" {
				f.reply.Store(`{"result":{"decision":"require_approval","revision":"r2"}}`)
				if w := f.attempt(f.op, id); w.Code != 403 {
					t.Fatalf("stale review %d", w.Code)
				}
				return
			}
			if w := f.attempt(f.op, id); w.Code != 200 {
				t.Fatalf("reviewed read %d", w.Code)
			}
			if mode == "policy-review" && f.queries.Load() != 2 {
				t.Fatal("missing policy recheck")
			}
			if w := f.attempt(f.op, id); w.Code == 200 {
				t.Fatal("replayed reviewed read")
			}
			if rec, ok := f.service.Runs.ToolState(session.RunnerPrincipal{Runner: "local-runner"}, f.op.OperationID); !ok || rec.Outcome != "unknown" {
				t.Fatal("grant alone implied a result")
			}
		})
	}
}
