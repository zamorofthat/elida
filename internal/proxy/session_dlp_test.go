//go:build unix

package proxy

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"elida/internal/approval"
	"elida/internal/config"
	"elida/internal/pdp"
	"elida/internal/policy"
	"elida/internal/session"
	"elida/internal/storage"
	"elida/internal/toolauth"
)

type dlpRun struct {
	runs      *session.AgentRuns
	operation toolauth.Operation
	node      session.NodeView
	request   func(string, string) *http.Request
	dispatch  func()
	next      func(string) *httptest.ResponseRecorder
	store     *storage.SQLiteStore
}

func proposeCatalogRead(t *testing.T, p *Proxy, path, body string) dlpRun {
	t.Helper()
	runs, node, request := startToolRun(t, p, path, body)
	runner, reads, store := readFixture(t, runs, node)
	p.SetStorage(store)
	reserve := func(payload string) string {
		t.Helper()
		grant, err := runner.Reserve(t.Context(), path, []byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		return grant.TurnID
	}
	turn := reserve(body)
	if w := serve(p, request(body, turn)); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	op := toolauth.NewRead(node.JobID, node.NodeID, turn, "call_1")
	return dlpRun{
		runs: runs, operation: op,
		node: node, request: request, store: store,
		dispatch: func() {
			t.Helper()
			if _, err := runner.Dispatch(t.Context(), op); err != nil || reads.Load() != 1 {
				t.Fatal("protected read", err, reads.Load())
			}
		},
		next: func(payload string) *httptest.ResponseRecorder {
			t.Helper()
			return serve(p, request(payload, reserve(payload)))
		},
	}
}

const dlpPromptMarker = "synthetic-next-turn"

func checkDestinationAudit(t *testing.T, p *Proxy, store *storage.SQLiteStore, raw string, w *httptest.ResponseRecorder, denied bool) {
	t.Helper()
	id := session.NamedSessionID("alice", raw, "")
	events, err := store.GetSessionEvents(id)
	if err != nil {
		t.Fatal(err)
	}
	const reason = "sensitive_destination_denied"
	denials := 0
	for _, event := range events {
		if strings.Contains(string(event.Data), dlpPromptMarker) {
			t.Fatal("prompt in audit evidence")
		}
		if event.Type == "out_of_terms_call" {
			denials++
			var data session.LiveEvent
			if json.Unmarshal(event.Data, &data) != nil || data.Finding != reason || data.Action != "deny" {
				t.Fatalf("unexpected denial: %s", event.Data)
			}
		}
	}
	s, ok := p.manager.Get(id)
	if !ok {
		t.Fatal("missing session", raw)
	}
	f := s.Snapshot().LastTermsFinding
	if !denied {
		if denials != 0 || f != nil {
			t.Fatalf("unexpected denials=%d finding=%+v", denials, f)
		}
		return
	}
	if denials != 1 || f == nil || f.Reason != reason || f.Action != "deny" || !strings.Contains(w.Body.String(), reason) {
		t.Fatalf("denials=%d finding=%+v response=%s", denials, f, w.Body.String())
	}
}

func TestSessionDLPModelDelivery(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		allowed                   []string
		outage, cross, stream     bool
		status, primary, fallback int
	}{
		{"unenrolled", nil, false, false, false, 200, 1, 0},
		{"allowed", []string{"primary"}, false, false, false, 200, 1, 0},
		{"skip-pin", []string{"primary"}, false, false, false, 200, 1, 0},
		{"allow-pin", []string{"primary", "fallback"}, false, false, false, 200, 0, 1},
		{"forbidden", []string{"fallback"}, false, false, false, 403, 0, 0},
		{"stream", []string{"fallback"}, false, false, true, 403, 0, 0},
		{"denied-fallback", []string{"primary"}, true, false, false, 403, 1, 0},
		{"allowed-fallback", []string{"primary", "fallback"}, true, false, false, 200, 1, 1},
		{"denied-translation", []string{"primary"}, true, true, false, 403, 1, 0},
		{"allowed-translation", []string{"primary", "fallback"}, true, true, false, 200, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, body, format, reply, media := "/v1/chat/completions", catalogBody, "openai", catalogReply, "application/json"
			if tc.cross {
				path, format = "/v1/messages", "anthropic"
				body = `{"model":"gemma","max_tokens":128,"messages":[{"role":"user","content":"read"}],"tools":[{"name":"catalog_read","input_schema":` + catalogSchema + `}]}`
				reply = `{"type":"message","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","name":"catalog_read","id":"call_1","input":{"id":"dependency-01"}}]}`
			}
			if tc.stream {
				body = strings.Replace(body, "{", `{"stream":true,`, 1)
				media, reply = "text/event-stream", catalogStream
			}
			first := newSwitchBackend(t, media, reply)
			second := newSwitchBackend(t, "application/json", openAIReply)
			p := newFailoverProxyWith(t, []failoverBackend{
				{name: "primary", srv: first.srv, cfg: config.BackendConfig{URL: first.srv.URL, Type: format, Default: true, Models: []string{"gemma"}}},
				{name: "fallback", srv: second.srv, cfg: config.BackendConfig{URL: second.srv.URL, Type: "openai", Model: "fb-model", APIKey: "fallback-key"}},
			}, allowCrossFormat("fallback"))
			p.config.AgentControls.Runners = []config.AgentRunner{{Name: "local", Client: "alice", BackendsAfterCatalogRead: tc.allowed}}
			p.config.Session.Agreement.FallbackModels = map[string]map[string]string{"alice": {"fallback": "fb-model"}}
			run := proposeCatalogRead(t, p, path, body)
			run.dispatch()
			if strings.HasSuffix(tc.name, "-pin") {
				s, _ := p.manager.Get(session.NamedSessionID("alice", run.node.JobID+".reader", ""))
				s.SetPinnedBackend("fallback")
			}
			first.down.Store(tc.outage)
			next := strings.Replace(body, `"content":"read"`, `"content":"`+dlpPromptMarker+`"`, 1)
			w := run.next(next)
			if a, b := len(first.seen())-2, len(second.seen()); a != tc.primary || b != tc.fallback || w.Code != tc.status {
				t.Fatalf("after read: primary=%d fallback=%d status=%d body=%s", a, b, w.Code, w.Body.String())
			}
			if tc.status == http.StatusForbidden {
				checkDestinationAudit(t, p, run.store, run.node.JobID+".reader", w, true)
			}
		})
	}
}

func TestSessionDLPReplicas(t *testing.T) {
	for _, tc := range []struct {
		name, approved       string
		cooling              []string
		status, wantA, wantB int
	}{
		{"loaded-primary", "a", nil, 200, 1, 0},
		{"approved-peer", "b", nil, 200, 0, 1},
		{"neither-approved", "outside", nil, 403, 0, 0},
		{"primary-cooling", "a", []string{"a"}, 403, 0, 0},
		{"missing-mapping", "a", []string{"a"}, 503, 0, 0},
		{"missing-key", "a", []string{"a"}, 503, 0, 0},
		{"wrong-model", "a", []string{"a"}, 503, 0, 0},
		{"unsupported-tool", "a", []string{"a"}, 503, 0, 0},
		{"peer-cooling", "b", []string{"b"}, 403, 0, 0},
		{"all-cooling", "a", []string{"a", "b"}, 503, 0, 0},
		{"all-cooling-peer-approved", "b", []string{"a", "b"}, 503, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := newSwitchBackend(t, "application/json", catalogReply)
			p, _, other := kvFixture(t, func(c *config.Config) {
				a, b := c.Backends["a"], c.Backends["b"]
				a.URL, b.APIKey = first.srv.URL, "other-key"
				c.Session.Agreement.FallbackModels = map[string]map[string]string{"alice": {"b": "x"}}
				switch tc.name {
				case "missing-mapping":
					c.Session.Agreement.FallbackModels = nil
				case "missing-key":
					b.APIKey = ""
				case "wrong-model":
					c.Session.Agreement.FallbackModels["alice"]["b"] = "different"
				case "unsupported-tool":
					b.SupportedTools = []string{"other_tool"}
				}
				c.Backends["a"], c.Backends["b"] = a, b
				c.AgentControls.Runners = []config.AgentRunner{{Name: "local", Client: "alice", BackendsAfterCatalogRead: []string{tc.approved}}}
			})
			defer p.StopKV()
			const path = "/v1/chat/completions"
			body := strings.Replace(catalogBody, "gemma", "x", 1)
			run := proposeCatalogRead(t, p, path, body)
			run.dispatch()
			if tc.approved == "a" && len(tc.cooling) == 0 {
				// Ordinarily this load forces a spill to B. A must still be eligible.
				p.kv.active["a"] = 3
			}
			for _, name := range tc.cooling {
				p.kv.failed(name)
			}
			before := len(first.seen())
			next := strings.Replace(body, `"content":"read"`, `"content":"`+dlpPromptMarker+`"`, 1)
			w := run.next(next)
			if a, b := len(first.seen())-before, len(other()); a != tc.wantA || b != tc.wantB || w.Code != tc.status {
				t.Errorf("after read: a=%d b=%d status=%d %s", a, b, w.Code, w.Body.String())
			}
			checkDestinationAudit(t, p, run.store, run.node.JobID+".reader", w, tc.status == http.StatusForbidden)
		})
	}
}

func TestSessionDLPRequiresJob(t *testing.T) {
	p, first, second := stickyPair(t)
	p.config.AgentControls.Runners = []config.AgentRunner{{Name: "local", Client: "alice", BackendsAfterCatalogRead: []string{"primary"}}}
	_, _, request := startToolRun(t, p, "/v1/chat/completions", catalogBody)
	p.config.Proxy.Auth.Keys = append(p.config.Proxy.Auth.Keys, config.ProxyAuthKey{Name: "bob", Key: "bob-key"})
	for _, path := range []string{"/v1/responses", "/v1/messages", "/v1/chat/completions", "/v1/models", "/health"} {
		for _, id := range []string{"", "other", "ar_unissued.reader"} {
			req := request(catalogBody, "")
			req.URL.Path = path
			if path == "/v1/models" {
				req.Method = http.MethodGet
			}
			req.Header.Set("X-Session-ID", id)
			if w := serve(p, req); w.Code != 403 {
				t.Errorf("%s %q admitted: %d", path, id, w.Code)
			}
		}
	}
	if len(first.seen()) != 1 || len(second.seen()) != 0 {
		t.Fatal("unbound request forwarded")
	}
	ordinary := request(catalogBody, "")
	ordinary.Header.Set("X-Session-ID", "ordinary")
	ordinary.Header.Set("X-Elida-API-Key", "bob-key")
	if w := serve(p, ordinary); w.Code != 200 || len(first.seen()) != 2 {
		t.Fatalf("other client: %d", w.Code)
	}
}

func TestSessionDLPUnreportedRead(t *testing.T) {
	external := newSwitchBackend(t, "application/json", catalogReply)
	private := newSwitchBackend(t, "application/json", openAIReply)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "external", srv: external.srv, cfg: config.BackendConfig{URL: external.srv.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "private", srv: private.srv, cfg: config.BackendConfig{URL: private.srv.URL, Type: "openai", Models: []string{"other"}}},
	})
	p.config.AgentControls.Runners = []config.AgentRunner{{Name: "local", Client: "alice", BackendsAfterCatalogRead: []string{"private"}}}
	run := proposeCatalogRead(t, p, "/v1/chat/completions", catalogBody)
	principal := session.RunnerPrincipal{Runner: "local"}
	// Stop at the grant. The runner might lose contact before reporting the result.
	op := run.operation
	if _, err := run.runs.ReserveTool(t.Context(), principal, op.ToolBinding, op.Tool, nil); err != nil {
		t.Fatal(err)
	}
	if w := run.next(catalogBody); w.Code != 403 || !strings.Contains(w.Body.String(), "sensitive_destination_denied") {
		t.Fatal(w.Code, w.Body.String())
	}
	service := toolauth.Service{Runs: run.runs}
	if err := service.Record(t.Context(), principal, toolauth.Receipt{OperationID: op.OperationID, Outcome: "failed"}); err != nil {
		t.Fatal(err)
	}
	later := run.request(catalogBody, "")
	later.Header.Set("X-Session-ID", run.node.JobID+".later")
	if w := serve(p, later); w.Code != 403 || !strings.Contains(w.Body.String(), "sensitive_destination_denied") {
		t.Fatal(w.Code, w.Body.String())
	}
	if len(external.seen()) != 2 || len(private.seen()) != 0 {
		t.Fatal("post-grant request escaped")
	}
	ticket, err := run.runs.Start(session.AgentInitiator{Issuer: "issuer", Subject: "op", Runner: "local", Client: "alice", Profile: "reader"}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	independent := run.request(catalogBody, "")
	independent.Header.Set("X-Session-ID", ticket.JobID+".reader")
	if w := serve(p, independent); w.Code != 200 || len(external.seen()) != 3 {
		t.Fatal("unrelated job blocked", w.Code)
	}
}

func TestSessionDLPRechecksAfterApproval(t *testing.T) {
	first := newSwitchBackend(t, "application/json", catalogReply)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "external", srv: first.srv, cfg: config.BackendConfig{URL: first.srv.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
	})
	p.config.AgentControls.Runners = []config.AgentRunner{{Name: "local", Client: "alice", BackendsAfterCatalogRead: []string{"private"}}}
	run := proposeCatalogRead(t, p, "/v1/chat/completions", catalogBody)
	p.config.Approvals = approval.Config{Enabled: true, Actions: []string{"inference"}}
	p.approvals = approval.New(p.config.Approvals)
	pending := run.request(catalogBody, "")
	pending.Header.Set("X-Session-ID", run.node.JobID+".another")
	if w := serve(p, pending); w.Code != 403 || len(p.approvals.List()) != 1 {
		t.Fatal(w.Code, w.Body.String())
	}
	id := p.approvals.List()[0].ID
	if !p.approvals.ReviewAs(id, "", "oidc:reviewer", true) {
		t.Fatal("review failed")
	}

	// Finish the read while the sibling's already approved retry waits on policy.
	entered, release := make(chan struct{}), make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-release:
			_, _ = w.Write([]byte(`{"result":"allow"}`))
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	client, err := pdp.New(pdp.Config{Enabled: true, Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	p.external = client
	retry := run.request(catalogBody, "")
	retry.Header.Set("X-Session-ID", run.node.JobID+".another")
	retry.Header.Set(approval.Header, id)
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- serve(p, retry) }()
	select {
	case <-entered:
	case w := <-result:
		t.Fatal("missing policy call", w.Code, w.Body.String())
	}
	run.dispatch()
	release <- struct{}{}
	w := <-result
	if w.Code != 403 || !strings.Contains(w.Body.String(), "sensitive_destination_denied") || len(first.seen()) != 2 {
		t.Fatal(w.Code, w.Body.String(), first.seen())
	}
}

func dlpFailoverPair(t *testing.T) (*Proxy, *switchBackend, *switchBackend) {
	t.Helper()
	private := newSwitchBackend(t, "application/json", catalogReply)
	external := newSwitchBackend(t, "application/json", openAIReply)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "private", srv: private.srv, cfg: config.BackendConfig{URL: private.srv.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "external", srv: external.srv, cfg: config.BackendConfig{URL: external.srv.URL, Type: "openai", Model: "fb-model", APIKey: "external-key"}},
	})
	p.config.AgentControls.Runners = []config.AgentRunner{{Name: "local", Client: "alice", BackendsAfterCatalogRead: []string{"private"}}}
	p.config.Session.Agreement.FallbackModels = map[string]map[string]string{"alice": {"external": "fb-model"}}
	return p, private, external
}

func TestSessionDLPFlaggedHistory(t *testing.T) {
	p, private, external := dlpFailoverPair(t)
	run := proposeCatalogRead(t, p, "/v1/chat/completions", catalogBody)
	run.dispatch()
	private.down.Store(true)
	w := run.next(strings.Replace(catalogBody, `"read"`, `"`+dlpPromptMarker+`"`, 1))
	raw := run.node.JobID + ".reader"
	checkDestinationAudit(t, p, run.store, raw, w, true)

	// A subsequent successful, flagged turn saves a snapshot before session end.
	private.down.Store(false)
	p.policy.ReloadConfig(policy.Config{
		Enabled: true, Mode: "enforce", RiskLadder: policy.RiskLadderConfig{Enabled: true},
		Rules: []policy.Rule{{Name: "probe", Type: policy.RuleTypeContentMatch, Target: policy.RuleTargetRequest,
			Patterns: []string{"history-probe"}, Severity: policy.SeverityWarning, Action: "flag"}},
	})
	retry := run.next(strings.Replace(catalogBody, `"read"`, `"history-probe"`, 1))
	if w.Code != 403 || retry.Code != 200 || len(external.seen()) != 0 {
		t.Fatalf("denied=%d recovered=%d external=%v", w.Code, retry.Code, external.seen())
	}
	id := session.NamedSessionID("alice", raw, "")
	saved, err := run.store.GetSession(id)
	if err != nil || saved == nil || saved.State != "flagged" {
		t.Fatalf("missing flagged history: %v", err)
	}
	evidence, err := json.Marshal(saved)
	if err != nil || strings.Contains(string(evidence), dlpPromptMarker) {
		t.Fatalf("expected a serializable record without the denied prompt: %v", err)
	}
	s, ok := p.manager.Get(id)
	if !ok || saved.Agreement == nil || saved.Agreement.Hash == "" || saved.Agreement.Hash != s.AgreementHash() ||
		saved.LastTermsFinding == nil || saved.LastTermsFinding.Reason != "sensitive_destination_denied" || saved.LastTermsFinding.Action != "deny" {
		t.Fatalf("flagged save lost agreement or denial: %+v %+v", saved.Agreement, saved.LastTermsFinding)
	}
}

func TestSessionDLPDelegatedRead(t *testing.T) {
	for _, tc := range []struct {
		name, events string
		authorized   bool
	}{
		{"granted", "read_intent,read_authorized,read_succeeded", true},
		{"history-failed", "read_intent", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const path = "/v1/chat/completions"
			p, private, external := dlpFailoverPair(t)
			runs, parent, request := startToolRun(t, p, path, catalogBody)
			bind, reads, store := catalogRunners(t, runs)
			p.SetStorage(store)
			principal := session.RunnerPrincipal{Runner: "local"}
			bootstrap := func(q session.RegisterRequest) session.NodeView {
				t.Helper()
				req := request(catalogBody, "")
				req.Header.Set("X-Session-ID", q.SessionID)
				if w := serve(p, req); w.Code != 200 {
					t.Fatalf("bootstrap %s: %d %s", q.SessionID, w.Code, w.Body.String())
				}
				n, err := runs.RegisterNode(t.Context(), principal, q)
				if err != nil || n.ParentID != q.ParentID {
					t.Fatalf("register %s: %+v %v", q.SessionID, n, err)
				}
				return n
			}
			child := func(suffix string) session.NodeView {
				t.Helper()
				return bootstrap(session.RegisterRequest{JobID: parent.JobID, SessionID: parent.JobID + "." + suffix, ParentID: parent.NodeID, Profile: "reader"})
			}
			reader, peer := child("delegated"), child("peer")
			runner := bind(reader)
			grant, err := runner.Reserve(t.Context(), path, []byte(catalogBody))
			if err != nil {
				t.Fatal(err)
			}
			req := request(catalogBody, grant.TurnID)
			req.Header.Set("X-Session-ID", reader.JobID+".delegated")
			if w := serve(p, req); w.Code != 200 {
				t.Fatal(w.Code, w.Body.String())
			}
			if !tc.authorized {
				// Let intent persist, then fail just the mandatory grant write.
				if _, setupErr := store.DB().Exec(`CREATE TRIGGER fail_grant BEFORE INSERT ON agent_events
					WHEN NEW.kind='read_authorized' BEGIN SELECT RAISE(ABORT,'history unavailable'); END`); setupErr != nil {
					t.Fatal(setupErr)
				}
			}
			op := toolauth.NewRead(reader.JobID, reader.NodeID, grant.TurnID, "call_1")
			receipt, err := runner.Dispatch(t.Context(), op)
			if tc.authorized {
				if err != nil || reads.Load() != 1 || receipt.Outcome != "succeeded" {
					t.Fatal("expected one read", reads.Load(), receipt, err)
				}
			} else if !errors.Is(err, session.ErrToolUnavailable) || reads.Load() != 0 {
				t.Fatal("grant write failure", reads.Load(), err)
			}
			var events string
			err = store.DB().QueryRow(`SELECT group_concat(kind, ',' ORDER BY sequence)
				FROM agent_events WHERE job_id=? AND node_id=? AND parent_id=? AND operation_id=?`,
				reader.JobID, reader.NodeID, parent.NodeID, op.OperationID).Scan(&events)
			if err != nil || events != tc.events {
				t.Fatalf("reader history: %q, want %q, err=%v", events, tc.events, err)
			}

			late := child("late")
			ticket, err := runs.Start(session.AgentInitiator{Issuer: "issuer", Subject: "op", Runner: "local", Client: "alice", Profile: "reader"}, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			other := bootstrap(session.RegisterRequest{JobID: ticket.JobID, SessionID: ticket.JobID + ".reader", Ticket: ticket.Ticket})
			readerID := session.NamedSessionID("alice", reader.JobID+".delegated", "")
			if !p.manager.Kill(readerID) || !p.manager.Resume(readerID) {
				t.Fatal("reader resume")
			}
			p.policy.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce", RiskLadder: policy.RiskLadderConfig{Enabled: true}})

			// All jobs have the same fallback mapping. Only the job that read
			// the catalog should lose access when its private backend fails.
			private.down.Store(true)
			next := strings.Replace(catalogBody, `"content":"read"`, `"content":"`+dlpPromptMarker+`"`, 1)
			turn := func(node session.NodeView, suffix string) *http.Request {
				t.Helper()
				g, reserveErr := bind(node).Reserve(t.Context(), path, []byte(next))
				if reserveErr != nil {
					t.Fatalf("reserve %s: %v", suffix, reserveErr)
				}
				r := request(next, g.TurnID)
				r.Header.Set("X-Session-ID", node.JobID+"."+suffix)
				return r
			}
			workers := []*http.Request{turn(parent, "reader"), turn(peer, "peer"), turn(late, "late")}
			before := len(private.seen())
			var wg sync.WaitGroup
			responses := make([]*httptest.ResponseRecorder, len(workers))
			for i, r := range workers {
				wg.Go(func() { responses[i] = serve(p, r) })
			}
			wg.Wait()
			wantStatus, wantExternal := 200, len(workers)
			if tc.authorized {
				wantStatus, wantExternal = 403, 0
			}
			for i, w := range responses {
				raw := workers[i].Header.Get("X-Session-ID")
				if w.Code != wantStatus {
					t.Fatalf("%s: %d %s", raw, w.Code, w.Body.String())
				}
				checkDestinationAudit(t, p, store, raw, w, tc.authorized)
			}
			if a, b := len(private.seen())-before, len(external.seen()); a != len(workers) || b != wantExternal {
				t.Fatalf("delegated job attempts: private=%d external=%d", a, b)
			}
			w := serve(p, turn(other, "reader"))
			if w.Code != 200 || len(private.seen()) != before+len(workers)+1 || len(external.seen()) != wantExternal+1 {
				t.Fatalf("independent job: %d private=%v external=%v", w.Code, private.seen(), external.seen())
			}
			checkDestinationAudit(t, p, store, ticket.JobID+".reader", w, false)
		})
	}
}
