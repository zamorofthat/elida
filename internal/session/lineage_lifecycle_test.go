package session

import (
	"errors"
	"testing"
	"testing/synctest"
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

func TestLineageRevokeBranch(t *testing.T) {
	m, r, _ := newTestRuns(t)
	root := supervisor(t, m, workerTerms())
	researcher := attachWorker(t, m, childRequest(t, m, root, "research", "researcher"))
	readerReq := childRequest(t, m, researcher, "read", "reader")
	reader := attachWorker(t, m, readerReq)
	writerReq := childRequest(t, m, root, "draft", "writer")
	writer := attachWorker(t, m, writerReq)
	other := supervisor(t, m, workerTerms())
	pending := childRequest(t, m, reader, "subreader", "reader")
	id := NamedSessionID("dev", root.JobID+".research", "")
	if !m.Kill(id) {
		t.Fatal("kill")
	}
	denyWorker(t, m, pending)
	denyWorker(t, m, readerReq)
	if !m.Resume(id) {
		t.Fatal("resume failed")
	}
	denyWorker(t, m, pending)
	denyWorker(t, m, readerReq)
	if attachWorker(t, m, writerReq).NodeID != writer.NodeID {
		t.Fatal("sibling lost registration")
	}
	attachWorker(t, m, childRequest(t, m, other, "independent", "reader"))
	active, _ := m.store.Get(NamedSessionID("dev", readerReq.SessionID, ""))
	if !active.IsActive() {
		t.Fatal("revocation killed a separate inference session")
	}
	view, _ := r.Inspect(root.JobID, "issuer", "operator", false)
	if len(view.Nodes) != 4 || view.Nodes[1].Lifecycle != "closed" || view.Nodes[2].Lifecycle != "closed" || len(view.Nodes[2].Permissions) != 0 || view.Nodes[3].Lifecycle != "active" {
		t.Fatal("wrong subtree")
	}
}

func TestLineageLifetime(t *testing.T) {
	for _, action := range []string{"direct-kill", "terminate", "manager-terminate", "complete", "timeout", "delete", "replace", "expired", "sweep", "restart", "agreement", "websocket", "client"} {
		t.Run(action, func(t *testing.T) {
			m, r, now := newTestRuns(t)
			root := supervisor(t, m, workerTerms())
			req := childRequest(t, m, root, "next", "reader")
			id := NamedSessionID("dev", root.JobID+".root", "")
			s, _ := m.store.Get(id)
			incarnation := s.agentIncarnation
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
				if next.agentIncarnation == "" || next.agentIncarnation == incarnation {
					t.Fatal("reused incarnation")
				}
			case "websocket":
				s.SetWebSocket()
			case "client":
				s.SetMetadata("client", "other")
				s.SetMetadata("client", "dev")
			case "sweep":
				*now = now.Add(time.Hour)
				r.expireJobs()
			case "expired":
				*now = now.Add(time.Hour)
			case "restart":
				restarted, _, _ := newTestRuns(t)
				denyWorker(t, restarted, req)
				attachWorker(t, m, req)
				return
			case "agreement":
				m.ObserveTerms(s, s.Agreement.Terms, s.Agreement.Terms)
			}
			denyWorker(t, m, req)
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

func TestLineageHistoryFailureCannotRestoreBranch(t *testing.T) {
	m, r, _ := newTestRuns(t)
	root := supervisor(t, m, workerTerms())
	req := childRequest(t, m, root, "child", "reader")
	attachWorker(t, m, req)
	r.SetEventSink(func([]AgentEvent) error { return errors.New("write failed") })
	if !m.Kill(NamedSessionID("dev", root.JobID+".root", "")) {
		t.Fatal("kill failed")
	}
	denyWorker(t, m, req)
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

func TestLineageStaleEndCannotReportSuccessor(t *testing.T) {
	for _, action := range []string{"complete", "timeout", "drain"} {
		t.Run(action, func(t *testing.T) {
			m, r, _ := newTestRuns(t)
			root := supervisor(t, m, workerTerms())
			id := NamedSessionID("dev", root.JobID+".root", "")
			next := NewSession(id, "successor", "")
			reported := 0
			m.SetSessionEndCallback(func(*Session) { reported++ })
			// A write can finish after a newer lifetime has taken this ID.
			r.SetEventSink(func([]AgentEvent) error { m.store.Put(next); return nil })
			switch action {
			case "complete":
				m.Complete(id)
			case "timeout":
				m.timeout = -time.Second
				m.checkTimeouts()
			case "drain":
				if got := m.DrainActiveSessions(); got != 0 {
					t.Errorf("counted %d stale sessions", got)
				}
			}
			if cur, _ := m.store.Get(id); cur != next || !cur.IsActive() || reported != 0 {
				t.Fatal("stale transition overwrote or reported a reused ID")
			}
			m.Complete(id)
			if reported != 1 {
				t.Fatal("lost actual successor end")
			}
		})
	}
}

func TestLineagePendingParentRevocation(t *testing.T) {
	for _, action := range []string{"kill", "reload", "audit", "before-notice"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, r, _ := newTestRuns(t)
				engine := policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce"})
				r.TrackPolicy(engine)
				root := supervisor(t, m, workerTerms())
				parent := attachWorker(t, m, childRequest(t, m, root, "research", "researcher"))
				req := RegisterRequest{JobID: root.JobID, SessionID: root.JobID + ".pending", ParentID: parent.NodeID, Profile: "reader"}
				s, err := m.AcquireWithClient(NamedSessionID("dev", req.SessionID, ""), "small", "", "dev")
				if err != nil {
					t.Fatal(err)
				}
				s.TouchAndRecord(1, "small")
				m.CheckTerms(s, workerTerms(), workerTerms(), true)
				finish := s.BeginAgentChat()
				result := make(chan error, 1)
				go func() {
					_, attachErr := m.RegisterNode(t.Context(), RunnerPrincipal{Runner: "local"}, req)
					result <- attachErr
				}()
				synctest.Wait()
				if len(result) != 0 {
					t.Fatal("child did not wait for delivery")
				}
				switch action {
				case "kill":
					m.Kill(NamedSessionID("dev", root.JobID+".root", ""))
				case "before-notice":
					// Delay the listener until after the delivery completes. The
					// final check must reject a stale revision on its own.
					engine.SetAgentPolicyListener(nil)
					engine.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce"})
				case "reload":
					engine.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce"})
				case "audit":
					engine.ReloadConfig(policy.Config{Enabled: true, Mode: "audit"})
				}
				synctest.Wait()
				if action != "before-notice" && len(result) == 0 {
					t.Error("pending child still waiting after parent revocation")
				}
				finish(true)
				if err = <-result; err == nil {
					t.Fatal("stale registration succeeded")
				}
				if action == "reload" || action == "before-notice" {
					attachWorker(t, m, req)
				} else {
					denyWorker(t, m, req)
				}
			})
		})
	}
}
