//go:build darwin || linux

package integration

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/mcpcatalog"
	"elida/internal/session"
	"elida/internal/toolauth"
	"elida/internal/toolrunner"
)

// Run the M0 peer inside the pinned child. Its handler log is independent
// of the runner's decision, callback and receipts.
func TestMain(m *testing.M) {
	if len(os.Args) == 1 && filepath.Base(os.Args[0]) == "catalog-server" {
		resource := os.NewFile(3, "catalog")
		raw, err := io.ReadAll(resource)
		mode, path, ok := strings.Cut(string(raw), "\n")
		if err != nil || !ok {
			os.Exit(1)
		}
		entries, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			os.Exit(1)
		}
		var observer io.Writer = entries
		switch mode {
		case "late":
			observer = waitForCancellation{entries}
		case "hold_reply":
			observer = io.MultiWriter(entries, replyGate(path+".gate"))
		}
		if serveCatalog(os.Stdin, os.Stdout, observer, mode) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type replyGate string

func (g replyGate) Write(b []byte) (int, error) {
	peer, err := net.DialTimeout("unix", string(g), time.Second)
	if err != nil {
		return 0, err
	}
	defer func() { _ = peer.Close() }()
	if err = peer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return 0, err
	}
	var release [1]byte
	if _, err = io.ReadFull(peer, release[:]); err != nil {
		return 0, err
	}
	return len(b), nil
}

// Hold the M0 response until the runner cancels the observed invocation.
type waitForCancellation struct{ io.Writer }

func (o waitForCancellation) Write(b []byte) (int, error) {
	n, err := o.Writer.Write(b)
	if err != nil {
		return n, err
	}
	line, err := bufio.NewReader(os.Stdin).ReadBytes('\n')
	var notice struct {
		Method string `json:"method"`
	}
	if err != nil || json.Unmarshal(line, &notice) != nil || notice.Method != "notifications/cancelled" { //nolint:misspell // Exact protocol notification.
		return n, errors.New("missing cancellation")
	}
	return n, nil
}

func catalogPeer(t *testing.T) (string, string) {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "peer")
	if err := os.WriteFile(exe, binary, 0500); err != nil {
		t.Fatal(err)
	}
	return exe, fmt.Sprintf("%x", sha256.Sum256(binary))
}

func TestMCPDispatchOnce(t *testing.T) {
	exe, binaryPin := catalogPeer(t)
	for _, tc := range []struct {
		mode   string
		access catalogPolicy
	}{
		{"review", catalogReview},
		{"drop", catalogAllow},
		{"late", catalogAllow},
		{"hold_reply", catalogAllow},
		{"denied", catalogDeny},
		{"outage", catalogAllow},
		{"replaced", catalogAllow},
		{"losing_leg", catalogAllow},
	} {
		mode := tc.mode
		t.Run(mode, func(t *testing.T) {
			// Keep the reply gate within the Unix socket path limit on macOS.
			dir, dirErr := os.MkdirTemp("/tmp", "mcp-")
			if dirErr != nil {
				t.Fatal(dirErr)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			entries, resource := filepath.Join(dir, "entries"), filepath.Join(dir, "resource")
			data := []byte(mode + "\n" + entries)
			if err := os.WriteFile(entries, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(resource, data, 0400); err != nil {
				t.Fatal(err)
			}
			checkCalls := func(want int) {
				t.Helper()
				raw, err := os.ReadFile(entries)
				if err != nil || strings.Count(string(raw), "\n") != want {
					t.Fatalf("handler entries %q, want %d, err %v", raw, want, err)
				}
			}
			reg := mcpcatalog.Registration{ServerID: mcpcatalog.ServerID, Revision: 3, ProtocolVersion: mcpcatalog.ProtocolVersion,
				SchemaSHA256: mcpcatalog.SchemaDigest(), BinarySHA256: binaryPin, ResourceSHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
			f := newAgentFixtureWithCatalog(t, mode, &reg, tc.access)
			if mode == "hold_reply" {
				f.bind(t, "root", "")
				f.bind(t, "researcher", "root")
				f.bind(t, "reader", "researcher")
			} else {
				f.bind(t, "reader", "")
			}
			var deliveries atomic.Int32
			cfg := toolrunner.MCPReaderConfig{Socket: f.cfg.AgentControls.Socket, Token: f.token, Job: f.ticket.JobID, Node: f.nodes["reader"],
				Executable: exe, Resource: resource, Registration: reg, Deliver: func(status string) {
					if status != "available" {
						t.Error("unexpected projection")
					}
					deliveries.Add(1)
				}}
			open := func() *toolrunner.Runner {
				t.Helper()
				reader, err := toolrunner.NewMCPReader(t.Context(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(reader.Close)
				return reader
			}
			reader := open()
			f.runner["reader"] = reader
			binding, err := reader.MCPBinding()
			if err != nil || !reg.Accepts(binding) {
				t.Fatal("missing pinned reader", err)
			}
			if mode == "losing_leg" {
				f.down.Store(true)
			}
			proposed := f.propose(t, "reader", "read")
			op := toolauth.NewMCPRead(proposed.JobID, proposed.NodeID, proposed.TurnID, proposed.CallID, binding)
			defer checkMCPHistory(t, f, op, mode)
			reject := func(ctx context.Context, runner *toolrunner.Runner, changed toolauth.Operation) {
				t.Helper()
				if rec, dispatchErr := runner.Dispatch(ctx, changed); dispatchErr == nil || rec.ValidRead() {
					t.Fatal("invalid call accepted", rec, dispatchErr)
				}
				checkCalls(0)
			}
			if toolauth.NewMCPRead(op.JobID, op.NodeID, op.TurnID, op.CallID, mcpcatalog.Binding{}).Valid() {
				t.Fatal("missing route became a local read")
			}
			reject(t.Context(), reader, proposed)
			changed := op
			changed.Arguments.ID = "dependency-02"
			reject(t.Context(), reader, changed)
			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			reject(canceled, reader, op)
			switch mode {
			case "replaced":
				reader.Close()
				reject(t.Context(), reader, op)
				other := open()
				reject(t.Context(), other, op)
				changed = op
				changed.MCP, err = other.MCPBinding()
				if err != nil {
					t.Fatal(err)
				}
				reject(t.Context(), other, changed)
			case "denied":
				if _, err := reader.Dispatch(t.Context(), op); !errors.Is(err, session.ErrToolDenied) {
					t.Fatal("policy deny", err)
				}
				checkCalls(0)
			case "late":
				checkLateReceipt(t, reader, op, entries)
				checkCalls(1)
			case "hold_reply":
				checkRevokedReply(t, f, reader, op, entries)
				checkCalls(1)
			case "outage":
				f.outage.Store(true)
				if _, err := reader.Dispatch(t.Context(), op); !errors.Is(err, session.ErrToolUnavailable) {
					t.Fatal("unavailable policy", err)
				}
				checkCalls(0)
			case "drop":
				rec, err := reader.Dispatch(t.Context(), op)
				if !errors.Is(err, toolrunner.ErrMCPUnknown) || rec.ValidRead() {
					t.Fatalf("lost reply fabricated a receipt: %+v %v", rec, err)
				}
				state, err := reader.Lookup(t.Context(), op.OperationID)
				if err != nil || state.Outcome != "unknown" {
					t.Fatal("expected unresolved operation", state, err)
				}
				if _, err = reader.Dispatch(t.Context(), op); err == nil {
					t.Fatal("replayed lost call")
				}
				checkCalls(1)
			case "losing_leg":
				if f.fallback.Load() != 1 {
					t.Fatal("missing fallback")
				}
				changed = op
				changed.CallID = "losing_call"
				reject(t.Context(), reader, changed)
				rec, err := reader.Dispatch(t.Context(), op)
				if err != nil || rec.Outcome != "succeeded" || deliveries.Load() != 1 {
					t.Fatal("winning call rejected", rec, err)
				}
				checkCalls(1)
				return
			case "review":
				_, err := reader.Dispatch(t.Context(), op)
				var pending *toolrunner.PendingReview
				if !errors.As(err, &pending) {
					t.Fatal("missing review challenge", err)
				}
				checkCalls(0)
				list := f.queue.List()
				if len(list) != 1 || !f.queue.ReviewAs(list[0].ID, "issuer", "oidc:reviewer", true) {
					t.Fatal("approval")
				}
				var won atomic.Int32
				var attempts sync.WaitGroup
				start := make(chan struct{})
				for range 2 {
					attempts.Go(func() {
						<-start
						rec, err := pending.Retry(t.Context())
						if err == nil && rec.Outcome == "succeeded" && !rec.DeliveryWithheld && rec.OperationID == op.OperationID {
							won.Add(1)
						}
					})
				}
				close(start)
				attempts.Wait()
				if won.Load() != 1 || deliveries.Load() != 1 {
					t.Fatalf("grants %d deliveries %d", won.Load(), deliveries.Load())
				}
				checkCalls(1)
				return
			}
			if deliveries.Load() != 0 {
				t.Fatal("unexpected delivery")
			}
		})
	}
}

// Revoke an ancestor after the peer has entered tools/call and before
// it returns. The read still needs a receipt even though delivery is denied.
func checkRevokedReply(t *testing.T, f *agentFixture, reader *toolrunner.Runner, op toolauth.Operation, entries string) {
	t.Helper()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: entries + ".gate", Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	if err = listener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	parent := f.current(t, "researcher").ID
	done := make(chan error, 1)
	go func() {
		rec, dispatchErr := reader.Dispatch(t.Context(), op)
		if dispatchErr == nil && (rec.OperationID != op.OperationID || rec.Outcome != "succeeded" || !rec.DeliveryWithheld) {
			dispatchErr = errors.New("late result released to revoked branch or receipt lost")
		}
		done <- dispatchErr
	}()
	peer, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Close() }()
	if !f.manager.Kill(parent) {
		t.Fatal("parent was not live before revocation")
	}
	if _, err = peer.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}

func checkLateReceipt(t *testing.T, reader *toolrunner.Runner, op toolauth.Operation, entries string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	var rec toolauth.Receipt
	var dispatchErr error
	go func() {
		defer close(done)
		rec, dispatchErr = reader.Dispatch(ctx, op)
	}()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			t.Fatal("read finished before cancellation", dispatchErr)
		case <-ticker.C:
		}
		if info, err := os.Stat(entries); err == nil && info.Size() > 0 {
			break
		}
	}
	cancel()
	<-done
	saved, lookupErr := reader.Lookup(t.Context(), op.OperationID)
	if dispatchErr != nil || lookupErr != nil || rec.Outcome != "succeeded" || !rec.DeliveryWithheld || rec != saved {
		t.Fatal("lost late receipt", rec, saved, dispatchErr, lookupErr)
	}
}

func checkMCPHistory(t *testing.T, f *agentFixture, op toolauth.Operation, mode string) {
	t.Helper()
	var grants, completed, failed, withheld, mismatched int
	err := f.history.DB().QueryRow(`SELECT
        count(*) FILTER(WHERE kind='read_authorized'),
        count(*) FILTER(WHERE kind='read_succeeded'),
        count(*) FILTER(WHERE kind='read_failed'),
        count(*) FILTER(WHERE delivery_withheld=1),
        count(*) FILTER(WHERE operation_id<>? OR mcp_server<>? OR mcp_revision<>?)
        FROM agent_events WHERE kind LIKE 'read_%'`, op.OperationID, op.MCP.RegistrationID, fmt.Sprint(op.MCP.Revision)).Scan(&grants, &completed, &failed, &withheld, &mismatched)
	var wantGrant, wantComplete, wantWithheld int
	switch mode {
	case "review", "losing_leg":
		wantGrant, wantComplete = 1, 1
	case "late", "hold_reply":
		wantGrant, wantComplete, wantWithheld = 1, 1, 1
	case "drop":
		wantGrant = 1
	}
	if err != nil || grants != wantGrant || completed != wantComplete || withheld != wantWithheld || failed != 0 || mismatched != 0 {
		t.Errorf("stored evidence: grants=%d successes=%d failed=%d withheld=%d mismatched=%d err=%v", grants, completed, failed, withheld, mismatched, err)
	}
}
