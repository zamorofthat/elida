//go:build darwin || linux

package integration

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/mcpcatalog"
)

func TestMCPHost(t *testing.T) {
	host := filepath.Join(t.TempDir(), "elida-mcp-runner")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", host, "../../cmd/elida-mcp-runner")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build host: %v: %s", err, out)
	}
	exe, pin := catalogPeer(t)
	for _, mode := range []string{"read", "review", "review_unapproved", "review_cancel", "denied", "drop", "unsafe", "tool_error", "truncated_stream", "multiple_calls", "forged", "losing_leg", "stale", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			entries, resource := filepath.Join(dir, "entries"), filepath.Join(dir, "resource")
			data := []byte(mode + "\n" + entries)
			if err := os.WriteFile(entries, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(resource, data, 0400); err != nil {
				t.Fatal(err)
			}
			reg := mcpcatalog.Registration{ServerID: mcpcatalog.ServerID, Revision: 3, ProtocolVersion: mcpcatalog.ProtocolVersion,
				SchemaSHA256: mcpcatalog.SchemaDigest(), BinarySHA256: pin, ResourceSHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
			fixture := mode
			if strings.HasPrefix(mode, "review_") {
				fixture = "review"
			}
			f := newAgentFixtureWithCatalog(t, fixture, &reg)
			f.bind(t, "reader", "")
			f.reply.Store(mode)
			if mode == "losing_leg" {
				f.down.Store(true)
			}
			// A syntactically perfect reply without the proxy's winning leg must fail.
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" {
					t.Error("runner token at proxy")
				}
				switch mode {
				case "forged":
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[%s]},"finish_reason":"tool_calls"}]}`, sbcCall)
				case "redirect":
					if r.URL.Path != f.path {
						t.Error("followed proxy redirect")
					}
					http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
				default:
					f.proxy.ServeHTTP(w, r)
				}
			}))
			defer proxy.Close()
			addr, ok := proxy.Listener.Addr().(*net.TCPAddr)
			if !ok {
				t.Fatal("no proxy TCP listener")
			}
			key := f.cfg.Proxy.Auth.Keys[0].Key
			bootstrap := map[string]any{
				"runner_socket": f.cfg.AgentControls.Socket, "runner_token": f.token,
				"job_id": f.ticket.JobID, "node_id": f.nodes["reader"], "session_id": f.ticket.JobID + ".reader",
				"proxy_key": key, "proxy_port": addr.Port, "path": f.path,
				"executable": exe, "resource": resource, "revision": reg.Revision,
				"binary_sha256": pin, "resource_sha256": reg.ResourceSHA256,
			}
			if mode == "stale" {
				bootstrap["revision"] = reg.Revision - 1
			}
			raw, err := json.Marshal(bootstrap)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			proc := exec.CommandContext(ctx, host)
			proc.Env = []string{"HTTP_PROXY=http://127.0.0.1:1"}
			in, err := proc.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			out, err := proc.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			var diagnostic bytes.Buffer
			proc.Stderr = &diagnostic
			if err = proc.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = in.Close()
				if proc.ProcessState == nil {
					cancel()
					_ = proc.Wait()
				}
			}()
			if _, err = fmt.Fprintf(in, "%s\n%s\n", raw, f.body("reader", mode)); err != nil {
				t.Fatal(err)
			}
			lines := bufio.NewScanner(out)
			if fixture == "review" {
				if !lines.Scan() || lines.Text() != `{"outcome":"approval_required"}` {
					t.Fatal("missing bounded approval challenge")
				}
				before, readErr := os.ReadFile(entries)
				pending := f.queue.List()
				if readErr != nil || len(before) != 0 || len(pending) != 1 || mode == "review" && !f.queue.ReviewAs(pending[0].ID, "issuer", "oidc:reviewer", true) {
					t.Fatal("approval or premature dispatch")
				}
				if mode == "review_cancel" {
					if err = proc.Process.Signal(os.Interrupt); err != nil {
						t.Fatal(err)
					}
					// Keep the operator pipe open to check that shutdown interrupts the wait.
					timeout := time.AfterFunc(4*time.Second, func() { _ = in.Close() })
					defer func() {
						if !timeout.Stop() {
							t.Error("blocked on operator input after cancellation")
						}
					}()
				} else if _, err = io.WriteString(in, "retry\n"); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "review_cancel" {
				_ = in.Close()
			}
			var reply struct {
				Withheld  bool   `json:"delivery_withheld"`
				Outcome   string `json:"outcome"`
				Status    string `json:"status"`
				Operation string `json:"operation_id"`
			}
			if !lines.Scan() || json.Unmarshal(lines.Bytes(), &reply, json.RejectUnknownMembers(true)) != nil || lines.Scan() || lines.Err() != nil {
				t.Fatal("unexpected host output")
			}
			exit := proc.Wait()
			if diagnostic.Len() != 0 || ctx.Err() != nil {
				t.Fatal("unexpected host diagnostics or timeout")
			}
			want, calls := "denied", 0
			switch mode {
			case "read", "review", "unsafe", "losing_leg":
				want, calls = "succeeded", 1
			case "tool_error":
				want, calls = "failed", 1
			case "drop":
				want, calls = "unknown", 1
			}
			got, readErr := os.ReadFile(entries)
			if readErr != nil || strings.Count(string(got), "\n") != calls || reply.Outcome != want || (exit == nil) != (want == "succeeded") {
				t.Fatalf("outcome %q exit %v handler entries %d, want %q %d", reply.Outcome, exit, strings.Count(string(got), "\n"), want, calls)
			}
			wantStatus := ""
			if want == "succeeded" && mode != "unsafe" {
				wantStatus = "available"
			}
			if reply.Status != wantStatus || reply.Withheld != (mode == "unsafe") {
				t.Fatal("unexpected projection or withholding")
			}
			if calls == 0 && reply.Operation != "" {
				t.Fatal("exposed an identifier on denial")
			}
			if calls != 0 {
				var grants, receipts, matched int
				err = f.history.DB().QueryRow(`SELECT
                    count(*) FILTER(WHERE kind='read_authorized'),
                    count(*) FILTER(WHERE kind IN ('read_succeeded','read_failed')),
                    count(*) FILTER(WHERE kind=? AND delivery_withheld=?)
                    FROM agent_events WHERE operation_id=?`, "read_"+want, reply.Withheld, reply.Operation).Scan(&grants, &receipts, &matched)
				expected := 1
				if want == "unknown" {
					expected = 0
				}
				if err != nil || grants != 1 || receipts != expected || matched != expected {
					t.Fatal("mismatched host evidence", grants, receipts, matched, err)
				}
			}
		})
	}
}
