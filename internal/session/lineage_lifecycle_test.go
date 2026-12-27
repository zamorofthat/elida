package session

import (
	"errors"
	"testing"
	"time"

	"elida/internal/policy"
)

// A retired session cannot regain a place in the tree, even if no reader
// observed the intermediate state and the same pointer is back in the store.
func TestLineageCannotRebind(t *testing.T) {
	for _, action := range []string{"completed", "deleted", "replaced", "resumed"} {
		t.Run(action, func(t *testing.T) {
			m, r, _ := newTestRuns(t)
			root := supervisor(t, m, workerTerms())
			req := childRequest(t, m, root, "child", "reader")
			attachWorker(t, m, req)
			s, _ := m.store.Get(NamedSessionID("dev", req.SessionID, ""))
			switch action {
			case "completed":
				s.SetState(Completed)
				s.SetState(Active)
			case "deleted":
				m.store.Delete(s.ID)
				m.store.Put(s)
			case "replaced":
				m.store.Put(NewSession(s.ID, "other", ""))
				m.store.Put(s)
			case "resumed":
				s.Kill()
				if !s.Resume() {
					t.Fatal("expected ordinary resume")
				}
			}
			denyWorker(t, m, req)
			view, ok := r.Inspect(root.JobID, "issuer", "operator", false)
			if !ok || len(view.Nodes) != 2 || view.Nodes[1].Lifecycle != "closed" || view.Nodes[0].Lifecycle != "active" {
				t.Fatal("wrong lifetime")
			}
		})
	}
}

func liveBinding(t *testing.T, m *Manager, node NodeView) Binding {
	t.Helper()
	b, err := m.AgentBinding(RunnerPrincipal{Runner: "local"}, node.JobID, node.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func checkCommit(t *testing.T, m *Manager, b Binding, allowed bool) {
	t.Helper()
	calls := 0
	err := m.CommitIfLive(b, func() error { calls++; return nil })
	if (err == nil) != allowed || (calls == 1) != allowed || calls > 1 {
		t.Fatalf("allowed=%t, error=%v calls=%d", allowed, err, calls)
	}
}

func requireCanceled(t *testing.T, b Binding) {
	t.Helper()
	select {
	case <-b.Done():
	default:
		t.Fatal("revocation notice missing")
	}
}

func TestLineageRevokeBranch(t *testing.T) {
	m, r, _ := newTestRuns(t)
	root := supervisor(t, m, workerTerms())
	researcher := attachWorker(t, m, childRequest(t, m, root, "research", "researcher"))
	reader := attachWorker(t, m, childRequest(t, m, researcher, "read", "reader"))
	writer := attachWorker(t, m, childRequest(t, m, root, "draft", "writer"))
	other := supervisor(t, m, workerTerms())
	parent, child, sibling, unrelated := liveBinding(t, m, researcher), liveBinding(t, m, reader), liveBinding(t, m, writer), liveBinding(t, m, other)
	if _, err := m.AgentBinding(RunnerPrincipal{Runner: "other"}, reader.JobID, reader.NodeID); err == nil {
		t.Fatal("wrong runner")
	}
	if scope := child.Permissions(); len(scope) != 1 || scope[0].Tool != "catalog.read" {
		t.Fatal("reader scope")
	}
	checkCommit(t, m, child, true)
	id := NamedSessionID("dev", root.JobID+".research", "")
	if !m.Kill(id) {
		t.Fatal("kill")
	}
	for _, b := range []Binding{parent, child} {
		requireCanceled(t, b)
		checkCommit(t, m, b, false)
	}
	for _, b := range []Binding{sibling, unrelated} {
		checkCommit(t, m, b, true)
	}
	if !m.Resume(id) {
		t.Fatal("resume failed")
	}
	checkCommit(t, m, child, false)
	if _, err := m.AgentBinding(RunnerPrincipal{Runner: "local"}, reader.JobID, reader.NodeID); err == nil {
		t.Fatal("restored descendant")
	}
	active, _ := m.store.Get(NamedSessionID("dev", root.JobID+".read", ""))
	if !active.IsActive() {
		t.Fatal("revocation killed a separate inference session")
	}
	view, _ := r.Inspect(root.JobID, "issuer", "operator", false)
	if len(view.Nodes) != 4 || view.Nodes[2].Lifecycle != "closed" || len(view.Nodes[2].Permissions) != 0 || view.Nodes[3].Lifecycle != "active" {
		t.Fatal("wrong subtree")
	}
}

func TestLineageLifetime(t *testing.T) {
	for _, action := range []string{"direct-kill", "terminate", "manager-terminate", "complete", "timeout", "delete", "replace", "expired", "sweep", "restart", "agreement", "websocket", "client", "invalid"} {
		t.Run(action, func(t *testing.T) {
			m, r, now := newTestRuns(t)
			root := supervisor(t, m, workerTerms())
			b := liveBinding(t, m, root)
			id := NamedSessionID("dev", root.JobID+".root", "")
			s, _ := m.store.Get(id)
			switch action {
			case "direct-kill":
				s.Kill()
			case "terminate":
				s.Terminate()
			case "manager-terminate":
				if !m.Terminate(id) {
					t.Fatal("terminate")
				}
			case "complete":
				m.Complete(id)
			case "timeout":
				if !s.timeOutIfIdle(-time.Second) {
					t.Fatal("timeout")
				}
			case "delete":
				m.store.Delete(id)
			case "replace":
				m.store.Delete(id)
				next := workerChat(t, m, root.JobID+".root", "dev", workerTerms(), "enforce")
				if next.agentIncarnation == "" || next.agentIncarnation == b.incarnation {
					t.Fatal("reused incarnation")
				}
			case "websocket":
				s.SetWebSocket()
				requireCanceled(t, b)
			case "client":
				s.SetMetadata("client", "other")
				s.SetMetadata("client", "dev")
				requireCanceled(t, b)
			case "sweep":
				*now = now.Add(time.Hour)
				r.expireJobs()
				requireCanceled(t, b)
			case "expired":
				*now = now.Add(time.Hour)
			case "restart":
				restarted, _, _ := newTestRuns(t)
				checkCommit(t, restarted, b, false)
				checkCommit(t, m, b, true)
				return
			case "agreement":
				m.ObserveTerms(s, s.Agreement.Terms, s.Agreement.Terms)
			case "invalid":
				checkCommit(t, m, Binding{}, false)
				b.revision++
				checkCommit(t, m, b, false)
				return
			}
			checkCommit(t, m, b, false)
			requireCanceled(t, b)
			if _, ok := r.Root("local", root.JobID); ok {
				t.Fatal("root recovered")
			}
		})
	}
}

func TestLineageKillRacesRegistration(t *testing.T) {
	for _, first := range []string{"kill", "registration"} {
		t.Run(first, func(t *testing.T) {
			m, r, _ := newTestRuns(t)
			// Delay the first transition's history write. Its effects must
			// already be visible and a competing transition must make progress.
			entered, release := make(chan struct{}), make(chan struct{})
			r.SetEventSink(func(events []AgentEvent) error {
				if events[0].Sequence == 2 {
					close(entered)
					<-release
				}
				return nil
			})
			root := supervisor(t, m, workerTerms())
			b := liveBinding(t, m, root)
			req := childRequest(t, m, root, "child", "reader")
			id := NamedSessionID("dev", root.JobID+".root", "")
			killed := make(chan bool, 1)
			registered := make(chan error, 1)
			kill := func() { killed <- m.Kill(id) }
			register := func() {
				_, err := m.RegisterNode(t.Context(), RunnerPrincipal{Runner: "local"}, req)
				registered <- err
			}
			if first == "kill" {
				go kill()
				<-entered
				requireCanceled(t, b)
				register()
			} else {
				go register()
				<-entered
				kill()
			}
			close(release)
			if !<-killed || (<-registered == nil) != (first == "registration") {
				t.Fatal("transition order")
			}
			requireCanceled(t, b)
			checkCommit(t, m, b, false)
			denyWorker(t, m, req)
			view, ok := r.Inspect(root.JobID, "issuer", "operator", false)
			if !ok || len(view.Nodes) == 0 {
				t.Fatal("missing closed tree")
			}
			for _, n := range view.Nodes {
				if n.Lifecycle != "closed" {
					t.Fatal("branch survived racing kill")
				}
			}
		})
	}
}

func TestLineageCommitBoundary(t *testing.T) {
	m, r, _ := newTestRuns(t)
	root := supervisor(t, m, workerTerms())
	child := attachWorker(t, m, childRequest(t, m, root, "child", "reader"))
	b := liveBinding(t, m, child)
	scope := b.Permissions()
	scope[0].Tool = "draft.create"
	if b.Permissions()[0].Tool != "catalog.read" {
		t.Fatal("mutable binding")
	}
	var failed = errors.New("reservation failed")
	if err := m.CommitIfLive(b, func() error { return failed }); !errors.Is(err, failed) {
		t.Fatal("lost callback error")
	}
	r.SetEventSink(func([]AgentEvent) error { return failed })
	holdCommit(t, m, b, func() { m.Kill(NamedSessionID("dev", root.JobID+".root", "")) })
	requireCanceled(t, b)
	checkCommit(t, m, b, false)
}

func TestLineageStaleControlCannotReplaceSuccessor(t *testing.T) {
	m, r, _ := newTestRuns(t)
	root := supervisor(t, m, workerTerms())
	id := NamedSessionID("dev", root.JobID+".root", "")
	next := NewSession(id, "next", "")
	r.SetEventSink(func([]AgentEvent) error {
		m.store.Put(next)
		return nil
	})
	if m.Kill(id) {
		t.Fatal("acknowledged kill of successor")
	}
	if cur, _ := m.store.Get(id); cur != next || !cur.IsActive() {
		t.Fatal("overwrote replacement")
	}
}

// Pause only this test callback to place a competing transition inside the reservation.
func holdCommit(t *testing.T, m *Manager, b Binding, change func()) {
	t.Helper()
	entered, release, transition := make(chan struct{}), make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	go func() { result <- m.CommitIfLive(b, func() error { close(entered); <-release; return nil }) }()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("commit never entered: %v", err)
	}
	started := make(chan struct{})
	go func() { close(started); change(); close(transition) }()
	<-started
	select {
	case <-transition:
		close(release)
		t.Fatal("transition overtook the reservation")
	default:
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	<-transition
}

func TestLineageAgreementRevocation(t *testing.T) {
	for _, mode := range []string{"audit", "enforce"} {
		for _, first := range []string{"reload", "commit"} {
			t.Run(mode+"/"+first, func(t *testing.T) {
				m, r, _ := newTestRuns(t)
				engine := policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce"})
				r.TrackPolicy(engine)
				root := supervisor(t, m, workerTerms())
				b := liveBinding(t, m, root)
				reload := func() { engine.ReloadConfig(policy.Config{Enabled: true, Mode: mode}) }
				if first == "reload" {
					reload()
				} else {
					holdCommit(t, m, b, reload)
				}
				requireCanceled(t, b)
				engine.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce"})
				checkCommit(t, m, b, false)
				if mode == "audit" {
					if _, ok := r.Root("local", root.JobID); ok {
						t.Fatal("audit restored root")
					}
				} else {
					checkCommit(t, m, liveBinding(t, m, root), true)
				}
			})
		}
	}
}

// A reload publishes its revision before asynchronous work can observe
// cancellation. Even in that window a stale reservation must fail.
func TestLineageReloadBeforeNotice(t *testing.T) {
	m, r, _ := newTestRuns(t)
	engine := policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce"})
	r.TrackPolicy(engine)
	root := supervisor(t, m, workerTerms())
	old := liveBinding(t, m, root)
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	engine.SetAgentPolicyListener(func() {
		close(entered)
		<-release
	})
	go func() {
		engine.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce"})
		close(finished)
	}()
	<-entered
	defer func() { close(release); <-finished }()
	checkCommit(t, m, old, false)
	requireCanceled(t, old)
	checkCommit(t, m, liveBinding(t, m, root), true)
}
