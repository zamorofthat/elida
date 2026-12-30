package toolrunner

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/approval"
	"elida/internal/mcpcatalog"
	"elida/internal/session"
	"elida/internal/toolauth"
)

type runnerTransport func(*http.Request) (*http.Response, error)

func (d runnerTransport) RoundTrip(r *http.Request) (*http.Response, error) { return d(r) }

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	c.cancel()
	return c.ReadCloser.Close()
}

func cancelAfterAuthorization(runner *Runner, cancel context.CancelFunc) {
	transport := runner.client.Transport
	runner.client.Transport = runnerTransport(func(r *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(r)
		if err == nil && strings.HasSuffix(r.URL.Path, "/authorize") {
			resp.Body = cancelOnClose{resp.Body, cancel}
		}
		return resp, err
	})
}

func TestRunnerEnforcesDecision(t *testing.T) {
	for _, mode := range []string{"allow", "cancel-before-read", "future", "forbidden", "redirect", "malformed", "stale", "wrong-id", "wrong-node", "wrong-binding", "duplicate", "wrong-status", "unavailable", "unknown-field", "denied"} {
		t.Run(mode, func(t *testing.T) {
			var invoked, receipts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/tool-operations/receipt" {
					receipts.Add(1)
					w.WriteHeader(204)
					return
				}
				var req toolauth.Request
				if err := json.UnmarshalRead(r.Body, &req); err != nil {
					t.Error(err)
					return
				}
				d := toolauth.Decision{Decision: "allow", NodeID: req.Operation.NodeID, OperationID: req.Operation.OperationID, Binding: req.Binding(), ExpiresAt: time.Now().UTC().Add(time.Second)}
				switch mode {
				case "forbidden":
					w.WriteHeader(403)
				case "wrong-status":
					w.WriteHeader(201)
				case "redirect":
					http.Redirect(w, r, "/redirect", http.StatusTemporaryRedirect)
					return
				case "malformed":
					_, _ = w.Write([]byte(`{"decision":"allow"}`))
					return
				case "denied":
					d.Decision = "deny"
				case "future":
					d.ExpiresAt = time.Now().UTC().Add(time.Hour)
				case "stale":
					d.ExpiresAt = time.Now().Add(-time.Second)
				case "wrong-id":
					d.OperationID += "x"
				case "wrong-node":
					d.NodeID += "x"
				case "wrong-binding":
					d.Binding += "x"
				case "duplicate", "unknown-field":
					b, _ := json.Marshal(d)
					prefix := `{"decision":"allow",`
					if mode == "unknown-field" {
						prefix = `{"approved":true,`
					}
					_, _ = w.Write(append([]byte(prefix), b[1:]...))
					return
				}
				_ = json.MarshalWrite(w, d)
			}))
			defer srv.Close()
			job := "ar_" + rand.Text()
			node := session.NodeID(rand.Text())
			runner := New("unused", "secret", job, node, func(context.Context, string) error { invoked.Add(1); return nil })
			runner.client.Transport = srv.Client().Transport
			runner.base = srv.URL
			if mode == "unavailable" {
				srv.Close()
			}
			op := toolauth.NewRead(job, node, rand.Text(), "call")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "cancel-before-read" {
				// Cancel as the runner finishes consuming a valid authorization.
				cancelAfterAuthorization(runner, cancel)
			}
			_, err := runner.Dispatch(ctx, op)
			if mode == "allow" {
				if err != nil || invoked.Load() != 1 || receipts.Load() != 1 {
					t.Fatal("allowed dispatch", err)
				}
			} else if err == nil || invoked.Load() != 0 || receipts.Load() != 0 {
				t.Fatal("unsafe dispatch")
			}
		})
	}
}

func TestWorkerCannotSelectAuthority(t *testing.T) {
	job := "ar_" + rand.Text()
	node := session.NodeID(rand.Text())
	r := New("unused", "secret", job, node, func(context.Context, string) error { t.Fatal("worker dispatched"); return nil })
	r.client.Transport = unexpectedRequest{t}
	other := toolauth.NewRead("ar_"+rand.Text(), node, rand.Text(), "other")
	if err := r.Record(t.Context(), toolauth.Receipt{OperationID: other.OperationID, Outcome: "failed"}); err == nil {
		t.Fatal("reported for wrong job")
	}
	for _, edit := range []func(*toolauth.Operation){
		func(op *toolauth.Operation) { op.NodeID = "parent" },
		func(op *toolauth.Operation) { op.JobID = "other" },
		func(op *toolauth.Operation) { op.Target = "prod" },
		func(op *toolauth.Operation) { op.Tool = "shell" },
		func(op *toolauth.Operation) { op.Arguments.ID = "other" },
	} {
		op := toolauth.NewRead(job, node, rand.Text(), "call")
		edit(&op)
		if _, err := r.Dispatch(t.Context(), op); err == nil {
			t.Fatal("worker chose authority")
		}
	}
}

type unexpectedRequest struct{ t *testing.T }

func (u unexpectedRequest) RoundTrip(*http.Request) (*http.Response, error) {
	u.t.Fatal("unexpected network request")
	return nil, nil
}

func TestMCPRefusesLocalAdapter(t *testing.T) {
	op := toolauth.NewRead("ar_"+rand.Text(), session.NodeID(rand.Text()), rand.Text(), "call")
	op.MCP = mcpcatalog.Binding{RegistrationID: mcpcatalog.ServerID, Revision: 1, Generation: rand.Text(), ContractDigest: strings.Repeat("a", 64)}
	r := New("unused", "secret", op.JobID, op.NodeID, func(context.Context, string) error { t.Fatal("unexpected local read"); return nil })
	if !op.Valid() {
		t.Fatal("expected a valid MCP read")
	}
	if _, err := r.Dispatch(t.Context(), op); !errors.Is(err, session.ErrToolDenied) {
		t.Fatal("local runner accepted MCP", err)
	}
}

type catalogProbe struct {
	catalogReader
	attempts int
}

func (p *catalogProbe) begin(context.Context, mcpcatalog.Binding) (func(), error) {
	p.attempts++
	return nil, session.ErrToolDenied
}

func TestMCPRejectsLocalOperationsBeforeDiscovery(t *testing.T) {
	job, node := "ar_"+rand.Text(), session.NodeID(rand.Text())
	r := New("unused", "secret", job, node, nil)
	r.client.Transport = unexpectedRequest{t}
	peer := &catalogProbe{}
	r.mcp = peer
	for _, op := range []toolauth.Operation{
		toolauth.NewDraft(job, node, rand.Text(), "draft"),
		toolauth.NewRead(job, node, rand.Text(), "read"),
	} {
		if !op.Valid() {
			t.Fatal("expected a valid local operation")
		}
		if _, err := r.Dispatch(t.Context(), op); !errors.Is(err, session.ErrToolDenied) {
			t.Errorf("%s: expected local refusal, got %v", op.Tool, err)
		}
		review := PendingReview{runner: r, operation: op, id: rand.Text()}
		if _, err := review.Retry(t.Context()); !errors.Is(err, session.ErrToolDenied) {
			t.Errorf("%s: expected retry refusal, got %v", op.Tool, err)
		}
	}
	if peer.attempts != 0 {
		t.Fatalf("local operations reached MCP discovery %d times", peer.attempts)
	}
}

func TestNilRunnerCannotDispatch(t *testing.T) {
	var r *Runner
	op := toolauth.NewRead("ar_"+rand.Text(), session.NodeID(rand.Text()), rand.Text(), "call")
	if _, err := r.Dispatch(t.Context(), op); !errors.Is(err, session.ErrToolDenied) {
		t.Fatal("missing runner must fail closed", err)
	}
}

func TestIncompleteReviewCannotDispatch(t *testing.T) {
	job, node := "ar_"+rand.Text(), session.NodeID(rand.Text())
	r := New("unused", "secret", job, node, func(context.Context, string) error { t.Fatal("unapproved read"); return nil })
	r.client.Transport = unexpectedRequest{t}
	op := toolauth.NewRead(job, node, rand.Text(), "call")
	bad := op
	bad.Arguments.ID = "other"
	for _, pending := range []*PendingReview{nil, {}, {runner: r, operation: op}, {runner: r, operation: bad, id: rand.Text()}} {
		if _, err := pending.Retry(t.Context()); !errors.Is(err, session.ErrToolDenied) {
			t.Fatal("incomplete review did not fail closed", err)
		}
	}
}

func TestToolReviewPrivateRetry(t *testing.T) {
	job := "ar_" + rand.Text()
	node := session.NodeID(rand.Text())
	id := rand.Text()
	var calls, reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/tool-operations/receipt" {
			if r.Header.Get(approval.Header) != "" {
				t.Error("review credential sent on receipt")
			}
			w.WriteHeader(204)
			return
		}
		var req toolauth.Request
		if json.UnmarshalRead(r.Body, &req, json.RejectUnknownMembers(true)) != nil {
			t.Error("unexpected payload")
			return
		}
		switch calls.Add(1) {
		case 1:
			if r.Header.Get(approval.Header) != "" {
				t.Error("unexpected approval")
			}
			w.WriteHeader(403)
			_ = json.MarshalWrite(w, map[string]string{"error": "approval_required", "approval_id": id})
			return
		case 2:
			if r.Header.Get(approval.Header) != id || req.Operation.Target != "catalog" {
				t.Error("unbound retry")
			}
		default:
			if r.Header.Get(approval.Header) != "" {
				t.Error("review credential leaked to another operation")
			}
		}
		_ = json.MarshalWrite(w, toolauth.Decision{Decision: "allow", OperationID: req.Operation.OperationID, NodeID: node, Binding: req.Binding(), ExpiresAt: time.Now().Add(time.Second)})
	}))
	defer srv.Close()
	r := New("unused", "runner-token", job, node, func(context.Context, string) error { reads.Add(1); return nil })
	r.client = srv.Client()
	r.base = srv.URL
	if _, err := r.Dispatch(t.Context(), toolauth.NewDraft(job, node, rand.Text(), "call")); err == nil || calls.Load() != 0 {
		t.Fatal("draft sent to read adapter")
	}
	op := toolauth.NewRead(job, node, rand.Text(), "call")
	_, err := r.Dispatch(t.Context(), op)
	var pending *PendingReview
	if !errors.As(err, &pending) || strings.Contains(err.Error(), id) || reads.Load() != 0 {
		t.Fatal("private review challenge", err)
	}
	op.Target = "other"
	if _, err = pending.Retry(t.Context()); err != nil || reads.Load() != 1 {
		t.Fatal("retry", err)
	}
	next := toolauth.NewRead(job, node, rand.Text(), "next")
	if _, err = r.Dispatch(t.Context(), next); err != nil || calls.Load() != 3 || reads.Load() != 2 {
		t.Fatal("fresh dispatch after retry", err)
	}
}
