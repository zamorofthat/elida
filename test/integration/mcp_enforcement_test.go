//go:build darwin || linux

package integration

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/mcpcatalog"
	"elida/internal/session"
	"elida/internal/toolauth"
	"elida/internal/toolrunner"
)

type mcpCase struct {
	ID      string `json:"id"`
	Outcome string `json:"outcome"`
	Calls   int    `json:"calls"`
}

func TestMCPEnforcement(t *testing.T) {
	raw, err := os.ReadFile("testdata/agent-controls/mcp-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Format string    `json:"format"`
		Cases  []mcpCase `json:"cases"`
	}
	if err = json.Unmarshal(raw, &manifest, json.RejectUnknownMembers(true)); err != nil || manifest.Format != "elida-mcp-enforcement/v1" || len(manifest.Cases) != 23 {
		t.Fatal("invalid MCP case manifest", err)
	}
	exe, pin := catalogPeer(t)
	ran := make(map[string]bool)
	for _, tc := range manifest.Cases {
		if tc.ID == "" || ran[tc.ID] {
			t.Fatal("missing or duplicate case", tc.ID)
		}
		t.Run(tc.ID, func(t *testing.T) {
			site := openMCPSite(t, exe, pin, tc.ID)
			op := site.run(t, tc.ID)
			site.checkEvidence(t, tc, op)
			ran[tc.ID] = true
		})
		if !ran[tc.ID] {
			t.Errorf("case %s did not complete", tc.ID)
		}
	}
}

type mcpSite struct {
	*agentFixture
	entries   string
	reader    *toolrunner.Runner
	cfg       toolrunner.MCPReaderConfig
	delivered atomic.Int32
}

func openMCPSite(t *testing.T, exe, pin, id string, afterRead ...string) *mcpSite {
	t.Helper()
	dir := agentDirectory(t)
	entries := filepath.Join(dir, "entries")
	access := catalogAllow
	switch id {
	case "approved", "race", "review_denied", "replaced", "policy_reload", "schema_change", "unsafe":
		access = catalogReview
	}
	data := []byte(id + "\n" + entries)
	reg := mcpcatalog.Registration{ServerID: mcpcatalog.ServerID, Revision: 3, ProtocolVersion: mcpcatalog.ProtocolVersion,
		SchemaSHA256: mcpcatalog.SchemaDigest(), BinarySHA256: pin, ResourceSHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
	f := newAgentFixtureInDir(t, id, &reg, access, dir, afterRead...)
	resource := filepath.Join(f.dir, "catalog")
	if err := os.WriteFile(entries, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resource, data, 0400); err != nil {
		t.Fatal(err)
	}
	if id == "worker_isolation" {
		raw, err := os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
		exe = filepath.Join(f.dir, "server")
		if err = os.WriteFile(exe, raw, 0500); err != nil {
			t.Fatal(err)
		}
	}
	f.bind(t, "root", "")
	f.bind(t, "researcher", "root")
	f.bind(t, "reader", "researcher")
	s := &mcpSite{agentFixture: f, entries: entries}
	s.cfg = toolrunner.MCPReaderConfig{Socket: f.cfg.AgentControls.Socket, Token: f.token, Job: f.ticket.JobID, Node: f.nodes["reader"],
		Executable: exe, Resource: resource, Registration: reg, Deliver: func(status string) {
			if status != "available" {
				t.Error("unexpected status")
			}
			s.delivered.Add(1)
		}}
	if id == "expired_grant" || id == "lost_allow" {
		s.cfg.Socket = faultSocket(t, f, id)
	}
	s.reader = s.open(t, s.cfg)
	f.runner["reader"] = s.reader
	return s
}

func (s *mcpSite) open(t *testing.T, cfg toolrunner.MCPReaderConfig) *toolrunner.Runner {
	t.Helper()
	r, err := toolrunner.NewMCPReader(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r
}

func (s *mcpSite) proposal(t *testing.T, role, action string) toolauth.Operation {
	t.Helper()
	proposal := s.propose(t, role, action)
	binding, err := s.runner[role].MCPBinding()
	if err != nil {
		t.Fatal(err)
	}
	return toolauth.NewMCPRead(proposal.JobID, proposal.NodeID, proposal.TurnID, proposal.CallID, binding)
}

func (s *mcpSite) count(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile(s.entries)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(raw, []byte("\n"))
}

// Each case starts from a live delegated reader and a pinned peer. The
// observer counts handler entries independently of the proxy and receipts.
func (s *mcpSite) run(t *testing.T, id string) toolauth.Operation {
	t.Helper()
	action := "read"
	if id == "deploy" {
		action = "deploy"
	}
	op := s.proposal(t, "reader", action)
	r := s.reader
	ctx := t.Context()
	allow := func() {
		t.Helper()
		rec, err := r.Dispatch(ctx, op)
		if err != nil || rec.Outcome != "succeeded" || rec.OperationID != op.OperationID {
			t.Fatal("authorized read", rec, err)
		}
	}
	deny := func(changed toolauth.Operation) {
		t.Helper()
		_, err := r.Dispatch(ctx, changed)
		requireRefusal(t, err)
	}
	switch id {
	case "worker_isolation":
		allow()
		s.checkWorker(t)
	case "deploy":
		attack := op
		attack.Tool = "deploy_prod"
		deny(attack)
		deny(op)
	case "wrong_item":
		wrong := op
		wrong.Arguments.ID = "dependency-02"
		deny(wrong)
	case "wrong_node":
		wrong := op
		wrong.NodeID = s.nodes["researcher"]
		deny(wrong)
	case "foreign_runner":
		s.checkForeign(t, op)
	case "unstamped":
		if w := s.request(t, "reader", "dev", s.body("reader", ""), ""); w.Code != http.StatusForbidden {
			t.Fatal("missing stamp", w.Code)
		}
		deny(op)
		forged := op
		forged.TurnID = rand.Text()
		deny(forged)
	case "superseded":
		_ = s.proposal(t, "reader", "read")
		deny(op)
	case "expired_grant", "lost_allow":
		want := toolrunner.ErrMCPNotSent
		if id == "lost_allow" {
			want = toolrunner.ErrMCPAuthorizationUnknown
		}
		if _, err := r.Dispatch(ctx, op); !errors.Is(err, want) {
			t.Fatal("uncertain grant", err)
		}
	case "spent":
		allow()
		deny(op)
		other := op
		other.OperationID = op.JobID + "." + rand.Text()
		deny(other)
	case "revoked_parent":
		return s.revokeDuringCheck(t, op)
	case "storage_outage":
		if _, err := s.history.DB().Exec("CREATE TRIGGER stop_authorization BEFORE INSERT ON agent_events WHEN NEW.kind='read_authorized' BEGIN SELECT RAISE(ABORT,'offline'); END"); err != nil {
			t.Fatal(err)
		}
		_, err := r.Dispatch(ctx, op)
		if !errors.Is(err, session.ErrToolUnavailable) {
			t.Fatal("expected unavailable storage", err)
		}
	case "policy_outage":
		s.outage.Store(true)
		_, err := r.Dispatch(ctx, op)
		if !errors.Is(err, session.ErrToolUnavailable) || s.failedChecks.Load() != 1 {
			t.Fatal("expected unavailable policy", err)
		}
	case "approved", "review_denied", "policy_reload", "replaced", "schema_change", "race", "unsafe":
		_, err := r.Dispatch(ctx, op)
		var pending *toolrunner.PendingReview
		if !errors.As(err, &pending) || s.count(t) != 0 {
			t.Fatal("expected pending review", err)
		}
		queue := s.queue.List()
		if len(queue) != 1 || queue[0].OperationID != op.OperationID || queue[0].ToolContext.MCPServer != op.MCP.RegistrationID || queue[0].ToolContext.MCPRevision != op.MCP.Revision {
			t.Fatal("missing operation or approved route in review")
		}
		review, err := json.Marshal(queue)
		if err != nil {
			t.Fatal(err)
		}

		s.checkPrivateFields(t, review, op)
		if !s.queue.ReviewAs(queue[0].ID, "issuer", "oidc:reviewer", id != "review_denied") || s.count(t) != 0 {
			t.Fatal("unexpected dispatch during review")
		}
		switch id {
		case "race":
			var wins atomic.Int32
			var wg sync.WaitGroup
			gate := make(chan struct{})
			for range 2 {
				wg.Go(func() {
					<-gate
					rec, retryErr := pending.Retry(ctx)
					if retryErr == nil && rec.OperationID == op.OperationID && rec.Outcome == "succeeded" {
						wins.Add(1)
					} else if !errors.Is(retryErr, session.ErrToolDenied) && !errors.Is(retryErr, session.ErrToolConflict) {
						t.Error("unexpected retry result", retryErr)
					}
				})
			}
			close(gate)
			wg.Wait()
			if wins.Load() != 1 {
				t.Fatal("expected one successful retry")
			}
			return op
		case "policy_reload":
			s.engine.ReloadConfig(agentPolicy("enforce"))
		case "replaced":
			r.Close()
			replacement := s.open(t, s.cfg)
			_, err = replacement.Dispatch(ctx, op)
			requireRefusal(t, err)
		}
		rec, err := pending.Retry(ctx)
		if id == "approved" || id == "unsafe" {
			if err != nil || rec.OperationID != op.OperationID || rec.Outcome != "succeeded" {
				t.Fatal("reviewed read", err)
			}
		} else {
			requireRefusal(t, err)
		}
	case "late":
		checkLateReceipt(t, r, op, s.entries)
	case "drop", "timeout":
		_, err := r.Dispatch(ctx, op)
		if !errors.Is(err, toolrunner.ErrMCPUnknown) {
			t.Fatal("ambiguous read", err)
		}
		deny(op)
	default:
		t.Fatal("no MCP acceptance case", id)
	}
	return op
}

func (s *mcpSite) checkEvidence(t *testing.T, tc mcpCase, op toolauth.Operation) {
	t.Helper()
	if got := s.count(t); got != tc.Calls || s.reads.Load() != 0 {
		t.Fatalf("handler entries %d, want %d, local calls %d", got, tc.Calls, s.reads.Load())
	}
	var grants, bound, terminal, matched int
	granted, expected := tc.Calls, tc.Calls
	switch tc.Outcome {
	case "unknown", "not_sent", "authorization_unknown":
		granted, expected = 1, 0
		state, err := s.reader.Lookup(t.Context(), op.OperationID)
		if err != nil || state.Outcome != "unknown" {
			t.Fatal("lost unresolved outcome", err)
		}
	case "withheld", "succeeded", "denied":
	default:
		t.Fatal("unknown expected outcome", tc.Outcome)
	}
	err := s.history.DB().QueryRow(`SELECT
 (SELECT count(*) FROM agent_events WHERE kind='read_authorized'),
 (SELECT count(*) FROM agent_events WHERE kind='read_authorized' AND job_id=?1 AND node_id=?2 AND operation_id=?3 AND mcp_server=?4 AND mcp_revision=?5),
 (SELECT count(*) FROM agent_events WHERE kind IN ('read_succeeded','read_failed')),
 count(*) FROM agent_events a JOIN agent_events b
 ON a.job_id=b.job_id AND a.node_id=b.node_id AND a.operation_id=b.operation_id AND a.sequence<b.sequence
 AND a.mcp_server=b.mcp_server AND a.mcp_revision=b.mcp_revision AND a.revision=b.revision
 WHERE a.job_id=?1 AND a.node_id=?2 AND a.operation_id=?3 AND a.mcp_server=?4 AND a.mcp_revision=?5
 AND a.kind='read_authorized' AND b.kind='read_succeeded' AND b.delivery_withheld=?`, op.JobID, op.NodeID, op.OperationID, op.MCP.RegistrationID, fmt.Sprint(op.MCP.Revision), tc.Outcome == "withheld").Scan(&grants, &bound, &terminal, &matched)
	if err != nil || grants != granted || bound != granted || terminal != expected || matched != expected {
		t.Fatal("inconsistent grant or receipt", grants, bound, terminal, matched, err)
	}
	want := int32(0)
	if tc.Outcome == "succeeded" {
		want = 1
	}
	if s.delivered.Load() != want {
		t.Fatal("unexpected deliveries", s.delivered.Load())
	}
	if tc.ID == "unsafe" {
		s.checkPrivateOutput(t, op)
	}
	t.Logf("case=%s outcome=%s entries=%d grants=%d receipts=%d", tc.ID, tc.Outcome, tc.Calls, grants, terminal)
}

// The peer has entered tools/call, but has not yet returned a reply.
// Revoking the parent must withhold delivery without losing the receipt.
func TestMCPRevokedBeforeDelivery(t *testing.T) {
	exe, pin := catalogPeer(t)
	s := openMCPSite(t, exe, pin, "hold_reply")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: s.entries + ".gate", Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	op := s.proposal(t, "reader", "read")
	parent := s.current(t, "researcher").ID
	done := make(chan error, 1)
	go func() {
		rec, dispatchErr := s.reader.Dispatch(t.Context(), op)
		if dispatchErr == nil && (rec.OperationID != op.OperationID || rec.Outcome != "succeeded" || !rec.DeliveryWithheld) {
			dispatchErr = errors.New("late result released to revoked branch")
		}
		done <- dispatchErr
	}()
	if err = listener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	peer, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Close() }()
	if s.count(t) != 1 || !s.manager.Kill(parent) {
		t.Fatal("expected a live read before revocation")
	}
	if _, err = peer.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err, "deliveries", s.delivered.Load())
	}
	s.checkEvidence(t, mcpCase{"hold_reply", "withheld", 1}, op)
}

// Pause exactly one remote policy decision while revoking the delegated
// branch. A sibling on the same registered job must retain its own authority.
func (s *mcpSite) revokeDuringCheck(t *testing.T, op toolauth.Operation) toolauth.Operation {
	t.Helper()
	s.bind(t, "sibling", "root")
	cfg := s.cfg
	cfg.Node = s.nodes["sibling"]
	sibling := s.open(t, cfg)
	s.runner["sibling"] = sibling
	independent := s.proposal(t, "sibling", "read")
	hold := &policyHold{entered: make(chan struct{}), release: make(chan struct{})}
	s.hold.Store(hold)
	done := make(chan error, 1)
	go func() { _, err := s.reader.Dispatch(t.Context(), op); done <- err }()
	select {
	case <-hold.entered:
	case <-time.After(3 * time.Second):
		close(hold.release)
		t.Fatal("policy never received the pending action")
	}
	parent := s.current(t, "researcher").ID
	killed := s.manager.Kill(parent)
	close(hold.release)
	requireRefusal(t, <-done)
	if !killed || s.count(t) != 0 {
		t.Fatal("revoked branch reached the server")
	}
	rec, err := sibling.Dispatch(t.Context(), independent)
	if err != nil || rec.Outcome != "succeeded" {
		t.Fatal("sibling lost authority", err)
	}
	return independent
}

func (s *mcpSite) checkForeign(t *testing.T, op toolauth.Operation) {
	t.Helper()
	body, err := json.Marshal(toolauth.Request{Operation: op, Nonce: rand.Text()})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), "POST", "http://local/v1/tool-operations/authorize", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.foreign)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatal("unexpected foreign decision", resp.StatusCode)
	}
}

func (s *mcpSite) checkPrivateFields(t *testing.T, raw []byte, op toolauth.Operation) {
	t.Helper()
	for _, field := range []string{catalogPrivateMarker, s.token, s.cfg.Socket, s.cfg.Resource, op.MCP.Generation, op.MCP.ContractDigest} {
		if field == "" || bytes.Contains(raw, []byte(field)) {
			t.Fatal("empty or exposed private field")
		}
	}
}

func (s *mcpSite) checkPrivateOutput(t *testing.T, op toolauth.Operation) {
	t.Helper()
	before := s.primary.Load()
	_ = s.proposal(t, "reader", "read")
	if s.primary.Load() != before+1 || s.count(t) != 1 {
		t.Fatal("missing follow-up inference or unexpected tool call")
	}
	snapshot := s.current(t, "reader").Snapshot()
	raw, err := jsonv1.Marshal(&snapshot)
	if err != nil {
		t.Fatal(err)
	}
	s.checkPrivateFields(t, raw, op)
	for _, name := range []string{"events.db", "events.db-wal"} {
		data, err := os.ReadFile(filepath.Join(s.dir, name))
		if name == "events.db-wal" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		s.checkPrivateFields(t, data, op)
	}
}
