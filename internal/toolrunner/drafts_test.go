//go:build unix

package toolrunner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/approval"
	"elida/internal/policy"
	"elida/internal/runnerapi"
	"elida/internal/session"
	"elida/internal/storage"
	"elida/internal/toolauth"
)

const draftToken = "draft-runner-private"
const draftSchema = `{"additionalProperties":false,"properties":{"target":{"enum":["local-drafts"],"type":"string"},"template":{"enum":["dependency-review-v1"],"type":"string"}},"required":["template","target"],"type":"object"}`

type draftFixture struct {
	reviewAll bool
	dir, job  string
	node      session.NodeID
	manager   *session.Manager
	sess      *session.Session
	runs      *session.AgentRuns
	queue     *approval.Queue
	audit     *storage.SQLiteStore
	db        *DraftStore
	observer  *sql.DB
	server    *runnerapi.Server
	done      chan error
	writer    *Runner
}

// Keep api.sock below the Unix socket path limit even with a long TMPDIR.
func runnerFixtureDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "draft-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func newDraftFixture(t testing.TB) *draftFixture {
	t.Helper()
	dir := runnerFixtureDir(t)
	var err error
	f := &draftFixture{dir: dir}
	f.start(t, "dev")
	t.Cleanup(func() { f.stop(t) })
	f.observer, err = sql.Open("sqlite", filepath.Join(dir, "private.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.observer.Close() })
	ticket, err := f.runs.Start(session.AgentInitiator{Issuer: "issuer", Subject: "operator", Client: "dev", Runner: "local", Profile: "writer"}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	f.job = ticket.JobID
	raw := f.job + ".worker"
	f.sess, err = f.manager.AcquireWithClient(session.NamedSessionID("dev", raw, ""), "test", "", "dev")
	if err != nil {
		t.Fatal(err)
	}
	f.sess.TouchAndRecord(1, "test")
	f.manager.CheckTerms(f.sess, draftTerms(), draftTerms(), true)
	f.sess.BeginAgentChat()(true)
	n, err := f.runs.RegisterNode(t.Context(), session.RunnerPrincipal{Runner: "local"}, session.RegisterRequest{JobID: f.job, Ticket: ticket.Ticket, SessionID: raw})
	if err != nil {
		t.Fatal(err)
	}
	f.node = n.NodeID
	f.writer = NewWriter(filepath.Join(dir, "api.sock"), draftToken, f.job, f.node, f.db)
	return f
}

func draftTerms() session.Terms {
	return session.Terms{Model: "test", Tools: map[string]string{"draft_create": fmt.Sprintf("%x", sha256.Sum256([]byte(draftSchema)))}}
}

func (f *draftFixture) start(t testing.TB, client string) {
	t.Helper()
	var err error
	f.audit, err = storage.NewSQLiteStore(filepath.Join(f.dir, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	f.db, err = OpenDrafts(filepath.Join(f.dir, "private.db"))
	if err != nil {
		t.Fatal(err)
	}
	f.manager = session.NewManager(session.NewMemoryStore(), time.Hour)
	f.runs, err = f.manager.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	f.runs.TrackPolicy(policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce"}))
	f.runs.SetEventSink(f.audit.AppendAgentEvents)
	if err = f.runs.EnableToolAuthorization(time.Minute); err != nil {
		t.Fatal(err)
	}
	f.queue = approval.New(approval.Config{Enabled: true})
	service := toolauth.Service{ReviewAll: f.reviewAll, Runs: f.runs, Queue: f.queue, Drafts: f.audit, Clients: map[string]string{"local": client}}
	socket := filepath.Join(f.dir, "api.sock")
	f.server, err = runnerapi.Listen(socket, service, map[string]string{"local": draftToken})
	if err != nil {
		t.Fatal(err)
	}
	f.done = make(chan error, 1)
	go func() { f.done <- f.server.Serve() }()
	if f.job != "" {
		f.writer = NewWriter(socket, draftToken, f.job, f.node, f.db)
	}
}
func (f *draftFixture) stop(t testing.TB) {
	t.Helper()
	if err := f.server.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-f.done; err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(f.audit.Close(), f.db.Close()); err != nil {
		t.Fatal(err)
	}
}
func (f *draftFixture) propose(t testing.TB) toolauth.Operation {
	t.Helper()
	raw := []byte("private-marker")
	const path = "/v1/messages"
	g, err := f.writer.Reserve(t.Context(), path, raw)
	if err != nil {
		t.Fatal(err)
	}
	turn, ok := f.manager.ClaimToolTurn(f.sess, g.TurnID, "POST", path, raw)
	if !ok || turn == nil {
		t.Fatal("claim")
	}
	turn.Finish(draftTerms(), "leg", "proposal", "draft_create")
	return toolauth.NewDraft(f.job, f.node, g.TurnID, "proposal")
}
func (f *draftFixture) review(t *testing.T, op toolauth.Operation) *PendingReview {
	t.Helper()
	_, err := f.writer.Dispatch(t.Context(), op)
	var pending *PendingReview
	if !errors.As(err, &pending) {
		t.Fatal("expected independent review", err)
	}
	if _, err = pending.Retry(t.Context()); err == nil {
		t.Fatal("unapproved write")
	}
	entries := f.queue.List()
	if len(entries) != 1 || !f.queue.ReviewAs(entries[0].ID, "issuer", "oidc:reviewer", true) {
		t.Fatal("cannot review")
	}
	return pending
}
func (f *draftFixture) rows(t *testing.T, want int) {
	t.Helper()
	var count int
	if err := f.observer.QueryRow("SELECT count(*) FROM drafts").Scan(&count); err != nil || count != want {
		t.Fatalf("drafts %d want %d: %v", count, want, err)
	}
}
func (f *draftFixture) events(t *testing.T, id, want string) {
	t.Helper()
	var kinds string
	if err := f.audit.DB().QueryRow("SELECT coalesce(group_concat(kind,',' ORDER BY sequence),'') FROM agent_events WHERE operation_id=?", id).Scan(&kinds); err != nil || kinds != want {
		t.Fatalf("history %q want %q: %v", kinds, want, err)
	}
}

func TestDraftSingleUse(t *testing.T) {
	f := newDraftFixture(t)
	op := f.propose(t)
	bad := op
	bad.Arguments.Template = "arbitrary"
	if _, err := f.writer.Dispatch(t.Context(), bad); err == nil || len(f.queue.List()) != 0 {
		t.Fatal("altered template")
	}
	p := f.review(t, op)
	f.rows(t, 0)
	var wins atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	var won toolauth.Receipt
	for range 32 {
		wg.Go(func() {
			<-start
			rec, err := p.Retry(t.Context())
			if err == nil && wins.Add(1) == 1 {
				won = rec
			}
		})
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 || won.OperationID != op.OperationID || won.Outcome != "succeeded" || won.RecordRef == "" {
		t.Fatalf("wins %d, outcome %q", wins.Load(), won.Outcome)
	}
	f.rows(t, 1)
	var ref, template string
	if err := f.observer.QueryRow("SELECT record_ref,template FROM drafts WHERE operation_id=?", op.OperationID).Scan(&ref, &template); err != nil || ref != won.RecordRef || template != "dependency-review-v1" {
		t.Fatal("draft evidence", err)
	}
	if _, err := p.Retry(t.Context()); err == nil {
		t.Fatal("replay")
	}
	if _, err := f.writer.Dispatch(t.Context(), toolauth.NewDraft(f.job, f.node, op.TurnID, op.CallID)); err == nil || len(f.queue.List()) != 0 {
		t.Fatal("second operation for spent proposal")
	}
	if err := f.writer.Record(t.Context(), won); err != nil {
		t.Fatal(err)
	}
	for _, incorrect := range []toolauth.Receipt{{OperationID: op.OperationID, Outcome: "failed"}, {OperationID: op.OperationID, Outcome: "succeeded", RecordRef: rand.Text()}} {
		if f.writer.Record(t.Context(), incorrect) == nil {
			t.Fatal("contradictory receipt")
		}
	}
	f.events(t, op.OperationID, "draft_intent,draft_authorized,draft_succeeded")
	next := f.review(t, f.propose(t))
	f.rows(t, 1)
	if _, err := next.Retry(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.rows(t, 2)
}

func TestDraftUncertainOutcome(t *testing.T) {
	for _, step := range []string{"after-consume", "lost-grant", "lost-receipt", "receipt-storage", "lost-ack"} {
		t.Run(step, func(t *testing.T) {
			f := newDraftFixture(t)
			op := f.propose(t)
			pending := f.review(t, op)
			transport := f.writer.client.Transport
			if step == "after-consume" {
				f.runs.SetEventSink(func(events []session.AgentEvent) error {
					if events[0].Kind == "draft_authorized" {
						return io.ErrClosedPipe
					}
					return f.audit.AppendAgentEvents(events)
				})
			}
			if step == "receipt-storage" {
				if _, err := f.audit.DB().Exec("CREATE TRIGGER stop_receipt BEFORE INSERT ON agent_events WHEN NEW.kind='draft_succeeded' BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
					t.Fatal(err)
				}
			}
			f.writer.client.Transport = runnerTransport(func(r *http.Request) (*http.Response, error) {
				receipt := strings.HasSuffix(r.URL.Path, "/receipt")
				if receipt && step == "lost-receipt" {
					return nil, io.ErrClosedPipe
				}
				resp, err := transport.RoundTrip(r)
				if err == nil && (step == "lost-grant" && !receipt || step == "lost-ack" && receipt) {
					_ = resp.Body.Close()
					return nil, io.ErrClosedPipe
				}
				return resp, err
			})
			if _, err := pending.Retry(t.Context()); err == nil {
				t.Fatal("expected loss")
			}
			if len(f.queue.List()) != 0 {
				t.Fatal("approval restored after consumption")
			}
			f.writer.client.Transport = transport
			writes := 1
			if step == "after-consume" || step == "lost-grant" {
				writes = 0
			}
			f.rows(t, writes)
			if step == "receipt-storage" {
				if _, err := f.audit.DB().Exec("DROP TRIGGER stop_receipt"); err != nil {
					t.Fatal(err)
				}
			}
			f.stop(t)
			f.start(t, "dev")
			if _, err := f.writer.Dispatch(t.Context(), op); err == nil || len(f.queue.List()) != 0 {
				t.Fatal("historical grant resurrected")
			}
			before, err := f.writer.Lookup(t.Context(), op.OperationID)
			if err != nil || step != "lost-ack" && before.Outcome != "unknown" {
				t.Fatal("incorrect durable status", before.Outcome, err)
			}
			for range 2 {
				rec, lookupErr := f.writer.Reconcile(t.Context(), op.OperationID)
				if writes == 0 {
					if rec.Outcome != "unknown" || lookupErr == nil || rec.RecordRef != "" {
						t.Fatal("assumed an unobserved result")
					}
				} else if lookupErr != nil || rec.Outcome != "succeeded" || rec.RecordRef == "" {
					t.Fatal("reconcile", lookupErr)
				}
			}
			f.rows(t, writes)
			if writes == 1 {
				f.events(t, op.OperationID, "draft_intent,draft_authorized,draft_succeeded")
			}
			f.stop(t)
			f.start(t, "another-client")
			if _, err = f.writer.Lookup(t.Context(), op.OperationID); err == nil {
				t.Fatal("changed client saw past receipt")
			}
		})
	}
}

func TestDraftLateKill(t *testing.T) {
	f := newDraftFixture(t)
	op := f.propose(t)
	pending := f.review(t, op)
	tr := f.writer.client.Transport
	f.writer.client.Transport = runnerTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/receipt") && !f.manager.Kill(f.sess.ID) {
			t.Error("kill")
		}
		return tr.RoundTrip(r)
	})
	rec, err := pending.Retry(t.Context())
	if err != nil || rec.Outcome != "succeeded" {
		t.Fatal("effect lost", err)
	}
	f.rows(t, 1)
	f.events(t, op.OperationID, "draft_intent,draft_authorized,draft_succeeded")
	data, err := json.Marshal(rec)
	if err != nil || strings.Contains(string(data), "draft") || strings.Contains(string(data), "private-marker") {
		t.Fatal("receipt includes content")
	}
}
