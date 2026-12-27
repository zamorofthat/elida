package session

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func newTestRuns(t *testing.T) (*Manager, *AgentRuns, *time.Time) {
	t.Helper()
	m := NewManager(NewMemoryStore(), time.Hour)
	runs, err := m.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	runs.now = func() time.Time { return now }
	return m, runs, &now
}

func issueTestRun(t *testing.T, r *AgentRuns) AgentTicket {
	t.Helper()
	ticket, err := r.Start(AgentInitiator{Issuer: "issuer", Subject: "operator", Runner: "local", Client: "dev", Profile: "review"}, r.now().Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return ticket
}

func TestAgentRunLimits(t *testing.T) {
	_, r, now := newTestRuns(t)
	grant := issueTestRun(t, r)
	if grant.Deadline.Sub(*now) != time.Minute || grant.ExpiresAt.Sub(*now) != time.Hour {
		t.Fatal("wrong lifetime")
	}
	for range 255 {
		issueTestRun(t, r)
	}
	op := AgentInitiator{Issuer: "issuer", Subject: "sub", Runner: "local", Client: "dev", Profile: "review"}
	if _, err := r.Start(op, now.Add(time.Hour)); !errors.Is(err, ErrAgentCapacity) {
		t.Fatal("accepted 257th ticket")
	}
	*now = now.Add(time.Minute)
	expiry := now.Add(10 * time.Second)
	short, err := r.Start(op, expiry)
	if err != nil || short.Deadline != expiry || short.ExpiresAt != expiry {
		t.Fatal("operator expiry")
	}
	if _, err := r.Start(op, *now); err == nil {
		t.Fatal("expired token")
	}
	if _, err := NewManager(NewCopyStore(), time.Hour).EnableAgentRuns(); err == nil {
		t.Fatal("copy store")
	}
}

func TestLineageBoundOnce(t *testing.T) {
	m, r, now := newTestRuns(t)
	grant := issueTestRun(t, r)
	raw := grant.JobID + ".worker"
	id := NamedSessionID("dev", raw, "")
	principal := RunnerPrincipal{Runner: "local"}
	req := RegisterRequest{JobID: grant.JobID, Ticket: grant.Ticket, SessionID: raw}
	redeem := func() (NodeView, error) { return r.RegisterNode(t.Context(), principal, req) }
	if _, redeemErr := redeem(); redeemErr == nil || m.store.Count(nil) != 0 {
		t.Fatal("registration created session")
	}
	s, err := m.AcquireWithClient(id, "model", "", "dev")
	if err != nil {
		t.Fatal(err)
	}
	if _, redeemErr := redeem(); redeemErr == nil {
		t.Fatal("no admitted chat")
	}
	terms := Terms{Model: "model"}
	m.CheckTerms(s, terms, terms, true)
	s.TouchAndRecord(1, "model")
	if finish := s.BeginAgentChat(); finish != nil {
		finish(true)
	}
	if _, registerErr := r.RegisterNode(t.Context(), RunnerPrincipal{Runner: "other"}, req); registerErr == nil {
		t.Fatal("wrong runner")
	}
	forged := req
	forged.Ticket = "forged"
	if _, registerErr := r.RegisterNode(t.Context(), principal, forged); registerErr == nil {
		t.Fatal("forged")
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan NodeView, 2)
	for range 2 {
		wg.Go(func() {
			<-start
			if root, redeemErr := redeem(); redeemErr == nil {
				results <- root
			}
		})
	}
	close(start)
	wg.Wait()
	if len(results) != 1 {
		t.Fatal("expected one registration", len(results))
	}
	root := <-results
	if j := r.jobs[grant.JobID]; j.agreementHash == "" || j.agreementHash != s.AgreementHash() || j.initiator.Subject != "operator" || j.initiator.Issuer != "issuer" || j.initiator.Profile != "review" {
		t.Fatal("missing agreement or operator binding")
	}
	if got, ok := r.Root("local", grant.JobID); !ok || got.NodeID != string(root.NodeID) || got.NodeID == "" || got.JobID != grant.JobID {
		t.Fatal("recovery")
	}
	if _, ok := r.Root("other", grant.JobID); ok {
		t.Fatal("exposed job")
	}
	if _, redeemErr := redeem(); redeemErr == nil {
		t.Fatal("ticket replay")
	}
	*now = now.Add(time.Hour)
	if _, ok := r.Root("local", grant.JobID); ok {
		t.Fatal("expired job")
	}
	*now = now.Add(-time.Hour)
	m.Kill(id)
	if _, ok := r.Root("local", grant.JobID); ok {
		t.Fatal("recovered closed root")
	}
	if !m.Resume(id) {
		t.Fatal("resume")
	}
	if _, ok := r.Root("local", grant.JobID); ok {
		t.Fatal("recovered resumed job")
	}
}

func TestLineageRejectsStaleAndAmbiguous(t *testing.T) {
	for _, kind := range []string{"expired", "killed", "resumed", "replaced", "owner", "unowned", "ambiguous", "unsafe", "wrong job", "restart"} {
		t.Run(kind, func(t *testing.T) {
			m, r, now := newTestRuns(t)
			g := issueTestRun(t, r)
			raw := g.JobID + ".worker"
			if kind == "unsafe" {
				raw += "/bad"
			}
			if kind == "wrong job" {
				raw = issueTestRun(t, r).JobID + ".other"
			}
			id := NamedSessionID("dev", raw, "")
			client := "dev"
			if kind == "unowned" {
				client = ""
			}
			s, err := m.AcquireWithClient(id, "b", "", client)
			if err != nil {
				t.Fatal(err)
			}
			s.TouchAndRecord(0, "b")
			if kind == "ambiguous" {
				s.TouchAndRecord(0, "b")
			}
			if finish := s.BeginAgentChat(); finish != nil {
				finish(true)
			}
			switch kind {
			case "expired":
				*now = now.Add(time.Minute)
			case "killed":
				m.Kill(id)
			case "resumed":
				m.Kill(id)
				if !m.Resume(id) {
					t.Fatal("resume")
				}
			case "owner":
				s.SetMetadata("client", "other")
			case "replaced":
				m.store.Delete(id)
				next, err := m.AcquireWithClient(id, "b", "", "dev")
				if err != nil {
					t.Fatal(err)
				}
				next.StartTime = s.StartTime
				next.TouchAndRecord(0, "b")
				if finish := next.BeginAgentChat(); finish != nil {
					finish(true)
				}
			case "restart":
				_, r, _ = newTestRuns(t)
			}
			req := RegisterRequest{JobID: g.JobID, Ticket: g.Ticket, SessionID: raw}
			if _, registerErr := r.RegisterNode(t.Context(), RunnerPrincipal{Runner: "local"}, req); registerErr == nil {
				t.Fatal("invalid binding")
			}
		})
	}
}

func TestLineagePendingDelivery(t *testing.T) {
	for _, kind := range []string{"success", "failed", "expired", "killed", "second-turn", "canceled", "timeout"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, runs, now := newTestRuns(t)
				g := issueTestRun(t, runs)
				raw := g.JobID + ".first"
				id := NamedSessionID("dev", raw, "")
				s, err := m.AcquireWithClient(id, "model", "", "dev")
				if err != nil {
					t.Fatal(err)
				}
				s.TouchAndRecord(1, "model")
				m.ObserveTerms(s, Terms{Model: "model"}, Terms{Model: "model"})
				finish := s.BeginAgentChat()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				principal := RunnerPrincipal{Runner: "local"}
				req := RegisterRequest{JobID: g.JobID, Ticket: g.Ticket, SessionID: raw}
				redeem := func(ctx context.Context) bool {
					_, registerErr := runs.RegisterNode(ctx, principal, req)
					return registerErr == nil
				}
				result := make(chan bool, 1)
				go func() { result <- redeem(ctx) }()
				synctest.Wait()
				if len(result) != 0 {
					t.Fatal("registration did not wait for delivery")
				}
				// Neither the registry nor the store may be locked during delivery.
				issueTestRun(t, runs)
				forged := req
				forged.Ticket = "forged"
				if _, registerErr := runs.RegisterNode(t.Context(), principal, forged); registerErr == nil {
					t.Fatal("forged ticket accepted")
				}
				switch kind {
				case "expired":
					*now = g.Deadline
				case "killed":
					m.Kill(id)
				case "second-turn":
					s.TouchAndRecord(1, "model")
				case "canceled":
					cancel()
				case "timeout":
					time.Sleep(6 * time.Second) // virtual clock
				}
				if kind == "canceled" || kind == "timeout" {
					synctest.Wait()
					if len(result) == 0 {
						t.Fatal("waiter did not exit")
					}
				}
				finish(kind != "failed")
				if got := <-result; got != (kind == "success") {
					t.Fatalf("registration returned %v", got)
				}
				if redeem(t.Context()) != (kind == "canceled" || kind == "timeout") {
					t.Fatal("wrong ticket consumption")
				}
				if runs.jobs[g.JobID].agreementHash != "" {
					t.Fatal("audited agreement granted authority")
				}
			})
		})
	}
}

const readSchema = `{"additionalProperties":false,"properties":{"id":{"enum":["dependency-01"],"type":"string"}},"required":["id"],"type":"object"}`
const writeSchema = `{"additionalProperties":false,"properties":{"target":{"enum":["local-drafts"],"type":"string"},"template":{"enum":["dependency-review-v1"],"type":"string"}},"required":["template","target"],"type":"object"}`

func workerTerms() Terms {
	return Terms{Model: "small", Tools: map[string]string{"catalog_read": digest([]byte(readSchema)), "draft_create": digest([]byte(writeSchema))}}
}

func workerChat(t *testing.T, m *Manager, raw, client string, terms Terms, mode string) *Session {
	t.Helper()
	s, err := m.AcquireWithClient(NamedSessionID(client, raw, ""), terms.Model, "", client)
	if err != nil || s == nil {
		t.Fatalf("acquire: %v", err)
	}
	s.TouchAndRecord(1, terms.Model)
	switch mode {
	case "missing":
	case "preflight":
		m.PreflightTerms(s, terms, terms)
	case "audit":
		m.ObserveTerms(s, terms, terms)
		m.CheckTerms(s, terms, terms, true)
	default:
		m.CheckTerms(s, terms, terms, true)
	}
	if mode == "version" {
		s.Agreement.Version++
	}
	if finish := s.BeginAgentChat(); finish != nil {
		finish(mode != "interrupted")
	}
	return s
}

func supervisor(t *testing.T, m *Manager, terms Terms) NodeView {
	t.Helper()
	r := m.agentRuns
	g, err := r.Start(AgentInitiator{Issuer: "issuer", Subject: "operator", Runner: "local", Client: "dev", Profile: "supervisor"}, r.now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	terms.Model = "large"
	raw := g.JobID + ".root"
	workerChat(t, m, raw, "dev", terms, "enforce")
	return attachWorker(t, m, RegisterRequest{JobID: g.JobID, SessionID: raw, Ticket: g.Ticket, Profile: "supervisor"})
}

func childRequest(t *testing.T, m *Manager, parent NodeView, suffix string, profile ProfileID) RegisterRequest {
	t.Helper()
	raw := parent.JobID + "." + suffix
	workerChat(t, m, raw, "dev", workerTerms(), "enforce")
	return RegisterRequest{JobID: parent.JobID, SessionID: raw, Profile: profile, ParentID: parent.NodeID}
}

func attachWorker(t *testing.T, m *Manager, req RegisterRequest) NodeView {
	t.Helper()
	node, err := m.RegisterNode(t.Context(), RunnerPrincipal{Runner: "local"}, req)
	if err != nil || node.NodeID == "" {
		t.Fatalf("register %s: %v", req.Profile, err)
	}
	return node
}

func denyWorker(t *testing.T, m *Manager, req RegisterRequest) {
	t.Helper()
	if _, err := m.RegisterNode(t.Context(), RunnerPrincipal{Runner: "local"}, req); err == nil {
		t.Fatalf("accepted invalid registration for %s", req.Profile)
	}
}

func TestLineageScope(t *testing.T) {
	m, r, now := newTestRuns(t)
	root := supervisor(t, m, workerTerms())
	other := supervisor(t, m, workerTerms())
	*now = now.Add(2 * time.Minute) // Child bootstrap outlives the root ticket.
	raw := root.JobID + ".worker"
	foreign := workerChat(t, m, raw, "other", workerTerms(), "enforce")
	req := RegisterRequest{JobID: root.JobID, SessionID: raw, ParentID: root.NodeID, Profile: "researcher"}
	denyWorker(t, m, req)
	s := workerChat(t, m, raw, "dev", workerTerms(), "enforce")
	if _, err := m.RegisterNode(t.Context(), RunnerPrincipal{Runner: "other"}, req); err == nil {
		t.Fatal("wrong runner")
	}
	for _, parent := range []NodeID{"", "missing", other.NodeID} {
		bad := req
		bad.ParentID = parent
		denyWorker(t, m, bad)
	}
	bad := req
	bad.JobID = other.JobID
	bad.ParentID = other.NodeID
	denyWorker(t, m, bad)
	child := attachWorker(t, m, req)
	if foreign.agentAttached || !s.agentAttached || child.RootID != root.NodeID || child.ParentID != root.NodeID || child.Depth != 1 || child.Profile != "researcher" || len(child.Permissions) != 1 || child.Permissions[0].Tool != "catalog.read" {
		t.Fatal("wrong binding")
	}
	child.Permissions[0].Tool = "draft.create"
	s.TouchAndRecord(1, "small")
	if retry := attachWorker(t, m, req); retry.NodeID != child.NodeID || retry.Permissions[0].Tool != "catalog.read" {
		t.Fatal("mutable or non-idempotent attachment")
	}
	leaf := attachWorker(t, m, childRequest(t, m, child, "leaf", "reader"))
	bad = req
	bad.ParentID = leaf.NodeID
	denyWorker(t, m, bad)
	bad = req
	bad.Profile = "reader"
	denyWorker(t, m, bad)
	denyWorker(t, m, childRequest(t, m, child, "writer", "writer"))
	denyWorker(t, m, childRequest(t, m, child, "unknown", "admin"))
	if !m.Kill(s.ID) || !m.Resume(s.ID) {
		t.Fatal("resume")
	}
	denyWorker(t, m, req)
	denyWorker(t, m, childRequest(t, m, leaf, "grand", "reader"))
	sibling := attachWorker(t, m, childRequest(t, m, root, "sibling", "writer"))
	if len(sibling.Permissions) != 1 || !sibling.Permissions[0].ReviewRequired || sibling.Permissions[0].Target != "local-drafts" {
		t.Fatal("writer scope")
	}
	view, ok := r.Inspect(root.JobID, "issuer", "operator", false)
	if !ok || len(view.Nodes) != 4 || view.Nodes[0].Allowed != 2 || view.Nodes[1].Lifecycle != "closed" || view.Nodes[1].Denied == 0 || view.Nodes[2].Lifecycle != "closed" || view.Nodes[3].Lifecycle != "active" {
		t.Fatal("branch isolation or counts", view)
	}
	m.store.Delete(s.ID)
	workerChat(t, m, raw, "dev", workerTerms(), "enforce")
	denyWorker(t, m, req)
	*now = now.Add(time.Hour)
	denyWorker(t, m, childRequest(t, m, root, "late", "reader"))
	if _, ok := r.Inspect(root.JobID, "issuer", "operator", false); ok {
		t.Fatal("expired view")
	}
}

func raceWorkers(t *testing.T, m *Manager, first, second RegisterRequest) {
	t.Helper()
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, req := range []RegisterRequest{first, second} {
		go func() {
			<-start
			_, err := m.RegisterNode(t.Context(), RunnerPrincipal{Runner: "local"}, req)
			results <- err
		}()
	}
	close(start)
	a, b := <-results, <-results
	if (a == nil) == (b == nil) {
		t.Fatalf("expected one winner: %v, %v", a, b)
	}
}

func TestLineageMalformedChild(t *testing.T) {
	m, r, _ := newTestRuns(t)
	root := supervisor(t, m, workerTerms())
	req := childRequest(t, m, root, "child", "reader")
	if _, err := m.RegisterNode(t.Context(), RunnerPrincipal{Runner: "other"}, req); err == nil {
		t.Fatal("unexpected registration by a different runner")
	}
	req.Profile = ""
	if _, err := m.RegisterNode(t.Context(), RunnerPrincipal{Runner: "local"}, req); !errors.Is(err, ErrInvalidRegistration) {
		t.Fatalf("missing profile returned %v", err)
	}
	view, ok := r.Inspect(root.JobID, "issuer", "operator", false)
	if !ok || len(view.Nodes) != 1 || view.Nodes[0].Denied != 0 {
		t.Fatal("malformed or unauthenticated request counted against the parent")
	}
	req.Profile = "reader"
	attachWorker(t, m, req)
}

func TestLineageConcurrentAttach(t *testing.T) {
	m, _, _ := newTestRuns(t)
	root := supervisor(t, m, workerTerms())
	child := attachWorker(t, m, childRequest(t, m, root, "research", "researcher"))
	a := childRequest(t, m, root, "choice", "reader")
	b := a
	b.ParentID = child.NodeID
	raceWorkers(t, m, a, b)
}

func TestLineageAgreementIntersection(t *testing.T) {
	for _, mode := range []string{"missing", "preflight", "audit", "version", "interrupted", "different schema", "wrong name", "audit ancestor", "changed hash", "epoch"} {
		t.Run(mode, func(t *testing.T) {
			m, r, _ := newTestRuns(t)
			epoch := uint64(1)
			r.epoch = func() uint64 { return epoch }
			root := supervisor(t, m, workerTerms())
			terms := workerTerms()
			if mode == "different schema" {
				terms.Tools["catalog_read"] = "different"
			}
			if mode == "wrong name" {
				terms.Tools["catalog.read"] = terms.Tools["catalog_read"]
				delete(terms.Tools, "catalog_read")
			}
			raw := root.JobID + ".child"
			workerChat(t, m, raw, "dev", terms, mode)
			s, _ := m.store.Get(NamedSessionID("dev", root.JobID+".root", ""))
			switch mode {
			case "audit ancestor":
				m.ObserveTerms(s, s.Agreement.Terms, s.Agreement.Terms)
			case "changed hash":
				s.Agreement.Hash = "different"
			case "epoch":
				epoch++
			}
			denyWorker(t, m, RegisterRequest{JobID: root.JobID, SessionID: raw, ParentID: root.NodeID, Profile: "reader"})
		})
	}
	m, _, _ := newTestRuns(t)
	terms := workerTerms()
	delete(terms.Tools, "draft_create")
	root := supervisor(t, m, terms)
	if len(root.Permissions) != 1 {
		t.Fatal("root was not narrowed")
	}
	denyWorker(t, m, childRequest(t, m, root, "w", "writer"))
	attachWorker(t, m, childRequest(t, m, root, "r", "reader"))
	terms = workerTerms()
	terms.Tools["catalog_read"] = "altered"
	root = supervisor(t, m, terms)
	denyWorker(t, m, childRequest(t, m, root, "reader", "reader"))
}

func TestLineageBounds(t *testing.T) {
	m, _, _ := newTestRuns(t)
	root := supervisor(t, m, workerTerms())
	if root.Depth != 0 {
		t.Fatal("root depth")
	}
	p := root
	for i := 1; i <= 4; i++ {
		p = attachWorker(t, m, childRequest(t, m, p, fmt.Sprint(i), "reader"))
		if p.Depth != i {
			t.Fatal("depth", p.Depth)
		}
	}
	denyWorker(t, m, childRequest(t, m, p, "deep", "reader"))
	for i := 2; i <= 15; i++ {
		attachWorker(t, m, childRequest(t, m, root, fmt.Sprintf("direct%d", i), "reader"))
	}
	raceWorkers(t, m, childRequest(t, m, root, "a", "reader"), childRequest(t, m, root, "b", "reader"))
	m.Kill(NamedSessionID("dev", root.JobID+".direct2", ""))
	denyWorker(t, m, childRequest(t, m, root, "extra", "reader"))

	// Fill one tree breadth first. Retiring a leaf cannot replenish historical limits.
	tree := []NodeView{supervisor(t, m, workerTerms())}
	for i := 1; i < 64; i++ {
		tree = append(tree, attachWorker(t, m, childRequest(t, m, tree[(i-1)/16], fmt.Sprint(i), "reader")))
	}
	m.Kill(NamedSessionID("dev", tree[0].JobID+".63", ""))
	denyWorker(t, m, childRequest(t, m, tree[4], "overflow", "reader"))
	if view, ok := m.agentRuns.Inspect(tree[0].JobID, "issuer", "operator", false); !ok || len(view.Nodes) != 64 {
		t.Fatal("wrong tree history")
	}
}

func TestLineageBoundsGlobal(t *testing.T) {
	m, r, now := newTestRuns(t)
	first := supervisor(t, m, workerTerms())
	*now = now.Add(time.Second)
	root := supervisor(t, m, workerTerms())
	for range 4093 {
		supervisor(t, m, workerTerms())
	}
	a := childRequest(t, m, root, "a", "reader")
	b := childRequest(t, m, root, "b", "reader")
	raceWorkers(t, m, a, b)
	op := AgentInitiator{Issuer: "issuer", Subject: "operator", Runner: "local", Client: "dev", Profile: "supervisor"}
	if _, err := r.Start(op, now.Add(time.Hour)); !errors.Is(err, ErrAgentCapacity) {
		t.Fatal("overcommitted root")
	}
	*now = now.Add(time.Hour - time.Second)
	if _, ok := r.Root("local", first.JobID); ok {
		t.Fatal("first root still live")
	}
	attachWorker(t, m, childRequest(t, m, root, "after", "reader"))
	denyWorker(t, m, childRequest(t, m, root, "full", "reader"))
	m.Kill(NamedSessionID("dev", root.JobID+".after", ""))
	issueTestRun(t, r)
	denyWorker(t, m, childRequest(t, m, root, "reserved", "reader"))
}

func TestLineageParentPrecedesChild(t *testing.T) {
	m, _, _ := newTestRuns(t)
	root := supervisor(t, m, workerTerms())
	early := childRequest(t, m, root, "early", "reader")
	parent := attachWorker(t, m, childRequest(t, m, root, "later", "researcher"))
	early.ParentID = parent.NodeID
	denyWorker(t, m, early)
}

func TestLineagePendingChild(t *testing.T) {
	for _, change := range []string{"none", "kill", "replace", "expire", "timeout"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, _, now := newTestRuns(t)
				root := supervisor(t, m, workerTerms())
				raw := root.JobID + ".child"
				s, err := m.AcquireWithClient(NamedSessionID("dev", raw, ""), "small", "", "dev")
				if err != nil {
					t.Fatal(err)
				}
				s.TouchAndRecord(1, "small")
				m.CheckTerms(s, workerTerms(), workerTerms(), true)
				finish := s.BeginAgentChat()
				req := RegisterRequest{JobID: root.JobID, SessionID: raw, Profile: "reader", ParentID: root.NodeID}
				result := make(chan error, 1)
				go func() {
					_, attachErr := m.RegisterNode(t.Context(), RunnerPrincipal{Runner: "local"}, req)
					result <- attachErr
				}()
				synctest.Wait()
				if len(result) > 0 {
					t.Fatal("did not wait for delivery")
				}
				switch change {
				case "kill":
					m.Kill(NamedSessionID("dev", root.JobID+".root", ""))
				case "replace":
					m.store.Delete(s.ID)
					workerChat(t, m, raw, "dev", workerTerms(), "enforce")
				case "expire":
					*now = now.Add(time.Hour)
				case "timeout":
					time.Sleep(6 * time.Second) // virtual clock
					synctest.Wait()
					if len(result) == 0 {
						t.Fatal("waiter did not time out")
					}
				}
				finish(true)
				if got := <-result; (got == nil) != (change == "none") {
					t.Fatalf("after %s: %v", change, got)
				}
				if change == "expire" {
					return
				}
				wantDenied := uint64(1)
				if change == "none" {
					wantDenied = 0
				}
				view, ok := m.agentRuns.Inspect(root.JobID, "issuer", "operator", false)
				if !ok || len(view.Nodes) == 0 || view.Nodes[0].Denied != wantDenied {
					t.Fatalf("expected %d denials after %s, got %+v", wantDenied, change, view.Nodes)
				}
				if change == "timeout" {
					attachWorker(t, m, req)
					view, _ = m.agentRuns.Inspect(root.JobID, "issuer", "operator", false)
					if len(view.Nodes) != 2 || view.Nodes[0].Allowed != 1 || view.Nodes[0].Denied != 1 {
						t.Fatal("retry changed the timeout count")
					}
				}
			})
		})
	}
}
