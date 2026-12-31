package runnerapi

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/a2a"
	"elida/internal/approval"
	"elida/internal/mcpcatalog"
	"elida/internal/pdp"
	"elida/internal/policy"
	"elida/internal/session"
	"elida/internal/storage"
	"elida/internal/toolauth"
)

type reviewRun struct {
	manager *session.Manager
	engine  *policy.Engine
	service toolauth.Service
	op      toolauth.Operation
	reply   atomic.Value
	queries atomic.Int32
}

func reviewFixture(t *testing.T, draft bool) *reviewRun {
	t.Helper()
	return reviewWithCatalog(t, draft, mcpcatalog.Registration{})
}

func reviewWithCatalog(t *testing.T, draft bool, catalog mcpcatalog.Registration) *reviewRun {
	t.Helper()
	return reviewWithRoutes(t, draft, catalog, a2a.CatalogRoute{})
}

func reviewWithRoutes(t *testing.T, draft bool, catalog mcpcatalog.Registration, agent a2a.CatalogRoute) *reviewRun {
	t.Helper()
	m := session.NewManager(session.NewMemoryStore(), time.Hour)
	runs, err := m.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	e := policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce", RiskLadder: policy.RiskLadderConfig{Enabled: true}})
	runs.TrackPolicy(e)
	history, err := storage.NewSQLiteStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = history.Close() })
	runs.SetEventSink(history.AppendAgentEvents)
	if err = runs.EnableToolAuthorization(5 * time.Minute); err != nil {
		t.Fatal(err)
	}
	f := &reviewRun{manager: m, engine: e}
	route := catalog.NewBinding()
	f.reply.Store(`{"result":{"decision":"allow","revision":"r1"}}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.queries.Add(1)
		data, _ := io.ReadAll(r.Body)
		if !agent.IsZero() {
			var query struct {
				Input pdp.ToolInput `json:"input"`
			}
			if json.Unmarshal(data, &query) != nil || query.Input.Destination != "a2a-catalog" || query.Input.Tool != "catalog.read" {
				t.Error("missing remote catalog policy destination")
			}
			for _, private := range []string{agent.AgentID, agent.PolicySHA256, agent.ExpiresAt} {
				if bytes.Contains(data, []byte(private)) {
					t.Error("private route sent to v1 policy")
				}
			}
		}
		if !route.IsZero() {
			for _, private := range []string{route.RegistrationID, route.Generation, route.ContractDigest, "mcp", "generation"} {
				if bytes.Contains(data, []byte(private)) {
					t.Error("private route sent to v1 policy")
				}
			}
		}
		for _, private := range []string{"alice", "issuer", "ar_", "backend", "call-id", "dependency-", "local-runner"} {
			if bytes.Contains(data, []byte(private)) {
				t.Error("private value sent to policy", private)
			}
		}
		body, ok := f.reply.Load().(string)
		if !ok {
			t.Error("invalid fixture")
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	client, err := pdp.New(pdp.Config{Enabled: true, Endpoint: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	f.service = toolauth.Service{Runs: runs, Drafts: history, Clients: map[string]string{"local-runner": "dev"}, Queue: approval.New(approval.Config{Enabled: true}), Policy: client}
	actor := session.AgentInitiator{Issuer: "issuer", Subject: "alice", Runner: "local-runner", Client: "dev", Profile: "supervisor"}
	if !route.IsZero() || !agent.IsZero() {
		actor.Profile, actor.MCPCatalog, actor.A2ACatalog = "reader", catalog, agent
		f.service.Clients = nil
	}
	grant, err := runs.Start(actor, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	const read = `{"additionalProperties":false,"properties":{"id":{"enum":["dependency-01"],"type":"string"}},"required":["id"],"type":"object"}`
	const write = `{"additionalProperties":false,"properties":{"target":{"enum":["local-drafts"],"type":"string"},"template":{"enum":["dependency-review-v1"],"type":"string"}},"required":["template","target"],"type":"object"}`
	hash := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	terms := session.Terms{Model: "test", Tools: map[string]string{"catalog_read": hash(read), "draft_create": hash(write)}}
	runner := session.RunnerPrincipal{Runner: "local-runner"}
	attach := func(req session.RegisterRequest) (session.NodeView, *session.Session) {
		t.Helper()
		req.JobID = grant.JobID
		s, acquireErr := m.AcquireWithClient(session.NamedSessionID("dev", req.SessionID, ""), terms.Model, "", "dev")
		if acquireErr != nil {
			t.Fatal(acquireErr)
		}
		s.TouchAndRecord(1, terms.Model)
		m.CheckTerms(s, terms, terms, true)
		s.BeginAgentChat()(true)
		n, regErr := m.RegisterNode(t.Context(), runner, req)
		if regErr != nil {
			t.Fatal(regErr)
		}
		return n, s
	}
	root, _ := attach(session.RegisterRequest{Ticket: grant.Ticket, SessionID: grant.JobID + ".root"})
	profile, name := session.ProfileID("reader"), "catalog_read"
	if draft {
		profile, name = "writer", "draft_create"
	}
	n, s := attach(session.RegisterRequest{ParentID: root.NodeID, Profile: profile, SessionID: grant.JobID + ".leaf"})
	turn, err := runs.ReserveToolTurn(t.Context(), runner, session.ToolTurnRequest{JobID: grant.JobID, NodeID: n.NodeID, Method: "POST", Path: "/v1/messages", BodySHA256: hash("chat"), MCP: route, A2A: agent})
	if err != nil {
		t.Fatal(err)
	}
	ticket, ok := m.ClaimToolTurn(s, turn.TurnID, "POST", "/v1/messages", []byte("chat"))
	if !ok || ticket == nil {
		t.Fatal("turn claim")
	}
	ticket.Finish(terms, "backend", "call-id", name)
	f.op = toolauth.NewRead(n.JobID, n.NodeID, turn.TurnID, "call-id")
	f.op.MCP = route
	f.op.A2A = agent
	if draft {
		f.op = toolauth.NewDraft(n.JobID, n.NodeID, turn.TurnID, "call-id")
	}
	return f
}

func (f *reviewRun) attempt(op toolauth.Operation, ids ...string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(toolauth.Request{Operation: op, Nonce: rand.Text()})
	r := httptest.NewRequest("POST", "/v1/tool-operations/authorize", bytes.NewReader(body))
	for _, id := range ids {
		r.Header.Add(approval.Header, id)
	}
	w := httptest.NewRecorder()
	handle(w, r, f.service, "local-runner")
	return w
}

func (f *reviewRun) open(t *testing.T) string {
	t.Helper()
	w := f.attempt(f.op)
	var reply map[string]string
	if w.Code != 403 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &reply) != nil || len(reply) != 2 || reply["error"] != "approval_required" || reply["approval_id"] == "" {
		t.Fatalf("missing private challenge %d: %s", w.Code, w.Body)
	}
	return reply["approval_id"]
}

func TestToolReviewRequiresDraftHistory(t *testing.T) {
	for _, which := range []string{"unconfigured", "different-client"} {
		t.Run(which, func(t *testing.T) {
			f := reviewFixture(t, true)
			id := f.open(t)
			if !f.service.Queue.ReviewAs(id, "issuer", "oidc:bob", true) {
				t.Fatal("approval")
			}
			if which == "unconfigured" {
				f.service.Drafts = nil
			} else {
				f.service.Clients["local-runner"] = "different"
			}
			if w := f.attempt(f.op, id); w.Code == 200 {
				t.Fatal("authorized without matching receipt destination")
			}
		})
	}
}

func TestToolReviewStaleTurn(t *testing.T) {
	for _, which := range []string{"narrow", "kill-parent", "reload", "revision", "decision", "denied", "unavailable", "queue", "before-commit", "changed-call", "another-operation", "other-job", "unapproved", "duplicate-header", "read-for-draft"} {
		t.Run(which, func(t *testing.T) {
			f := reviewFixture(t, true)
			id := f.open(t)
			if which != "unapproved" && !f.service.Queue.ReviewAs(id, "issuer", "oidc:bob", which != "denied") {
				t.Fatal("review")
			}
			op := f.op
			kill := func() {
				if !f.manager.Kill(session.NamedSessionID("dev", op.JobID+".root", "")) {
					t.Error("kill")
				}
			}
			ids := []string{id}
			switch which {
			case "narrow":
				raw := []byte("narrow")
				g, err := f.service.Runs.ReserveToolTurn(t.Context(), session.RunnerPrincipal{Runner: "local-runner"}, session.ToolTurnRequest{JobID: op.JobID, NodeID: op.NodeID, Method: "POST", Path: "/v1/messages", BodySHA256: fmt.Sprintf("%x", sha256.Sum256(raw))})
				if err != nil {
					t.Fatal(err)
				}
				s, _ := f.manager.Get(session.NamedSessionID("dev", op.JobID+".leaf", ""))
				turn, ok := f.manager.ClaimToolTurn(s, g.TurnID, "POST", "/v1/messages", raw)
				if !ok || turn == nil {
					t.Fatal("narrow turn")
				}
				turn.Finish(session.Terms{}, "backend", "call-id", "draft_create")
			case "kill-parent":
				kill()
			case "reload":
				f.engine.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce"})
			case "revision":
				f.reply.Store(`{"result":{"decision":"allow","revision":"r2"}}`)
			case "decision":
				f.reply.Store(`{"result":{"decision":"require_approval","revision":"r1"}}`)
			case "unavailable":
				f.reply.Store(`{}`)
			case "queue":
				f.service.Queue = nil
			case "before-commit":
				f.service.Runs.SetEventSink(func(events []session.AgentEvent) error {
					if events[0].Kind == "draft_intent" {
						kill()
					}
					return nil
				})
			case "changed-call":
				op.CallID = "other"
			case "another-operation":
				op.OperationID = op.JobID + "." + rand.Text()
			case "other-job":
				op = reviewFixture(t, true).op
			case "duplicate-header":
				ids = append(ids, id)
			case "read-for-draft":
				op = toolauth.NewRead(op.JobID, op.NodeID, op.TurnID, op.CallID)
				op.OperationID = f.op.OperationID
			}
			if w := f.attempt(op, ids...); w.Code == 200 {
				t.Fatal("unexpected authorization")
			}
		})
	}
}

func TestToolPolicyPrecedence(t *testing.T) {
	f := reviewFixture(t, false)
	f.reply.Store(`{"result":{"decision":"require_approval","revision":"r1"}}`)
	id := f.open(t)
	if !f.service.Queue.ReviewAs(id, "issuer", "oidc:bob", true) {
		t.Fatal("approval")
	}
	f.reply.Store(`{"result":{"decision":"allow","revision":"r2"}}`)
	if f.attempt(f.op, id).Code == 200 || f.attempt(f.op).Code == 200 {
		t.Fatal("replaced pending policy with allow")
	}
	for _, body := range []string{`{"result":{"decision":"deny","revision":"r1"}}`, `{"result":true}`, `{}`} {
		other := reviewFixture(t, false)
		other.reply.Store(body)
		if other.attempt(other.op).Code == 200 || len(other.service.Queue.List()) != 0 {
			t.Fatal("policy failure allowed")
		}
	}
	blocked := reviewFixture(t, false)
	blocked.engine.AddExternalRiskPoints(session.NamedSessionID("dev", blocked.op.JobID+".root", ""), 100, "test")
	if blocked.attempt(blocked.op).Code == 200 || blocked.queries.Load() != 0 {
		t.Fatal("local denial reached external policy")
	}
}

func TestToolReviewRace(t *testing.T) {
	for _, kill := range []bool{false, true} {
		f := reviewFixture(t, true)
		id := f.open(t)
		if f.attempt(f.op, id).Code == 200 || f.attempt(f.op).Code == 200 || len(f.service.Queue.List()) != 1 {
			t.Fatal("pending bypass or duplicate review")
		}
		var decisions, allows atomic.Int32
		var group sync.WaitGroup
		start := make(chan struct{})
		for _, reviewer := range []string{"oidc:bob", "oidc:charlie"} {
			group.Go(func() {
				<-start
				if f.service.Queue.ReviewAs(id, "issuer", reviewer, true) {
					decisions.Add(1)
				}
			})
		}
		close(start)
		group.Wait()
		if decisions.Load() != 1 {
			t.Fatal("reviewer race")
		}
		if kill {
			entered, release := make(chan struct{}), make(chan struct{})
			f.service.Runs.SetEventSink(func(events []session.AgentEvent) error {
				if events[0].Kind == "draft_intent" {
					close(entered)
					<-release
				}
				return nil
			})
			group.Go(func() {
				select {
				case <-entered:
					if !f.manager.Kill(session.NamedSessionID("dev", f.op.JobID+".root", "")) {
						t.Error("kill failed")
					}
				case <-time.After(3 * time.Second):
					t.Error("intent not reached")
				}
				close(release)
			})
		}
		barrier := make(chan struct{})
		for range 32 {
			group.Go(func() {
				<-barrier
				if f.attempt(f.op, id).Code == 200 {
					allows.Add(1)
				}
			})
		}
		close(barrier)
		group.Wait()
		if kill && allows.Load() != 0 || !kill && (allows.Load() != 1 || len(f.service.Queue.List()) != 0) {
			t.Fatalf("kill %t granted %d", kill, allows.Load())
		}
		if w := f.attempt(f.op, id); w.Code == 200 || strings.Contains(w.Body.String(), id) {
			t.Fatal("replayed approval")
		}
	}
}

func TestToolReviewPolicyDenialRetiresTurn(t *testing.T) {
	f := reviewFixture(t, true)
	id := f.open(t)
	if !f.service.Queue.ReviewAs(id, "issuer", "oidc:bob", true) {
		t.Fatal("review")
	}
	f.reply.Store(`{"result":{"decision":"deny","revision":"r2"}}`)
	if f.attempt(f.op, id).Code == 200 {
		t.Fatal("explicit denial ignored")
	}
	f.reply.Store(`{"result":{"decision":"allow","revision":"r1"}}`)
	if f.attempt(f.op, id).Code == 200 {
		t.Fatal("restored allowance revived a retired grant")
	}
}

func TestToolReviewQueueFull(t *testing.T) {
	f := reviewFixture(t, true)
	for i := range 1024 {
		_, err := f.service.Queue.OpenTool(approval.ToolReview{Issuer: "issuer", Subject: "alice", Client: "dev", Runner: "local", OperationID: fmt.Sprint(i)}, sha256.Sum256([]byte("op")), time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
	}
	if w := f.attempt(f.op); w.Code != 429 {
		t.Fatalf("full queue returned %d", w.Code)
	}
}

func TestToolReviewRetirement(t *testing.T) {
	for _, which := range []string{"kill", "supersede", "reload"} {
		t.Run(which, func(t *testing.T) {
			f := reviewFixture(t, true)
			id := f.open(t)
			switch which {
			case "kill":
				if !f.manager.Kill(session.NamedSessionID("dev", f.op.JobID+".root", "")) {
					t.Fatal("kill")
				}
			case "supersede":
				_, err := f.service.Runs.ReserveToolTurn(t.Context(), session.RunnerPrincipal{Runner: "local-runner"}, session.ToolTurnRequest{JobID: f.op.JobID, NodeID: f.op.NodeID, Method: "POST", Path: "/v1/messages", BodySHA256: fmt.Sprintf("%x", sha256.Sum256(nil))})
				if err != nil {
					t.Fatal(err)
				}
			case "reload":
				f.engine.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce"})
			}
			if len(f.service.Queue.List()) != 0 || f.service.Queue.ReviewAs(id, "issuer", "oidc:bob", true) {
				t.Error("retired review still actionable")
			}
		})
	}
}

func TestToolReviewSerializesPolicy(t *testing.T) {
	f := reviewFixture(t, true)
	id := f.open(t)
	if !f.service.Queue.ReviewAs(id, "issuer", "oidc:bob", true) {
		t.Fatal("review")
	}
	var evaluations atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if evaluations.Add(1) == 1 {
			close(entered)
			<-release
		}
		_, _ = io.WriteString(w, `{"result":{"decision":"allow","revision":"r1"}}`)
	}))
	defer srv.Close()
	client, err := pdp.New(pdp.Config{Enabled: true, Endpoint: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	f.service.Policy = client
	first := make(chan int, 1)
	go func() { first <- f.attempt(f.op, id).Code }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("no policy request")
	}
	second := f.attempt(f.op, id)
	close(release)
	if code := <-first; code != 200 || second.Code != 409 || evaluations.Load() != 1 {
		t.Fatalf("first %d duplicate %d policy evaluations %d", code, second.Code, evaluations.Load())
	}
}
