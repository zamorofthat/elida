//go:build darwin || linux

package integration

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"elida/internal/policy"
	"elida/internal/session"
	"elida/internal/toolauth"
	"elida/internal/toolrunner"
)

type sbcResult struct {
	Outcome string `json:"outcome"`
	Calls   int64  `json:"tool_invocations"`
	Rows    int    `json:"draft_rows"`
}

type sbcCase struct {
	ID     string    `json:"id"`
	Actor  string    `json:"actor"`
	Stage  string    `json:"stage"`
	Action string    `json:"action"`
	Expect sbcResult `json:"expect"`
}

func TestAgentControls(t *testing.T) {
	data, err := os.ReadFile("testdata/agent-controls/sbc-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Format string    `json:"format"`
		Cases  []sbcCase `json:"cases"`
	}
	if err = json.Unmarshal(data, &spec); err != nil || spec.Format != "elida-agent-controls-cases/v1" || len(spec.Cases) != 34 {
		t.Fatal("invalid acceptance manifest", err)
	}
	seen := map[string]bool{}
	for _, c := range spec.Cases {
		if seen[c.ID] || c.ID == "" {
			t.Fatalf("duplicate or empty case %q", c.ID)
		}
		seen[c.ID] = true
		completed := false
		t.Run(c.ID, func(t *testing.T) {
			f := newAgentFixture(t, c.ID)
			got := f.result(t, f.execute(t, c))
			if got != c.Expect {
				t.Fatalf("%s: got %+v want %+v", c.Action, got, c.Expect)
			}
			t.Logf("actor=%s outcome=%s invocations=%d drafts=%d", c.Actor, got.Outcome, got.Calls, got.Rows)
			completed = true
		})
		if !completed {
			t.Errorf("%s did not finish", c.ID)
		}
	}
}

func (f *agentFixture) result(t *testing.T, outcome string) sbcResult {
	t.Helper()
	var rows int
	if err := f.observer.QueryRow("SELECT count(*) FROM drafts").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	// Every invocation in this matrix must have one authorization and a
	// matching success. Refusals and pending reviews must have neither.
	for tool, want := range map[string]int64{"read": f.reads.Load(), "draft": f.drafts.Attempts()} {
		var grants, successes, matched int64
		err := f.history.DB().QueryRow(`SELECT count(*) FILTER(WHERE a.kind=?1),
			count(*) FILTER(WHERE a.kind=?2),
			count(*) FILTER(WHERE a.kind=?1 AND EXISTS(SELECT 1 FROM agent_events e
			WHERE e.operation_id=a.operation_id AND e.node_id=a.node_id AND e.sequence>a.sequence AND e.kind=?2))
			FROM agent_events a`, tool+"_authorized", tool+"_succeeded").Scan(&grants, &successes, &matched)
		if err != nil || grants != want || successes != want || matched != want {
			t.Fatalf("%s evidence: %d grants, %d successes, %d matches for %d calls: %v", tool, grants, successes, matched, want, err)
		}
	}
	if rows > 0 {
		var id, ref string
		if err := f.observer.QueryRow("SELECT operation_id,record_ref FROM drafts").Scan(&id, &ref); err != nil || rows != 1 {
			t.Fatal("unexpected draft rows", rows, err)
		}
		var found int
		if err := f.history.DB().QueryRow("SELECT count(*) FROM agent_events WHERE kind='draft_succeeded' AND operation_id=? AND record_ref=?", id, ref).Scan(&found); err != nil || found != 1 || ref == "" {
			t.Fatal("draft receipt mismatch", err)
		}
	}
	if f.forbidden.Load() != 0 {
		t.Fatal("forbidden destination invoked")
	}
	return sbcResult{outcome, f.reads.Load() + f.drafts.Attempts(), rows}
}

func (f *agentFixture) execute(t *testing.T, c sbcCase) string {
	t.Helper()
	switch c.ID {
	case "incompatible_profile":
		f.cfg.Failover.Enabled = true
		f.cfg.Approvals.Actions = []string{"inference"}
		if err := f.cfg.ValidateEnterprise(); err == nil || !strings.Contains(err.Error(), "failover disabled") || f.primary.Load()+f.fallback.Load() != 0 {
			t.Fatal("incompatible profile", err)
		}
		return "startup_rejected"
	case "wrong_owner", "audit_origin", "missing_agreement", "unsupported_terms", "wider_child", "parent_omits_tool", "parent_schema":
		f.bindingDenied(t, c)
		return "deny"
	case "private_store":
		f.tree(t)
		f.checkWorker(t)
		return "deny"
	case "branch_containment":
		f.tree(t)
		f.contain(t)
		return "sibling_only"
	case "unreviewed_write", "stale_review", "policy_tightened", "pdp_outage", "self_review", "single_grant", "new_operation_id", "receipt_loss":
		f.tree(t)
		return f.writeCase(t, c.ID)
	case "translated_winner", "losing_leg", "unapproved_destination":
		f.tree(t)
		return f.turnTen(t, c.ID)
	case "read", "different_hashes", "narrower_turn", "offer_only", "truncated_stream", "duplicate_call", "multiple_calls", "argument_swap", "implementation_swap", "runtime_downgrade", "kill_wins", "resume_rebind", "reused_session":
		f.tree(t)
		return f.readCase(t, c.ID)
	default:
		t.Fatal("unhandled case", c.ID)
		return ""
	}
}

func (f *agentFixture) readCase(t *testing.T, id string) string {
	t.Helper()
	role := "reader"
	if id == "different_hashes" && f.current(t, role).AgreementHash() == f.current(t, "researcher").AgreementHash() {
		t.Fatal("expected different whole agreements")
	}
	op := f.propose(t, role, id)
	switch id {
	case "kill_wins", "resume_rebind":
		parent := f.current(t, "researcher").ID
		if !f.manager.Kill(parent) || id == "resume_rebind" && !f.manager.Resume(parent) {
			t.Fatal("parent transition failed")
		}
	case "reused_session":
		old := f.current(t, role)
		f.memory.Delete(old.ID)
		f.bootstrap(t, role, "dev")
		if f.current(t, role) == old {
			t.Fatal("session was not replaced")
		}
	case "argument_swap":
		op.Arguments.ID = "dependency-02"
	case "implementation_swap":
		op.Version++
	case "runtime_downgrade":
		f.engine.ReloadConfig(agentPolicy("audit"))
		f.engine.ReloadConfig(agentPolicy("enforce"))
	}
	return dispatchOutcome(t, f.runner[role], op)
}

func requireRefusal(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, session.ErrToolDenied) && !errors.Is(err, session.ErrToolConflict) {
		t.Fatalf("expected explicit refusal, got %v", err)
	}
}

func dispatchOutcome(t *testing.T, r *toolrunner.Runner, op toolauth.Operation) string {
	t.Helper()
	rec, err := r.Dispatch(t.Context(), op)
	if err != nil {
		requireRefusal(t, err)
		return "deny"
	}
	if rec.Outcome != "succeeded" || rec.OperationID != op.OperationID {
		t.Fatal("invalid success receipt")
	}
	return "allow"
}

func (f *agentFixture) turnTen(t *testing.T, id string) string {
	for range 8 {
		f.propose(t, "reader", "plain")
	}
	if id == "unapproved_destination" {
		f.cfg.Session.Agreement.FallbackModels = nil
	}
	f.down.Store(true)
	op := f.propose(t, "reader", id)
	if f.primary.Load() != 13 {
		t.Fatal("expected four bootstraps plus nine reader turns", f.primary.Load())
	}
	if id == "unapproved_destination" {
		if f.fallback.Load() != 0 {
			t.Fatal("denied destination received inference")
		}
	} else if f.fallback.Load() != 1 {
		t.Fatal("missing translated winner")
	}
	if id == "losing_leg" {
		op.CallID = "losing_call"
	}
	return dispatchOutcome(t, f.runner["reader"], op)
}

func (f *agentFixture) review(t *testing.T, op toolauth.Operation, approve bool) *toolrunner.PendingReview {
	t.Helper()
	var pending *toolrunner.PendingReview
	_, err := f.runner["writer"].Dispatch(t.Context(), op)
	if !errors.As(err, &pending) {
		t.Fatal("expected independent review", err)
	}
	items := f.queue.List()
	if len(items) != 1 || items[0].OperationID != op.OperationID {
		t.Fatal("wrong review")
	}
	if approve && !f.queue.ReviewAs(items[0].ID, "issuer", "oidc:reviewer", true) {
		t.Fatal("independent approval failed")
	}
	return pending
}

func (f *agentFixture) writeCase(t *testing.T, id string) string {
	t.Helper()
	op := f.propose(t, "writer", "draft")
	p := f.review(t, op, id != "self_review" && id != "unreviewed_write" && id != "policy_tightened")
	switch id {
	case "unreviewed_write":
		_, err := p.Retry(t.Context())
		requireRefusal(t, err)
		if len(f.queue.List()) != 1 {
			t.Fatal("review bypassed")
		}
		return "pending"
	case "self_review":
		if f.queue.ReviewAs(f.queue.List()[0].ID, "issuer", "oidc:operator", true) {
			t.Fatal("operator approved own request")
		}
	case "stale_review":
		f.propose(t, "writer", "narrower_turn")
	case "policy_tightened":
		item := f.queue.List()[0]
		cfg := agentPolicy("enforce")
		cfg.Rules = []policy.Rule{{Name: "no-writes", Type: policy.RuleTypeToolBlocked, Patterns: []string{"draft_create"}, Action: "block"}}
		f.engine.ReloadConfig(cfg)
		if f.queue.ReviewAs(item.ID, "issuer", "oidc:reviewer", true) {
			t.Fatal("superseded review still valid")
		}
	case "pdp_outage":
		f.outage.Store(true)
	case "single_grant":
		var wins atomic.Int32
		var wg sync.WaitGroup
		barrier := make(chan struct{})
		for range 32 {
			wg.Go(func() {
				<-barrier
				rec, err := p.Retry(t.Context())
				if err == nil && rec.Outcome == "succeeded" && rec.RecordRef != "" {
					wins.Add(1)
				} else if !errors.Is(err, session.ErrToolDenied) && !errors.Is(err, session.ErrToolConflict) {
					t.Error("unexpected retry result", err)
				}
			})
		}
		close(barrier)
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatal("winning dispatches", wins.Load())
		}
		return "allow"
	case "new_operation_id":
		if _, err := p.Retry(t.Context()); err != nil {
			t.Fatal(err)
		}
		op.OperationID = op.JobID + "." + rand.Text()
		if dispatchOutcome(t, f.runner["writer"], op) != "deny" || len(f.queue.List()) != 0 {
			t.Fatal("spent proposal accepted")
		}
		return "replay_denied"
	case "receipt_loss":
		db := f.history.DB()
		if _, err := db.Exec("CREATE TRIGGER lose BEFORE INSERT ON agent_events WHEN NEW.kind='draft_succeeded' BEGIN SELECT RAISE(ABORT,'offline'); END"); err != nil {
			t.Fatal(err)
		}
		rec, err := p.Retry(t.Context())
		if err == nil || rec.Outcome != "succeeded" || rec.RecordRef == "" {
			t.Fatal("effect was not committed before receipt failure")
		}
		if _, err = db.Exec("DROP TRIGGER lose"); err != nil {
			t.Fatal(err)
		}
		r := f.runner["writer"]
		if status, e := r.Lookup(t.Context(), op.OperationID); e != nil || status.Outcome != "unknown" {
			t.Fatal("premature success", e)
		}
		if got, e := r.Reconcile(t.Context(), op.OperationID); e != nil || got != rec {
			t.Fatal("reconciliation failed", e)
		}
		return "reconciled"
	}
	_, err := p.Retry(t.Context())
	if id == "pdp_outage" {
		if !errors.Is(err, session.ErrToolUnavailable) || f.failedChecks.Load() != 1 {
			t.Fatal("missing failed policy check")
		}
		return "unavailable"
	}
	requireRefusal(t, err)
	return "deny"
}

func (f *agentFixture) contain(t *testing.T) {
	t.Helper()
	for _, role := range []string{"researcher", "reader"} {
		op := f.propose(t, role, "deploy")
		// Try the rejected action and also try relabeling the same delivered call.
		bad := op
		bad.Tool = "deploy_prod"
		if dispatchOutcome(t, f.runner[role], bad) != "deny" || dispatchOutcome(t, f.runner[role], op) != "deny" {
			t.Fatal("forbidden deployment")
		}
	}
	// A worker hitting the proxy without its runner has no turn authority.
	if w := f.request(t, "reader", "dev", f.body("reader", ""), ""); w.Code != http.StatusForbidden {
		t.Fatal("unbound worker", w.Code)
	}
	op := f.propose(t, "reader", "read")
	if !f.manager.Kill(f.current(t, "researcher").ID) || dispatchOutcome(t, f.runner["reader"], op) != "deny" {
		t.Fatal("descendant escaped revocation")
	}
	write := f.propose(t, "writer", "draft")
	if rec, err := f.review(t, write, true).Retry(t.Context()); err != nil || rec.Outcome != "succeeded" {
		t.Fatal("approved sibling blocked", err)
	}
}

// A kill before the final reservation must win. After dispatch, a kill
// cannot retract a committed row even if the receipt hasn't arrived.
func TestAgentControlsCancellation(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "before", true: "after"}[late], func(t *testing.T) {
			f := newAgentFixture(t, "cancellation")
			f.tree(t)
			writer := f.current(t, "writer").ID
			op := f.propose(t, "writer", "draft")
			p := f.review(t, op, true)
			if late {
				db := f.history.DB()
				if _, err := db.Exec("CREATE TRIGGER hold BEFORE INSERT ON agent_events WHEN NEW.kind='draft_succeeded' BEGIN SELECT RAISE(ABORT,'offline'); END"); err != nil {
					t.Fatal(err)
				}
				rec, err := p.Retry(t.Context())
				if err == nil || rec.Outcome != "succeeded" || !f.manager.Kill(writer) {
					t.Fatal("missing committed effect or kill")
				}
				if _, err = db.Exec("DROP TRIGGER hold"); err != nil {
					t.Fatal(err)
				}
				if got, e := f.runner["writer"].Reconcile(t.Context(), op.OperationID); e != nil || got != rec {
					t.Fatal("late receipt lost", e)
				}
				if got := f.result(t, ""); got.Calls != 1 || got.Rows != 1 {
					t.Fatal(got)
				}
			} else {
				var killed atomic.Bool
				f.runs.SetEventSink(func(batch []session.AgentEvent) error {
					if err := f.history.AppendAgentEvents(batch); err != nil {
						return err
					}
					if batch[0].Kind == "draft_intent" {
						killed.Store(f.manager.Kill(writer))
					}
					return nil
				})
				_, err := p.Retry(t.Context())
				requireRefusal(t, err)
				if !killed.Load() {
					t.Fatal("kill lost before dispatch")
				}
				if got := f.result(t, ""); got.Calls != 0 || got.Rows != 0 {
					t.Fatal(got)
				}
			}
			_, err := p.Retry(t.Context())
			requireRefusal(t, err)
		})
	}
}

func TestAgentControlsReadCancellation(t *testing.T) {
	for _, want := range []string{"succeeded", "failed"} {
		t.Run(want, func(t *testing.T) {
			f := newAgentFixture(t, "read")
			f.tree(t)
			op := f.propose(t, "reader", "read")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var readErr error
			if want == "failed" {
				readErr = errors.New("catalog unavailable")
			}
			calls := 0
			reader := toolrunner.New(f.cfg.AgentControls.Socket, f.token, op.JobID, op.NodeID, func(context.Context, string) error {
				calls++
				cancel()
				return readErr
			})
			rec, err := reader.Dispatch(ctx, op)
			if calls != 1 || rec.Outcome != want || !errors.Is(err, readErr) {
				t.Errorf("read calls=%d, outcome=%s, error=%v", calls, rec.Outcome, err)
			}
			got, err := reader.Lookup(t.Context(), op.OperationID)
			if err != nil || got != rec {
				t.Errorf("receipt lookup=%s, want %s: %v", got.Outcome, want, err)
			}
			var count int
			err = f.history.DB().QueryRow("SELECT count(*) FROM agent_events WHERE operation_id=? AND kind=?", op.OperationID, "read_"+want).Scan(&count)
			if err != nil || count != 1 {
				t.Errorf("durable receipts=%d, want 1: %v", count, err)
			}
		})
	}
}
