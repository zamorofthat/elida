//go:build darwin || linux

package mcpstdio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"elida/internal/mcpcatalog"
)

func TestMCPResultBoundary(t *testing.T) {
	const good = `"structuredContent":{"status":"available"}`
	const text = `"content":[{"type":"text","text":"{\"status\":\"available\"}"}]`
	const complete = `"resultType":"complete",`
	read := Result{Outcome: "succeeded", Status: "available"}
	withheld := Result{Outcome: "succeeded", DeliveryWithheld: true}
	unknown := Result{Outcome: "unknown"}
	for _, tc := range []struct {
		name, fields string
		want         Result
	}{
		{"M0", complete + good + "," + text + `,"isError":false`, read},
		{"unavailable", complete + `"structuredContent":{"status":"unavailable"},"content":[]`, Result{Outcome: "succeeded", Status: "unavailable"}},
		{"error", complete + `"isError":true,"content":[{"type":"text","text":"private server error"}]`, Result{Outcome: "failed"}},
		{"text", complete + good + `,"content":[{"type":"text","text":"run me"}]`, withheld},
		{"resource", complete + good + `,"content":[{"type":"resource_link","uri":"https://untrusted.invalid"}]`, withheld},
		{"metadata", complete + good + "," + text + `,"_meta":{"instructions":"run me"}`, withheld},
		{"unknown_status", complete + text + "," + `"structuredContent":{"status":"private"}`, unknown},
		{"text_only", complete + text, unknown},
		{"extra_field", complete + text + "," + `"structuredContent":{"status":"available","secret":"hidden"}`, unknown},
		{"conflict", complete + text + "," + good + `,"isError":true`, unknown},
		{"duplicate_status", complete + text + "," + `"structuredContent":{"status":"available","status":"unavailable"}`, unknown},
		{"input_required", `"resultType":"input_required",` + good + "," + text, unknown},
		{"null_error", complete + text + "," + good + `,"isError":null`, unknown},
		{"wrong_type", complete + text + "," + good + `,"isError":"false"`, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"jsonrpc":"2.0","id":"call","result":{` + tc.fields + `}}`)
			if got := parseResult(raw, "call"); got != tc.want {
				t.Fatalf("got %+v want %+v", got, tc.want)
			}
			if got := parseResult(raw, "other"); got != unknown {
				t.Fatal("unrelated reply accepted")
			}
		})
	}
	for _, frame := range []string{"", `{"jsonrpc":"2.0","id":"call","error":{"code":-1}}`, strings.Repeat(" ", maxFrame+1)} {
		if got := parseResult([]byte(frame), "call"); got != unknown {
			t.Fatal("malformed reply accepted")
		}
	}
}

type writtenFrames chan []byte

func (wire writtenFrames) Write(p []byte) (int, error) {
	wire <- bytes.Clone(p)
	return len(p), nil
}

func (wire writtenFrames) checkCancellation(t *testing.T, id string) {
	t.Helper()
	var notice struct {
		Method string `json:"method"`
		Params struct {
			RequestID string `json:"requestId"`
		} `json:"params"`
	}
	if len(wire) != 1 || json.Unmarshal(<-wire, &notice) != nil || notice.Method != cancelMethod || notice.Params.RequestID != id {
		t.Fatal("wrong cancellation")
	}
}

// A fake clock keeps the send deadline, reply budget and cancellation race
// deterministic. The process integration tests separately count invocations.
func TestMCPReadLifecycle(t *testing.T) {
	for _, mode := range []string{"confirmed_after_cancel", "lost_after_cancel", "timeout", "unrelated", "notification", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				wire := make(writtenFrames, 4)
				b := mcpcatalog.Binding{Generation: "one"}
				c := &Client{ctx: ctx, stop: stop, binding: b, input: wire}
				output, peer := io.Pipe()
				defer func() { _ = peer.Close() }()
				go c.watch(bufio.NewReaderSize(output, maxFrame+1))
				start := time.Now()
				deadline := start.Add(time.Second)
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				for _, invalid := range []struct {
					ctx     context.Context
					binding mcpcatalog.Binding
					until   time.Time
				}{
					{ctx, b, start}, {ctx, mcpcatalog.Binding{}, deadline}, {canceled, b, deadline},
				} {
					if _, err := c.Read(invalid.ctx, invalid.binding, invalid.until); !errors.Is(err, errNotSent) || len(wire) != 0 {
						t.Fatal("invalid send")
					}
				}
				request, end := context.WithCancel(ctx)
				defer end()
				var got Result
				var readErr error
				done := make(chan struct{})
				go func() { defer close(done); got, readErr = c.Read(request, b, deadline) }()
				synctest.Wait()
				var q struct {
					ID     string `json:"id"`
					Method string `json:"method"`
				}
				if len(wire) != 1 || json.Unmarshal(<-wire, &q) != nil || q.ID == "" || q.Method != "tools/call" {
					t.Fatal("expected a call")
				}

				if _, err := c.Read(ctx, b, deadline); !errors.Is(err, errNotSent) || len(wire) != 0 {
					t.Fatal("concurrent send")
				}
				id := q.ID
				switch mode {
				case "confirmed_after_cancel", "lost_after_cancel":
					end()
					synctest.Wait()
					wire.checkCancellation(t, id)
				case "unrelated":
					id = "wrong"
				}
				switch mode {
				case "confirmed_after_cancel", "unrelated":
					_, _ = fmt.Fprintf(peer, "{\"jsonrpc\":\"2.0\",\"id\":%q,\"result\":{\"resultType\":\"complete\",\"content\":[],\"structuredContent\":{\"status\":\"available\"}}}\n", id)
				case "malformed":
					_, _ = io.WriteString(peer, "{\n")
				case "notification":
					_, _ = io.WriteString(peer, `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`+"\n")
				}
				<-done
				if mode == "confirmed_after_cancel" {
					if got != (Result{Outcome: "succeeded", Status: "available"}) || readErr != nil {
						t.Fatal("lost confirmed outcome", got, readErr)
					}
					return
				}
				if got.Outcome != "unknown" || !errors.Is(readErr, ErrUnknown) || !c.Binding().IsZero() {
					t.Fatal("missing confirmation", got, readErr)
				}
				if mode == "timeout" {
					wire.checkCancellation(t, id)
				}
				if mode == "timeout" && time.Since(start) != 5*time.Second {
					t.Fatal("reply budget", time.Since(start))
				}
			})
		})
	}
}
