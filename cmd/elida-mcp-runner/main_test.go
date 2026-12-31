//go:build darwin || linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"elida/internal/toolauth"
)

const validCall = `{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call-1","type":"function","function":{"name":"catalog_read","arguments":"{\"id\":\"dependency-01\"}"}}]},"finish_reason":"tool_calls"}]}`

func TestHostInvalidProxyTLS(t *testing.T) {
	for _, raw := range []string{
		`null`, `false`, `{"insecure":true}`, `{"ca_pem":"malformed"}`,
		`{"ca_pem":null}`, `{"ca_pem":""}`, `{"server_name":null}`, `{"server_name":""}`,
	} {
		var b bootstrap
		if json.Unmarshal([]byte(`{"proxy_tls":`+raw+`}`), &b, json.RejectUnknownMembers(true)) == nil {
			t.Errorf("accepted invalid TLS options %s", raw)
		}
	}
}

func TestHostSessionHeader(t *testing.T) {
	for _, name := range []string{
		"X-Session-ID", "x-work-session", "Session-Id", "X-Elida-Session-ID",
	} {
		var b bootstrap
		raw, err := json.Marshal(map[string]string{"session_header": name})
		if err != nil || json.Unmarshal(raw, &b, json.RejectUnknownMembers(true)) != nil {
			t.Errorf("rejected %q", name)
		}
	}
	for _, raw := range []string{
		`null`, `""`, `true`, `"session id"`, `"X-Job:"`, `"X-Job\r\nOther"`, `"User-Agent"`,
		`"Host"`, `"connection"`, `"Content-Type"`, `"Transfer-Encoding"`, `"Cookie"`,
		`"aUthorization"`, `"proxy-authorization"`, `"X-API-Key"`, `"x-elida-api-key"`,
		`"x-elida-agent-TURN"`, `"X-Elida-Approval-ID"`, `"X-Backend"`, `"X-Forwarded-For"`,
		`"Anthropic-Version"`, `"aNtHrOpIc-BeTa"`,
	} {
		var b bootstrap
		if json.Unmarshal([]byte(`{"session_header":`+raw+`}`), &b, json.RejectUnknownMembers(true)) == nil {
			t.Errorf("accepted invalid session header %s", raw)
		}
	}
}

func TestHostModelResponse(t *testing.T) {
	const anthropic = `{"type":"message","role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"catalog_read","input":{"id":"dependency-01"}}],"stop_reason":"tool_use"}`
	const stream = "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"catalog_read","arguments":"{\"id\":\"dependency-01\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
	for _, tc := range []struct {
		name, media, reply string
		status             int
		accept             bool
	}{
		{"json", "application/json; charset=utf-8", validCall, 200, true},
		{"messages", "application/json", anthropic, 200, true},
		{"stream", "text/event-stream", stream + "data: [DONE]\n\n", 200, true},
		{"truncated", "text/event-stream", stream, 200, false},
		{"wrong-format", "application/json", anthropic, 200, false},
		{"rejected", "application/json", validCall, 403, false},
		{"partial", "application/json", validCall, 206, false},
		{"unknown-media", "text/plain", validCall, 200, false},
		{"wrong-record", "application/json", strings.ReplaceAll(validCall, "dependency-01", "dependency-02"), 200, false},
		{"oversize", "application/json", validCall + strings.Repeat(" ", 1<<20), 200, false},
		{"trailing", "application/json", validCall + validCall, 200, false},
		{"redirect", "application/json", validCall, 307, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, version := "/v1/chat/completions", ""
			if tc.name == "messages" {
				path, version = "/v1/messages", "2023-06-01"
			}
			body := []byte(` {"model": "test-1"} `)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, err := io.ReadAll(r.Body)
				if err != nil || r.Method != "POST" || r.URL.RequestURI() != path || !bytes.Equal(got, body) ||
					r.Header.Get("Anthropic-Version") != version ||
					r.Header.Get("X-Session-ID") != "session" || r.Header.Get("X-Elida-Agent-Turn") != "turn" ||
					r.Header.Get("X-Elida-API-Key") != "client-key" || r.Header.Get("Authorization") != "" {
					t.Error("unexpected request or credentials")
					w.WriteHeader(400)
					return
				}
				if tc.status == 307 {
					w.Header().Set("Location", "/other")
				}
				w.Header().Set("Content-Type", tc.media)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer server.Close()
			addr, ok := server.Listener.Addr().(*net.TCPAddr)
			if !ok {
				t.Fatal("no TCP listener")
			}
			port := addr.Port
			cfg := bootstrap{ProxyPort: port, ProxyKey: "client-key", RunnerToken: "private", Path: path, Session: "session"}
			got := proposal(t.Context(), cfg, "turn", body)
			if tc.accept && got != "call-1" || !tc.accept && got != "" {
				t.Fatalf("unexpected proposal %q", got)
			}
		})
	}
}

func TestHostFrameLimits(t *testing.T) {
	for _, bad := range []string{"", "{}", "[]\n", "null\n", `{"a":1,"a":2}` + "\n", strings.Repeat(" ", 12) + "{}\n"} {
		if readObject(t.Context(), bufio.NewReader(strings.NewReader(bad)), 12) != nil {
			t.Errorf("accepted malformed frame %q", bad)
		}
	}
	if got := readObject(t.Context(), bufio.NewReader(strings.NewReader(" {} \n")), 4); string(got) != " {} " {
		t.Fatalf("changed payload %q", got)
	}
}

type recoveryProbe struct {
	state                toolauth.Receipt
	lookupErr, recordErr error
	recorded             []toolauth.Receipt
}

func (p *recoveryProbe) Lookup(context.Context, string) (toolauth.Receipt, error) {
	return p.state, p.lookupErr
}
func (p *recoveryProbe) Record(_ context.Context, r toolauth.Receipt) error {
	p.recorded = append(p.recorded, r)
	return p.recordErr
}

func TestHostReceiptRecovery(t *testing.T) {
	rec := toolauth.Receipt{OperationID: "ar_" + strings.Repeat("A", 26) + "." + strings.Repeat("B", 26), Outcome: "succeeded", DeliveryWithheld: true}
	pending := toolauth.Receipt{OperationID: rec.OperationID, Outcome: "unknown"}
	lost := errors.New("lost response")
	for _, tc := range []struct {
		name    string
		probe   recoveryProbe
		want    bool
		records int
	}{
		{"already-stored", recoveryProbe{state: rec}, true, 0},
		{"retry-same", recoveryProbe{state: pending}, true, 1},
		{"still-missing", recoveryProbe{state: pending, recordErr: lost}, false, 1},
		{"lookup-failed", recoveryProbe{lookupErr: lost}, false, 0},
		{"contradiction", recoveryProbe{state: toolauth.Receipt{OperationID: rec.OperationID, Outcome: "failed"}}, false, 0},
		{"other-operation", recoveryProbe{state: toolauth.Receipt{OperationID: "other", Outcome: "unknown"}}, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &tc.probe
			if got := recoverReceipt(t.Context(), p, rec); got != tc.want || len(p.recorded) != tc.records || len(p.recorded) > 0 && p.recorded[0] != rec {
				t.Fatal("receipt recovery changed the outcome or repeated an unexpected write")
			}
		})
	}
}
