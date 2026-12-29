//go:build unix

package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/instruction"
	"elida/internal/instructionstore"
	"elida/internal/policy"
	"elida/internal/runnerapi"
	"elida/internal/session"
	"elida/internal/storage"
	"elida/internal/toolauth"
	"elida/internal/toolrunner"
)

const catalogCall = `{"id":"call_1","type":"function","function":{"name":"catalog_read","arguments":"{\"id\":\"dependency-01\"}"}}`
const catalogReply = `{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[` + catalogCall + `]},"finish_reason":"tool_calls"}]}`
const catalogStream = "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"catalog_read","arguments":"{\"id\":"}}]}}]}` + "\n\n" +
	"data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"dependency-01\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"

func readFixture(t *testing.T, runs *session.AgentRuns, n session.NodeView) (*toolrunner.Runner, *atomic.Int32, *storage.SQLiteStore) {
	t.Helper()
	bind, reads, store := catalogRunners(t, runs)
	return bind(n), reads, store
}

func catalogRunners(t *testing.T, runs *session.AgentRuns) (func(session.NodeView) *toolrunner.Runner, *atomic.Int32, *storage.SQLiteStore) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "t1-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	store, err := storage.NewSQLiteStore(filepath.Join(dir, "audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	runs.SetEventSink(store.AppendAgentEvents)
	if err = runs.EnableToolAuthorization(5 * time.Minute); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "runner.sock")
	server, err := runnerapi.Listen(socket, toolauth.Service{Runs: runs}, map[string]string{"local": "runner-key"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve() }()
	t.Cleanup(func() {
		if stopErr := server.Shutdown(context.Background()); stopErr != nil {
			t.Error(stopErr)
		}
		if serveErr := <-done; serveErr != nil {
			t.Error(serveErr)
		}
	})
	var reads atomic.Int32
	catalog := map[string]string{"dependency-01": "fixture-42"}
	read := func(_ context.Context, id string) error {
		reads.Add(1)
		if catalog[id] != "fixture-42" {
			return errors.New("unexpected catalog lookup")
		}
		return nil
	}
	bind := func(n session.NodeView) *toolrunner.Runner {
		return toolrunner.New(socket, "runner-key", n.JobID, n.NodeID, read)
	}
	return bind, &reads, store
}

func TestToolTurnDispatch(t *testing.T) {
	for _, mode := range []string{"read", "stream", "truncated", "text", "narrower", "duplicate", "multi", "altered", "wrong-body", "wrong-id", "missing-end", "replay", "interrupted", "bad-schema", "blocked", "ambiguous", "conflicting", "mixed-stream", "choice", "runtime-downgrade", "risk"} {
		t.Run(mode, func(t *testing.T) {
			p, _, _ := stickyPair(t)
			response := catalogReply
			payload := catalogBody
			contentType := "application/json"
			if mode == "stream" || mode == "truncated" || mode == "mixed-stream" {
				payload = strings.Replace(payload, "{", `{"stream":true,`, 1)
				contentType = "text/event-stream"
				response = catalogStream
			}
			p.router.GetDefaultBackend().Transport.RegisterProtocol("http", burstTransport(func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				for _, k := range []string{"X-Session-ID", "X-Elida-Agent-Turn", "X-Elida-API-Key", "X-Elida-Approval-ID"} {
					if r.Header.Get(k) != "" {
						t.Errorf("leaked %s", k)
					}
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Request: r, Body: io.NopCloser(strings.NewReader(response))}, nil
			}))
			const path = "/v1/chat/completions"
			runs, node, request := startToolRun(t, p, path, payload)
			runner, reads, store := readFixture(t, runs, node)
			switch mode {
			case "choice":
				response = strings.Replace(response, `"index":0`, `"index":1`, 1)
			case "mixed-stream":
				response = strings.Replace(response, `{"choices"`, `{"id":"a","choices"`, 1)
				response = strings.Replace(response, `{"choices"`, `{"id":"b","choices"`, 1)
			case "truncated":
				response = strings.Split(response, "data: [DONE]")[0]
			case "narrower":
				payload = strings.Split(payload, `,"tools":`)[0] + "}"
			case "text":
				response = openAIReply
			case "multi", "duplicate":
				second := catalogCall
				if mode == "multi" {
					second = strings.Replace(second, "call_1", "call_2", 1)
				}
				response = strings.Replace(response, catalogCall, catalogCall+","+second, 1)
			case "altered":
				response = strings.Replace(response, "dependency-01", "dependency-02", 1)
			case "bad-schema":
				payload = strings.Replace(payload, "dependency-01", "dependency-02", 1)
			case "wrong-id":
				response = strings.Replace(response, "call_1", "call_2", 1)
			case "missing-end":
				response = strings.Replace(response, `"finish_reason":"tool_calls"`, `"finish_reason":"length"`, 1)
			case "ambiguous":
				response = strings.Replace(response, `"id":"call_1"`, `"id":"x","id":"call_1"`, 1)
			case "blocked":
				runs.SetEventSink(func([]session.AgentEvent) error { return io.ErrClosedPipe })
			}
			grant, err := runner.Reserve(t.Context(), path, []byte(payload))
			if err != nil {
				t.Fatal(err)
			}
			if mode == "wrong-body" {
				payload += " "
			}
			req := request(payload, grant.TurnID)
			req.Header.Set("X-Elida-Approval-ID", "private")
			if mode == "interrupted" {
				p.ServeHTTP(&failedAgentWriter{httptest.NewRecorder()}, req)
			} else {
				w := serve(p, req)
				if mode == "wrong-body" || mode == "bad-schema" {
					if w.Code != 403 {
						t.Fatal("wrong request forwarded", w.Code)
					}
				} else if w.Code != 200 {
					t.Fatal(w.Code, w.Body.String())
				}
			}
			op := toolauth.NewRead(node.JobID, node.NodeID, grant.TurnID, "call_1")
			switch mode {
			case "conflicting":
				conflict := request(payload, "")
				conflict.Header.Add("X-Session-ID", conflict.Header.Get("X-Session-ID"))
				if w := serve(p, conflict); w.Code != 403 {
					t.Fatal("ambiguous request accepted")
				}
			case "runtime-downgrade":
				p.policy.ReloadConfig(policy.Config{Enabled: true, Mode: "audit"})
				p.policy.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce"})
			case "risk":
				sid := session.NamedSessionID("alice", node.JobID+".reader", "")
				p.policy.AddExternalRiskPoints(sid, 100, "late finding")
				if !p.policy.ShouldBlockByRisk(sid) {
					t.Fatal("test did not engage the risk ladder")
				}
			}
			if mode == "replay" {
				if w := serve(p, request(payload, grant.TurnID)); w.Code != 403 {
					t.Fatal("replayed request")
				}
			}
			var wg sync.WaitGroup
			var allowed atomic.Int32
			copies := 1
			if mode == "read" {
				copies = 32
			}
			for range copies {
				wg.Go(func() {
					if _, dispatchErr := runner.Dispatch(t.Context(), op); dispatchErr == nil {
						allowed.Add(1)
					}
				})
			}
			wg.Wait()
			if mode != "read" && mode != "stream" {
				if reads.Load() != 0 || allowed.Load() != 0 {
					t.Errorf("unauthorized invocation")
				}
				return
			}
			if reads.Load() != 1 || allowed.Load() != 1 {
				t.Fatalf("got %d reads, %d receipts", reads.Load(), allowed.Load())
			}
			result, err := runner.Lookup(t.Context(), op.OperationID)
			if err != nil || result.Outcome != "succeeded" || runner.Record(t.Context(), result) != nil {
				t.Fatal("missing or non-idempotent receipt", err)
			}
			result.Outcome = "failed"
			if runner.Record(t.Context(), result) == nil {
				t.Fatal("accepted contradictory receipt")
			}
			var events int
			if err = store.DB().QueryRow("SELECT count(*) FROM agent_events WHERE operation_id=? AND kind IN ('read_intent','read_authorized','read_succeeded')", op.OperationID).Scan(&events); err != nil || events != 3 {
				t.Fatal(events, err)
			}
			if _, err = runner.Dispatch(t.Context(), toolauth.NewRead(node.JobID, node.NodeID, grant.TurnID, "call_1")); err == nil || reads.Load() != 1 {
				t.Fatal("spent twice")
			}
		})
	}
}

func TestToolTurnTranslatedWinner(t *testing.T) {
	for _, mode := range []string{"winner", "destination", "malformed-native"} {
		t.Run(mode, func(t *testing.T) {
			reply := catalogReply
			if mode == "malformed-native" {
				reply = strings.Replace(reply, `"id":"call_1"`, `"id":"old","id":"call_1"`, 1)
			}
			p, primary, sent := crossPair(t, 200, "application/json", reply, allowCrossFormat("fallback"), approvedFallback)
			p.config.Session.Agreement.FallbackModels = map[string]map[string]string{"alice": {"fallback": "fb-model"}}
			const body = `{"model":"claude-test","max_tokens":128,"messages":[{"role":"user","content":"read"}],"tools":[{"name":"catalog_read","input_schema":` + catalogSchema + `}]}`
			const path = "/v1/messages"
			runs, node, request := startToolRun(t, p, path, body)
			runner, reads, _ := readFixture(t, runs, node)
			var grant session.ToolTurnGrant
			for turn := 2; turn <= 10; turn++ {
				if turn == 10 {
					primary.down.Store(true)
					// The failed primary emits a recognizable tool call. Only
					// the translated winner can supply an eligible proposal.
					if mode == "winner" {
						p.router.GetDefaultBackend().Transport.RegisterProtocol("http", burstTransport(func(r *http.Request) (*http.Response, error) {
							_ = r.Body.Close()
							const lost = `{"type":"message","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","name":"catalog_read","id":"losing_call","input":{"id":"dependency-01"}}]}`
							return &http.Response{StatusCode: 500, Header: http.Header{"Content-Type": {"application/json"}}, Request: r, Body: io.NopCloser(strings.NewReader(lost))}, nil
						}))
					}
					if mode == "destination" {
						p.config.Session.Agreement.FallbackModels = nil
					}
				}
				var err error
				grant, err = runner.Reserve(t.Context(), path, []byte(body))
				if err != nil {
					t.Fatal(turn, err)
				}
				w := serve(p, request(body, grant.TurnID))
				if w.Code != 200 && mode != "destination" {
					t.Fatal(turn, w.Code, w.Body.String())
				}
			}
			if mode == "winner" {
				if _, badErr := runner.Dispatch(t.Context(), toolauth.NewRead(node.JobID, node.NodeID, grant.TurnID, "losing_call")); badErr == nil || reads.Load() != 0 {
					t.Fatal("lost-leg call accepted")
				}
			}
			_, err := runner.Dispatch(t.Context(), toolauth.NewRead(node.JobID, node.NodeID, grant.TurnID, "call_1"))
			if mode == "winner" {
				if err != nil || reads.Load() != 1 || len(sent()) != 1 {
					t.Fatal(err, reads.Load(), len(sent()))
				}
				if sent()[0].header.Get("X-Elida-Agent-Turn") != "" || sent()[0].header.Get("X-Session-ID") != "" {
					t.Fatal("runner identity on fallback")
				}
			} else if err == nil || reads.Load() != 0 || mode == "destination" && len(sent()) != 0 {
				t.Fatal("unauthorized fallback")
			}
		})
	}
}

func TestToolTurnCapturePrivacy(t *testing.T) {
	for _, stream := range []bool{false, true} {
		p, _, _ := stickyPair(t)
		p.captureAll = true
		p.captureBuffer = NewCaptureBuffer(1<<16, 10)
		payload, reply, media := catalogBody, catalogReply, "application/json"
		if stream {
			payload = strings.Replace(payload, "{", `{"stream":true,`, 1)
			reply, media = catalogStream, "text/event-stream"
		}
		payload = strings.Replace(payload, `"content":"read"`, `"content":"private-marker"`, 1)
		reply = strings.Replace(reply, "dependency-01", "private-marker", 1)
		p.router.GetDefaultBackend().Transport.RegisterProtocol("http", burstTransport(func(r *http.Request) (*http.Response, error) {
			_ = r.Body.Close()
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {media}}, Request: r, Body: io.NopCloser(strings.NewReader(reply))}, nil
		}))
		_, node, _ := startToolRun(t, p, "/v1/chat/completions", payload)
		sid := session.NamedSessionID("alice", node.JobID+".reader", "")
		if got := p.captureBuffer.PeekContent(sid); len(got) != 0 {
			t.Error("private chat in capture output")
		}
		s, _ := p.manager.Get(sid)
		snap := s.Snapshot()
		for _, call := range snap.ToolCallHistory {
			if len(call.Arguments) > 0 {
				t.Error("tool arguments in session history")
			}
		}
		if snap.ToolCalls == 0 {
			t.Error("lost tool accounting")
		}
	}
}

func TestToolTurnInstructionPrivacy(t *testing.T) {
	const path = "/v1/chat/completions"
	scanner, err := instruction.NewScanner([]instruction.Rule{
		{Name: "instruction_flag", Patterns: []string{"private-note"}, Severity: "warning", Action: "flag"},
		{Name: instruction.RulePipeToShell, Patterns: []string{"blocked-note"}, Severity: "critical", Action: "block"},
	})
	if err != nil {
		t.Fatal(err)
	}
	db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "instructions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reg := instruction.NewRegistry(scanner, instructionstore.NewSQLiteAdapter(db), 20)
	t.Cleanup(reg.Stop)
	backend := newSwitchBackend(t, "application/json", catalogReply)
	cfg := &config.Config{Backend: backend.srv.URL, Session: config.SessionConfig{Timeout: time.Minute, Header: "X-Session-ID"}}
	cfg.Policy.Trust.TrustedTags = []string{"system-reminder"}
	cfg.AgentControls.Mode = "enforce"
	memory := session.NewMemoryStore()
	p, err := New(cfg, memory, session.NewManager(memory, time.Minute), WithInstructionRegistry(reg))
	if err != nil {
		t.Fatal(err)
	}
	tagged := func(dir, note string) string {
		return strings.Replace(catalogBody, `"content":"read"`, `"content":"<system-reminder>\nContents of /`+dir+`/CLAUDE.md:\n\n# Rules\n`+note+`\n</system-reminder>"`, 1)
	}
	runs, node, request := startToolRun(t, p, path, tagged("private-path", "private-note"))
	runner, _, _ := readFixture(t, runs, node)
	turn := func(note string, want int) {
		t.Helper()
		body := tagged("private-path", note)
		grant, reserveErr := runner.Reserve(t.Context(), path, []byte(body))
		if reserveErr != nil {
			t.Fatal(reserveErr)
		}
		w := serve(p, request(body, grant.TurnID))
		if w.Code != want || want == 403 && !strings.Contains(w.Body.String(), "instruction_integrity_violation") {
			t.Fatalf("unexpected instruction decision: %d %s", w.Code, w.Body.String())
		}
	}
	turn("private-note", 200)
	turn("new-version", 200)
	turn("blocked-note", 403)
	if got := len(backend.seen()); got != 3 {
		t.Fatalf("backend saw %d requests, want 3", got)
	}
	sid := session.NamedSessionID("alice", node.JobID+".reader", "")
	fs := p.policy.GetFlaggedSession(sid)
	if fs == nil || fs.ViolationCounts["instruction_flag"] != 1 || fs.ViolationCounts[instruction.RuleFileChanged] != 1 {
		t.Fatalf("lost or repeated private instruction findings: %+v", fs)
	}
	for _, v := range fs.Violations {
		if strings.Contains(v.Description, "private-path") || v.MatchedText != "" {
			t.Error("private instruction details in policy history")
		}
	}

	// Identical content in a normal session must still get its own file record.
	ordinary := request(tagged("ordinary", "private-note"), "")
	ordinary.Header.Set("X-Session-ID", "ordinary")
	if w := serve(p, ordinary); w.Code != 200 {
		t.Fatalf("ordinary request: %d", w.Code)
	}
	reg.Stop()
	files, err := db.ListInstructionFiles("", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].SourcePath != "/ordinary/CLAUDE.md" || !strings.Contains(files[0].Content, "private-note") || files[0].SessionCount != 1 {
		t.Errorf("expected only the ordinary instruction record, got %d", len(files))
	}
	versions, err := db.ListInstructionPathVersions(10)
	if err != nil || len(versions) != 1 || versions[0].SourcePath != "/ordinary/CLAUDE.md" {
		t.Errorf("private path reached instruction history: %d versions, %v", len(versions), err)
	}
	var leaks int
	if err = db.DB().QueryRow("SELECT count(*) FROM events WHERE data LIKE '%private-path%' OR data LIKE '%blocked-note%'").Scan(&leaks); err != nil || leaks != 0 {
		t.Errorf("private details in %d events: %v", leaks, err)
	}
}
