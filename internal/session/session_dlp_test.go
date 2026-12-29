package session

import (
	"errors"
	"testing"
	"time"

	"elida/internal/policy"
)

func TestSessionDLPJobBoundary(t *testing.T) {
	m, r, engine, root, now := setupRead(t)
	reader := attachWorker(t, m, childRequest(t, m, root, "reader", "reader"))
	attachWorker(t, m, childRequest(t, m, root, "peer", "reader"))
	another := supervisor(t, m, workerTerms())
	check := func(job, suffix string, want bool) {
		t.Helper()
		s, _ := m.Get(NamedSessionID("dev", job+"."+suffix, ""))
		if marked, ok := m.CatalogExposure(s, "dev", "local"); !ok || marked != want {
			t.Fatalf("%s: exposure=%v, valid=%v", suffix, marked, ok)
		}
	}
	q := proposeRead(t, m, reader, "reader")
	check(root.JobID, "root", false)
	if _, err := r.reserveRead(t.Context(), localRunner, q); err != nil {
		t.Fatal(err)
	}
	attachWorker(t, m, childRequest(t, m, root, "later", "reader"))
	for _, suffix := range []string{"root", "reader", "peer", "later"} {
		check(root.JobID, suffix, true)
	}
	check(another.JobID, "root", false)
	engine.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce", RiskLadder: policy.RiskLadderConfig{Enabled: true}})
	check(root.JobID, "root", true)
	readerID := NamedSessionID("dev", root.JobID+".reader", "")
	if !m.Kill(readerID) || !m.Resume(readerID) {
		t.Fatal("resume")
	}
	check(root.JobID, "peer", true)
	s, _ := m.Get(readerID)
	if _, ok := m.CatalogExposure(s, "dev", "local"); ok {
		t.Fatal("revived worker retained admission")
	}
	parent, _ := m.Get(NamedSessionID("dev", root.JobID+".root", ""))
	for _, who := range [][2]string{{"other", "local"}, {"dev", "other"}} {
		if _, ok := m.CatalogExposure(parent, who[0], who[1]); ok {
			t.Fatal("wrong principal admitted")
		}
	}
	*now = now.Add(time.Hour)
	if _, ok := m.CatalogExposure(parent, "dev", "local"); ok {
		t.Fatal("expired job admitted")
	}
}

func TestSessionDLPGrantCommit(t *testing.T) {
	for _, fail := range []bool{false, true} {
		m, r, _, root, _ := setupRead(t)
		s, _ := m.Get(NamedSessionID("dev", root.JobID+".root", ""))
		q := proposeRead(t, m, root, "root")
		pending := make(chan struct{})
		release := make(chan struct{})
		r.SetEventSink(func(events []AgentEvent) error {
			if events[0].Kind == "read_authorized" {
				close(pending)
				<-release
				if fail {
					return errors.New("audit unavailable")
				}
			}
			return nil
		})
		result := make(chan error, 1)
		go func() { _, err := r.reserveRead(t.Context(), localRunner, q); result <- err }()
		select {
		case <-pending:
		case err := <-result:
			t.Fatal("missing authorization event", err)
		}
		marked, ok := m.CatalogExposure(s, "dev", "local")
		close(release)
		err := <-result
		if !ok || marked || (err != nil) != fail {
			t.Fatalf("pending exposure=%v valid=%v err=%v", marked, ok, err)
		}
		if marked, ok = m.CatalogExposure(s, "dev", "local"); !ok || marked == fail {
			t.Fatalf("committed exposure=%v valid=%v fail=%v", marked, ok, fail)
		}
	}
}
