//go:build darwin || linux

package integration

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/session"
	"elida/internal/toolauth"
)

func TestA2ACatalogHost(t *testing.T) {
	host := buildCatalogHost(t)
	for _, tc := range []struct {
		mode, outcome                 string
		cards, sends, attempts, saved int32
	}{
		{"read", "succeeded", 1, 1, 0, 0},
		{"policy_denied", "denied", 0, 0, 0, 0},
		{"mixed", "denied", 0, 0, 0, 0},
		{"stale", "denied", 0, 0, 0, 0},
		{"withdrawn", "not_sent", 1, 0, 0, 0},
		{"task", "task_observed", 1, 1, 1, 1},
		{"recover", "task_observed", 1, 1, 2, 1},
		{"offline", "task_unconfirmed", 1, 1, 2, 0},
		{"stream", "task_observed", 1, 1, 2, 2},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			var cards, sends, attempts atomic.Int32
			stream := tc.mode == "stream"
			policy := filepath.Join(t.TempDir(), "policy.json")
			peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" || r.Header.Get("X-Elida-API-Key") != "" || r.Header.Get("X-Session-ID") != "" {
					t.Error("local credential reached peer")
				}
				w.Header().Set("Content-Type", "application/json")
				if r.Method == "GET" && r.URL.Path == "/.well-known/agent-card.json" {
					cards.Add(1)
					if tc.mode == "withdrawn" {
						if err := os.Rename(policy, policy+".withdrawn"); err != nil {
							t.Error(err)
						}
					}
					_, _ = io.WriteString(w, stockCard("https://"+r.Host+"/agent", "HTTP+JSON", stream))
					return
				}
				sends.Add(1)
				path := "/agent/message:send"
				if stream {
					path = "/agent/message:stream"
				}
				if r.Method != "POST" || r.URL.Path != path {
					t.Error("unexpected remote destination")
				}
				switch tc.mode {
				case "read":
					_, _ = io.WriteString(w, `{"message":{"messageId":"reply","role":"ROLE_AGENT","parts":[{"mediaType":"application/json","data":{"status":"available"}}]}}`)
				case "stream":
					w.Header().Set("Content-Type", "text/event-stream")
					for _, state := range []string{"WORKING", "INPUT_REQUIRED"} {
						_, _ = fmt.Fprintf(w, "data: "+`{"task":{"id":"private-task","status":{"state":"TASK_STATE_%s"}}}`+"\r\r", state)
					}
				default:
					_, _ = io.WriteString(w, `{"task":{"id":"private-task","contextId":"private-conversation","status":{"state":"TASK_STATE_COMPLETED"}}}`)
				}
			}))
			defer peer.Close()
			route, raw := stockPolicy(peer.URL+"/agent", "HTTP+JSON", stream)
			access := catalogAllow
			if tc.mode == "policy_denied" {
				access = catalogDeny
			}
			f := newAgentFixtureWithRoutes(t, "a2a", nil, &route, access)
			f.runs.SetEventSink(func(events []session.AgentEvent) error {
				for _, e := range events {
					if e.Kind == "a2a_task" {
						n := attempts.Add(1)
						if tc.mode == "offline" || (tc.mode == "recover" && n == 1) {
							return errors.New("offline")
						}
					}
				}
				return f.history.AppendAgentEvents(events)
			})
			f.bind(t, "root", "")
			f.bind(t, "reader", "root")
			f.reply.Store("read")
			proxy := httptest.NewServer(f.proxy)
			defer proxy.Close()
			addr, ok := proxy.Listener.Addr().(*net.TCPAddr)
			if !ok {
				t.Fatal("missing loopback listener")
			}
			if tc.mode == "stale" {
				raw += " "
			}
			if err := os.WriteFile(policy, []byte(raw), 0400); err != nil {
				t.Fatal(err)
			}
			ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: peer.Certificate().Raw})
			b := map[string]any{
				"runner_socket": f.cfg.AgentControls.Socket, "runner_token": f.token,
				"job_id": f.ticket.JobID, "node_id": f.nodes["reader"], "session_id": f.ticket.JobID + ".reader",
				"proxy_key": f.cfg.Proxy.Auth.Keys[0].Key, "proxy_port": addr.Port, "path": f.path,
				"a2a_catalog": map[string]any{"route": route, "policy_file": policy, "stream": stream, "ca_pem": string(ca)},
			}
			if tc.mode == "mixed" {
				b["executable"] = "/unused"
			}
			config, err := json.Marshal(b)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			proc := exec.CommandContext(ctx, host)
			proc.Env = []string{"HTTPS_PROXY=http://127.0.0.1:1"}
			proc.Stdin = strings.NewReader(string(config) + "\n" + f.body("reader", "read") + "\n")
			var diagnostic bytes.Buffer
			proc.Stderr = &diagnostic
			out, exit := proc.Output()
			var result struct {
				Outcome   string `json:"outcome"`
				Operation string `json:"operation_id"`
				Status    string `json:"status"`
			}
			if ctx.Err() != nil || diagnostic.Len() != 0 || json.Unmarshal(out, &result, json.RejectUnknownMembers(true)) != nil {
				t.Fatal("unexpected host diagnostics, timeout or private output")
			}
			if result.Outcome != tc.outcome || (exit == nil) != (tc.outcome == "succeeded") || cards.Load() != tc.cards || sends.Load() != tc.sends || attempts.Load() != tc.attempts {
				t.Fatalf("outcome %q, cards %d, sends %d, writes %d", result.Outcome, cards.Load(), sends.Load(), attempts.Load())
			}
			wantStatus := ""
			if tc.mode == "read" {
				wantStatus = "available"
			}
			if (tc.cards != 0 && !toolauth.BelongsTo(result.Operation, f.ticket.JobID)) || result.Status != wantStatus {
				t.Fatal("incorrect operation or worker result")
			}
			var saved int32
			for _, e := range f.exportA2A(t).Events {
				if e.Kind == "a2a_task" {
					saved++
				}
			}
			if saved != tc.saved {
				t.Fatal("task evidence count", saved)
			}
		})
	}
}
