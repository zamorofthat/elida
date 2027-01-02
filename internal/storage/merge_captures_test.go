package storage

import (
	"strings"
	"testing"
	"time"
)

// A flagged session has two sets of captures: every request from the
// capture-all buffer, and the policy engine's own, which are cut to the
// engine's smaller limit but also hold requests the proxy refused.
func TestMergeCapturesKeepsTheFullerCopyAndTheBlockedRequests(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	long := `{"messages":"` + strings.Repeat("x", 500) + `"}`
	all := []CapturedRequest{
		{Timestamp: t0, Method: "POST", Path: "/v1/messages", RequestBody: `{"messages":"hello"}`, ResponseBody: "hi", StatusCode: 200},
		{Timestamp: t0.Add(2 * time.Second), Method: "POST", Path: "/v1/messages", RequestBody: long, ResponseBody: "full reply", StatusCode: 200},
	}
	flagged := []CapturedRequest{
		// The same request as all[1], cut to the engine's limit.
		{Timestamp: t0.Add(2*time.Second + time.Millisecond), Method: "POST", Path: "/v1/messages", RequestBody: long[:100] + "...[truncated]", ResponseBody: "full r...[truncated]", StatusCode: 200},
		// Refused before it was forwarded: only the engine has it.
		{Timestamp: t0.Add(time.Second), Method: "POST", Path: "/v1/messages", RequestBody: `{"messages":"blocked"}`, StatusCode: 403},
	}

	got := MergeCaptures(all, flagged)
	if len(got) != 3 {
		t.Fatalf("got %d captures, want 3: %+v", len(got), got)
	}
	if got[0].RequestBody != all[0].RequestBody || got[1].StatusCode != 403 || got[2].RequestBody != long {
		t.Errorf("captures out of order or cut: %q, status %d, %d bytes", got[0].RequestBody, got[1].StatusCode, len(got[2].RequestBody))
	}
	if got[2].ResponseBody != "full reply" {
		t.Errorf("reply = %q, want the full one", got[2].ResponseBody)
	}
}

func TestMergeCapturesWithOnlyOneSource(t *testing.T) {
	one := []CapturedRequest{{Method: "POST", Path: "/p", RequestBody: "a"}}
	if got := MergeCaptures(nil, one); len(got) != 1 {
		t.Errorf("engine captures only: got %d, want 1", len(got))
	}
	if got := MergeCaptures(one, nil); len(got) != 1 {
		t.Errorf("capture-all only: got %d, want 1", len(got))
	}
}

// Two identical requests are two captures; an engine capture stands in for
// only one of them.
func TestMergeCapturesMatchesEachFullCaptureOnce(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	same := CapturedRequest{Method: "POST", Path: "/p", RequestBody: "same"}
	a, b := same, same
	a.Timestamp, b.Timestamp = t0, t0.Add(time.Second)
	if got := MergeCaptures([]CapturedRequest{a, b}, []CapturedRequest{a, b}); len(got) != 2 {
		t.Errorf("got %d captures, want 2", len(got))
	}
	blockedTwice := []CapturedRequest{a, b}
	if got := MergeCaptures([]CapturedRequest{a}, blockedTwice); len(got) != 2 {
		t.Errorf("one forwarded and one refused: got %d captures, want 2", len(got))
	}
}

func TestMergeCapturesKeepsKnownStatus(t *testing.T) {
	for _, tc := range []struct{ forwarded, flagged, want int }{
		{0, 201, 201},
		{200, 403, 200},
	} {
		a := CapturedRequest{Method: "POST", Path: "/chat", RequestBody: "hello", StatusCode: tc.forwarded}
		b := a
		b.StatusCode = tc.flagged
		got := MergeCaptures([]CapturedRequest{a}, []CapturedRequest{b})
		if len(got) != 1 || got[0].StatusCode != tc.want {
			t.Errorf("forwarded %d, flagged %d: got %+v, want one capture with status %d", tc.forwarded, tc.flagged, got, tc.want)
		}
	}
}
