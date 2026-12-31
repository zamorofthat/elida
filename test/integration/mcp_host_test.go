//go:build darwin || linux

package integration

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/mcpcatalog"
	"elida/internal/toolauth"
)

func buildCatalogHost(t *testing.T) string {
	t.Helper()
	host := filepath.Join(t.TempDir(), "elida-mcp-runner")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", host, "../../cmd/elida-mcp-runner")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build host: %v: %s", err, out)
	}
	return host
}

func TestMCPHost(t *testing.T) {
	host := buildCatalogHost(t)
	exe, pin := catalogPeer(t)
	for _, tc := range []struct {
		mode   string
		access catalogPolicy
	}{
		{"read", catalogAllow},
		{"custom_header", catalogAllow},
		{"header_mismatch", catalogAllow},
		{"reserved_header", catalogAllow},
		{"https", catalogAllow},
		{"https_wrong_name", catalogAllow},
		{"https_untrusted", catalogAllow},
		{"https_plaintext", catalogAllow},
		{"https_null", catalogAllow},
		{"exit", catalogAllow},
		{"drift", catalogAllow},
		{"review", catalogReview},
		{"review_drift", catalogReview},
		{"review_unapproved", catalogReview},
		{"review_cancel", catalogReview},
		{"denied", catalogDeny},
		{"bound_deny", catalogAllow},
		{"mismatched_deny", catalogAllow},
		{"drop", catalogAllow},
		{"malformed", catalogAllow},
		{"malformed_error", catalogAllow},
		{"unsafe", catalogAllow},
		{"tool_error", catalogAllow},
		{"lost_allow", catalogAllow},
		{"expired_grant", catalogAllow},
		{"truncated_stream", catalogAllow},
		{"multiple_calls", catalogAllow},
		{"forged", catalogAllow},
		{"losing_leg", catalogAllow},
		{"stale", catalogAllow},
		{"redirect", catalogAllow},
	} {
		mode := tc.mode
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
			f := newAgentFixtureWithCatalog(t, mode, &reg, tc.access)
			f.bind(t, "reader", "")
			f.reply.Store(mode)
			if mode == "losing_leg" {
				f.down.Store(true)
			}
			// A syntactically perfect reply without the proxy's winning leg must fail.
			proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(mode, "https") && (mode != "https" || r.TLS == nil) {
					t.Error("inference reached an unverified listener")
					return
				}
				if mode == "reserved_header" {
					t.Error("invalid bootstrap reached proxy")
				}
				if mode == "custom_header" && (r.Header.Get("X-Work-Session") != f.ticket.JobID+".reader" || r.Header.Get("X-Session-ID") != "") {
					t.Error("missing custom session header or duplicate default")
				}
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
			if mode == "https" || mode == "https_wrong_name" || mode == "https_untrusted" {
				proxy.StartTLS()
			} else {
				proxy.Start()
			}
			defer proxy.Close()
			addr, ok := proxy.Listener.Addr().(*net.TCPAddr)
			if !ok {
				t.Fatal("no proxy TCP listener")
			}
			key := f.cfg.Proxy.Auth.Keys[0].Key
			socket := f.cfg.AgentControls.Socket
			switch mode {
			case "tool_error", "lost_allow", "expired_grant", "bound_deny", "mismatched_deny":
				socket = faultSocket(t, f, mode)
			}
			bootstrap := map[string]any{
				"runner_socket": socket, "runner_token": f.token,
				"job_id": f.ticket.JobID, "node_id": f.nodes["reader"], "session_id": f.ticket.JobID + ".reader",
				"proxy_key": key, "proxy_port": addr.Port, "path": f.path,
				"executable": exe, "resource": resource, "revision": reg.Revision,
				"binary_sha256": pin, "resource_sha256": reg.ResourceSHA256,
			}
			switch mode {
			case "custom_header":
				bootstrap["session_header"] = "x-work-session"
			case "reserved_header":
				bootstrap["session_header"] = "x-elida-api-key"
			case "https", "https_wrong_name":
				cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: proxy.Certificate().Raw})
				name := "example.com"
				if mode == "https_wrong_name" {
					name = "mismatch.invalid"
				}
				bootstrap["proxy_tls"] = map[string]string{"ca_pem": string(cert), "server_name": name}
			case "https_untrusted", "https_plaintext":
				bootstrap["proxy_tls"] = map[string]string{}
			case "https_null":
				bootstrap["proxy_tls"] = nil
			case "stale":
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
			if tc.access == catalogReview {
				if !lines.Scan() || lines.Text() != `{"outcome":"approval_required"}` {
					t.Fatal("missing bounded approval challenge")
				}
				before, readErr := os.ReadFile(entries)
				pending := f.queue.List()
				if readErr != nil || len(before) != 0 || len(pending) != 1 || (mode == "review" || mode == "review_drift") && !f.queue.ReviewAs(pending[0].ID, "issuer", "oidc:reviewer", true) {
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
			case "read", "custom_header", "https", "exit", "review", "unsafe", "losing_leg":
				want, calls = "succeeded", 1
			case "lost_allow", "mismatched_deny":
				want = "authorization_unknown"
			case "expired_grant":
				want = "not_sent"
			case "tool_error":
				want, calls = "failed", 1
			case "drop", "malformed", "malformed_error":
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
			if want == "authorization_unknown" || want == "not_sent" {
				state, lookupErr := f.runner["reader"].Lookup(t.Context(), reply.Operation)
				if lookupErr != nil || state.OperationID != reply.Operation || state.Outcome != "unknown" || reply.Status != "" {
					t.Fatal("missing recoverable operation", lookupErr)
				}
				var grants, receipts int
				if err = f.history.DB().QueryRow("SELECT count(*) FILTER(WHERE kind='read_authorized'),count(*) FILTER(WHERE kind IN ('read_succeeded','read_failed')) FROM agent_events WHERE operation_id=?", reply.Operation).Scan(&grants, &receipts); err != nil || grants != 1 || receipts != 0 {
					t.Fatal("unexpected evidence", err, grants, receipts)
				}
				return
			}
			if calls == 0 {
				var grants int
				if err = f.history.DB().QueryRow("SELECT count(*) FROM agent_events WHERE kind='read_authorized'").Scan(&grants); err != nil || grants != 0 {
					t.Fatal("unexpected read grant", grants, err)
				}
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

// Only the synthetic structured denial replaces the authority. Lost and
// mismatched replies exercise recovery after a real grant.
func faultSocket(t *testing.T, f *agentFixture, mode string) string {
	t.Helper()
	socket := filepath.Join(f.dir, "post-only.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	forward := &httputil.ReverseProxy{Transport: f.client.Transport, Rewrite: func(p *httputil.ProxyRequest) {
		p.Out.URL.Scheme, p.Out.URL.Host = "http", "runner"
	}}
	forward.ModifyResponse = func(resp *http.Response) error {
		if resp.Request.URL.Path != "/v1/tool-operations/authorize" || resp.StatusCode != http.StatusOK || mode == "tool_error" {
			return nil
		}
		var grant toolauth.Decision
		err := json.UnmarshalRead(resp.Body, &grant)
		_ = resp.Body.Close()
		if err != nil || grant.Decision != "allow" {
			t.Error("missing authority decision")
			return io.ErrUnexpectedEOF
		}
		data := []byte("{")
		if mode == "expired_grant" || mode == "mismatched_deny" {
			if mode == "expired_grant" {
				grant.ExpiresAt = time.Now().Add(-time.Second)
			} else {
				grant.Decision = "deny"
				grant.Binding = strings.Repeat("0", 64)
			}
			data, err = json.Marshal(grant)
			if err != nil {
				return err
			}
		}
		resp.Body = io.NopCloser(bytes.NewReader(data))
		resp.ContentLength = int64(len(data))
		resp.Header.Set("Content-Length", fmt.Sprint(len(data)))
		return nil
	}
	srv := &http.Server{ReadHeaderTimeout: 2 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode == "bound_deny" && r.URL.Path == "/v1/tool-operations/authorize" {
			var q toolauth.Request
			if json.UnmarshalRead(r.Body, &q) != nil || !q.Valid() {
				t.Error("invalid authorization request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.MarshalWrite(w, toolauth.Decision{
				OperationID: q.Operation.OperationID, NodeID: q.Operation.NodeID,
				Binding: q.Binding(), Decision: "deny", ExpiresAt: time.Now().Add(time.Second),
			})
			return
		}
		if mode == "tool_error" && r.Method == http.MethodGet {
			t.Error("unnecessary lookup after acknowledged failure receipt")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		forward.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })
	return socket
}
