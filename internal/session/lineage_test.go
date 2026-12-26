package session

import (
	"errors"
	"sync"
	"testing"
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
	redeem := func() (AgentRoot, bool) { return r.Register("local", grant.JobID, grant.Ticket, raw) }
	if _, ok := redeem(); ok || m.store.Count(nil) != 0 {
		t.Fatal("registration created session")
	}
	s, err := m.AcquireWithClient(id, "model", "", "dev")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := redeem(); ok {
		t.Fatal("no admitted chat")
	}
	terms := Terms{Model: "model"}
	m.CheckTerms(s, terms, terms, true)
	s.TouchAndRecord(1, "model")
	s.ConfirmAgentChat()
	if _, ok := r.Register("other", grant.JobID, grant.Ticket, raw); ok {
		t.Fatal("wrong runner")
	}
	if _, ok := r.Register("local", grant.JobID, "forged", raw); ok {
		t.Fatal("forged")
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan AgentRoot, 2)
	for range 2 {
		wg.Go(func() {
			<-start
			if root, ok := redeem(); ok {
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
	if got, ok := r.Root("local", grant.JobID); !ok || got != root || got.NodeID == "" || got.JobID != grant.JobID {
		t.Fatal("recovery")
	}
	if _, ok := r.Root("other", grant.JobID); ok {
		t.Fatal("exposed job")
	}
	if _, ok := redeem(); ok {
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
			s.ConfirmAgentChat()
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
				next.ConfirmAgentChat()
			case "restart":
				_, r, _ = newTestRuns(t)
			}
			if _, ok := r.Register("local", g.JobID, g.Ticket, raw); ok {
				t.Fatal("invalid binding")
			}
		})
	}
}
