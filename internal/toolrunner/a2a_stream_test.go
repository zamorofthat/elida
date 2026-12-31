package toolrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"elida/internal/toolauth"
)

func TestA2AStreamLineEndings(t *testing.T) {
	const started = "data: " + `{"task":{"id":"t","status":{"state":"TASK_STATE_WORKING"}}}`
	const ended = "data: " + `{"task":{"id":"t","status":{"state":"TASK_STATE_COMPLETED"}}}`
	for _, sep := range []string{"\r", "\n", "\r\n"} {
		t.Run(fmt.Sprintf("%q", sep), func(t *testing.T) {
			wire := started + sep + sep + ended + sep + sep
			reader := io.MultiReader(iotest.OneByteReader(strings.NewReader(wire)), iotest.ErrReader(errors.New("peer still open")))
			var count int
			_, err := catalogStream(t.Context(), reader, "HTTP+JSON", "rpc", func(remoteTask, uint32) error {
				count++
				return nil
			})
			if !errors.Is(err, ErrA2ATaskObserved) || count != 2 {
				t.Fatalf("observations %d, error %v", count, err)
			}
		})
	}
}

func TestA2ATaskStream(t *testing.T) {
	task := `{"task":{"id":"t","status":{"state":"TASK_STATE_SUBMITTED"}}}`
	working := `{"statusUpdate":{"taskId":"t","contextId":"c","status":{"state":"TASK_STATE_WORKING"}}}`
	done := strings.Replace(working, "WORKING", "COMPLETED", 1)
	artifact := `{"artifactUpdate":{"taskId":"t","contextId":"c","artifact":{"artifactId":"x","parts":[{"text":"private"}]}}}`
	message := `{"message":{"messageId":"reply","role":"ROLE_AGENT","parts":[{"mediaType":"application/json","data":{"status":"available"}}]}}`
	frame := func(body string) string { return "data: " + body + "\r\n\r\n" }
	begin := frame(task)
	active := begin + frame(working)
	input := strings.Replace(task, "SUBMITTED", "INPUT_REQUIRED", 1)
	auth := strings.Replace(task, "SUBMITTED", "AUTH_REQUIRED", 1)
	maxPayload := message + strings.Repeat(" ", toolauth.MaxBody-len(message))
	maxComment := ":" + strings.Repeat("x", maxStreamBytes-len(frame(message))-2) + "\n"
	for _, tc := range []struct {
		name, wire string
		count      int
		want       error
	}{
		{"complete", ": comment\n\n" + active + frame(working) + frame(artifact) + frame(done), 3, ErrA2ATaskObserved},
		{"context-on-artifact", begin + frame(artifact) + frame(done), 3, ErrA2ATaskObserved},
		{"unknown-field", "junk: payload\n\n" + frame(message), 0, ErrA2AUnknown},
		{"invalid-data-after-comment", ":comment\rdata: invalid\n\n" + frame(message), 0, ErrA2AUnknown},
		{"mixed-line-endings", ":comment\rdata: " + message + "\r\n\r", 0, nil},
		{"split-crlf-is-one", "data: " + message + "\r\n", 0, ErrA2AUnknown},
		{"multiline-limit", "data: " + strings.Repeat(" ", 9000) + "\ndata: " + strings.Repeat(" ", 9000) + "\n\n", 0, ErrA2AUnknown},
		{"foreign-snapshot", begin + frame(strings.Replace(task, `"t"`, `"x"`, 1)), 1, ErrA2AUnknown},
		{"unexpected-snapshot", begin + frame(strings.Replace(task, "SUBMITTED", "WORKING", 1)), 1, ErrA2AUnknown},
		{"duplicate-snapshot", begin + begin + frame(done), 2, ErrA2ATaskObserved},
		{"terminal-snapshot", begin + frame(strings.Replace(task, "SUBMITTED", "CANCELED", 1)), 2, ErrA2ATaskObserved},
		{"input-snapshot", begin + frame(input) + frame(done), 2, ErrA2ATaskObserved},
		{"auth-snapshot", begin + frame(auth), 2, ErrA2ATaskObserved},
		{"lost-context-at-interruption", active + frame(auth), 2, ErrA2AUnknown},
		{"foreign-interruption", begin + frame(strings.Replace(input, `"t"`, `"x"`, 1)), 1, ErrA2AUnknown},
		{"interrupted", begin + frame(strings.Replace(working, "WORKING", "INPUT_REQUIRED", 1)), 2, ErrA2ATaskObserved},
		{"disconnected", active, 2, ErrA2AUnknown},
		{"incomplete", begin + "data: " + done + "\n", 1, ErrA2AUnknown},
		{"changed-task", active + frame(strings.Replace(done, `"t"`, `"x"`, 1)), 2, ErrA2AUnknown},
		{"changed-context", active + frame(strings.Replace(done, `"c"`, `"x"`, 1)), 2, ErrA2AUnknown},
		{"foreign-artifact", active + frame(strings.Replace(artifact, `"c"`, `"x"`, 1)) + frame(done), 2, ErrA2AUnknown},
		{"no-initial-task", frame(done), 0, ErrA2AUnknown},
		{"duplicate-message", frame(message) + frame(message), 0, ErrA2AUnknown},
		{"mixed", frame(message) + begin, 0, ErrA2AUnknown},
		{"missing-context", begin + frame(strings.Replace(done, `"contextId":"c",`, "", 1)), 1, ErrA2AUnknown},
		{"mixed-update", begin + frame(`{"task":null,`+done[1:]), 1, ErrA2AUnknown},
		{"unknown-state", active + frame(strings.Replace(done, "COMPLETED", "NEW", 1)), 2, ErrA2AUnknown},
		{"message-after-task", active + frame(message), 2, ErrA2AUnknown},
		{"empty", ": heartbeat\n\n", 0, ErrA2AUnknown},
		{"payload-at-limit", frame(maxPayload), 0, nil},
		{"payload-over-limit", frame(maxPayload + " "), 0, ErrA2AUnknown},
		{"comment-at-wire-limit", maxComment + frame(message), 0, nil},
		{"comment-over-wire-limit", ":" + maxComment + frame(message), 0, ErrA2AUnknown},
		{"oversize", frame(task + strings.Repeat(" ", toolauth.MaxBody)), 0, ErrA2AUnknown},
		{"many-events", begin + strings.Repeat(frame(working), 64) + frame(done), 2, ErrA2AUnknown},
		{"large-stream", strings.Repeat(":pad\n", 14000) + frame(message), 0, ErrA2AUnknown},
		{"audit-failed", active + frame(done), 2, ErrA2ATaskUnconfirmed},
		{"message", frame(strings.Replace(message, ",", ",\ndata: ", 1)), 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := 0
			record := func(task remoteTask, number uint32) error {
				count++
				if int(number) != count || task.id != "t" || task.contextID != "" && task.contextID != "c" {
					t.Fatal("incorrect task binding")
				}
				if tc.name == "audit-failed" && number == 2 {
					return ErrA2ATaskUnconfirmed
				}
				return nil
			}
			got, err := catalogStream(t.Context(), strings.NewReader(tc.wire), "HTTP+JSON", "rpc", record)
			if !errors.Is(err, tc.want) || count != tc.count || got.task != nil || (got.status == "available") != (tc.want == nil) {
				t.Fatalf("observations %d, error %v", count, err)
			}
		})
	}
}

func TestA2AStreamRejectsForeignRPC(t *testing.T) {
	for _, canceled := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		if canceled {
			cancel()
		}
		record := func(remoteTask, uint32) error { t.Fatal("accepted foreign observation"); return nil }
		wire := fmt.Sprintf("data: %s\n\n", `{"jsonrpc":"2.0","id":"other","result":{"task":{"id":"t","status":{"state":"TASK_STATE_COMPLETED"}}}}`)
		_, err := catalogStream(ctx, strings.NewReader(wire), "JSONRPC", "ours", record)
		cancel()
		if !errors.Is(err, ErrA2AUnknown) {
			t.Fatal(err)
		}
	}
}
