package redaction

import (
	"encoding/json"
	"strings"
	"testing"
)

// Replay-ability guarantee (the acceptance bar from feedback #10): JSON in,
// VALID JSON out — numeric fields untouched, only string values scanned.
func TestRedactBodyKeepsJSONValid(t *testing.T) {
	r := NewPatternRedactor()
	body := `{"id":"chatcmpl-1","created":1753305600,"model":"gemma","n_params":7241000000,` +
		`"choices":[{"message":{"role":"assistant","content":"my ssn is 123-45-6789"}}]}`
	out := r.RedactBody(body)

	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, out)
	}
	if parsed["created"] != float64(1753305600) {
		t.Errorf("numeric field mangled: created = %v", parsed["created"])
	}
	if !strings.Contains(out, "[REDACTED") {
		t.Error("real SSN in string content not redacted")
	}
}

// The 623-corrupted-SSE-lines case: every data: line stays parseable.
func TestRedactBodySSEStaysParseable(t *testing.T) {
	r := NewPatternRedactor()
	sse := "data: {\"created\":1753305600,\"choices\":[{\"delta\":{\"content\":\"call 555-867-5309\"}}]}\n\n" +
		"data: {\"created\":1753305601,\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n" +
		"data: [DONE]\n\n"
	out := r.RedactBody(sse)

	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "data: ") || strings.Contains(line, "[DONE]") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		var v map[string]any
		if err := json.Unmarshal([]byte(payload), &v); err != nil {
			t.Fatalf("SSE line no longer parseable: %v\n%s", err, line)
		}
		if v["created"] == nil {
			t.Errorf("created lost from SSE line: %s", line)
		}
	}
	if !strings.Contains(out, "[REDACTED_PHONE]") {
		t.Error("real phone in SSE delta not redacted")
	}
	if !strings.Contains(out, "data: [DONE]") {
		t.Error("[DONE] sentinel mangled")
	}
}

// Non-JSON bodies keep the raw-string path (no behavior regression).
func TestRedactBodyNonJSONFallsBack(t *testing.T) {
	r := NewPatternRedactor()
	in := "plain text with ssn 123-45-6789"
	if out := r.RedactBody(in); !strings.Contains(out, "[REDACTED") {
		t.Errorf("non-JSON fallback lost redaction: %q", out)
	}
}

// Top-level JSON arrays too.
func TestRedactBodyJSONArray(t *testing.T) {
	r := NewPatternRedactor()
	out := r.RedactBody(`[{"content":"123-45-6789","created":1753305600}]`)
	var v []map[string]any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("array output invalid: %v", err)
	}
	if v[0]["created"] != float64(1753305600) {
		t.Errorf("numeric mangled in array: %v", v[0]["created"])
	}
}

// Disabled redactor: identity.
func TestRedactBodyDisabled(t *testing.T) {
	r := NewPatternRedactor()
	r.SetEnabled(false)
	in := `{"content":"123-45-6789"}`
	if out := r.RedactBody(in); out != in {
		t.Errorf("disabled redactor modified body: %q", out)
	}
}

// Issue #1: CRITICAL redaction bypass — non-data: lines leak unredacted.
// Non-data: lines in SSE should be redacted, and whole-body JSON detection should win.
func TestRedactBodyEventLineBypass(t *testing.T) {
	r := NewPatternRedactor()
	// Event line with SSN and data line following it
	in := "event: ssn is 123-45-6789\ndata: {\"id\":1}\n"
	out := r.RedactBody(in)
	if !strings.Contains(out, "[REDACTED") {
		t.Error("event line with SSN not redacted")
	}
	// JSON body containing the string "data: " should stay on JSON path (valid JSON out)
	jsonWithDataString := `{"msg":"data: something","id":123}`
	out = r.RedactBody(jsonWithDataString)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("JSON with 'data: ' string lost validity: %v", err)
	}
}

// Issue #2: IMPORTANT precision loss — large integers round-trip via float64.
// Use json.Number to preserve exact digits.
func TestRedactBodyNumberPrecision(t *testing.T) {
	r := NewPatternRedactor()
	// 19-digit integer that loses precision in float64
	in := `{"id":9007199254740993}`
	out := r.RedactBody(in)
	if !strings.Contains(out, "9007199254740993") {
		t.Errorf("19-digit integer precision lost: %q", out)
	}
	// Float should also survive
	floatIn := `{"value":3.14}`
	floatOut := r.RedactBody(floatIn)
	if !strings.Contains(floatOut, "3.14") {
		t.Errorf("float lost: %q", floatOut)
	}
}

// Issue #3: isSSE robustness — detect SSE when ANY line starts with data:,
// not just if the first line does.
func TestRedactBodySSEWithRetryPreamble(t *testing.T) {
	r := NewPatternRedactor()
	// SSE stream with retry header before first data line
	sse := "retry: 3000\ndata: {\"id\":1,\"msg\":\"ssn is 123-45-6789\"}\n"
	out := r.RedactBody(sse)
	// Should be treated as SSE and the data line should have JSON redaction
	var v map[string]any
	dataLine := strings.TrimPrefix(strings.TrimPrefix(out, "retry: 3000\n"), "data: ")
	if err := json.Unmarshal([]byte(dataLine), &v); err != nil {
		t.Fatalf("data line should be parseable JSON: %v\n%s", err, out)
	}
	if !strings.Contains(out, "[REDACTED") {
		t.Error("SSN in data line not redacted")
	}
}

// Issue #4: MINOR \r\n — CRLF SSE lines should stay parseable with \r preserved.
func TestRedactBodySSEWithCRLF(t *testing.T) {
	r := NewPatternRedactor()
	// CRLF-terminated SSE lines
	sse := "data: {\"id\":1,\"msg\":\"ssn 123-45-6789\"}\r\ndata: [DONE]\r\n"
	out := r.RedactBody(sse)
	lines := strings.Split(out, "\n")
	for _, line := range lines {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		// Remove trailing \r if present
		lineContent := strings.TrimSuffix(line, "\r")
		payload := strings.TrimPrefix(lineContent, "data: ")
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(payload), &v); err != nil {
			t.Fatalf("CRLF SSE line not parseable: %v\n%s", err, line)
		}
	}
	// Verify redaction happened
	if !strings.Contains(out, "[REDACTED") {
		t.Error("SSN in CRLF SSE not redacted")
	}
}

func TestRedactBodyRequiresWholeDocument(t *testing.T) {
	r := NewPatternRedactor()
	for _, s := range []string{"{} []", "[0] extra", "{}]", "[]]", "{}}", "[]}", "{}{}", "[]1", "{} false", "[1]\n[2]", "{},"} {
		if _, ok := r.redactJSONString(s); ok {
			t.Errorf("accepted trailing content in %q", s)
		}
		if got := r.RedactBody(s); got != s {
			t.Errorf("truncated body %q to %q", s, got)
		}
	}
	if got, ok := r.redactJSONString("  [9007199254740993] \r\n"); !ok || got != "[9007199254740993]" {
		t.Errorf("unexpected precision or whitespace handling %q, %v", got, ok)
	}
}

func TestRedactBodyRedactsTrailingContent(t *testing.T) {
	r := NewPatternRedactor()
	const body = "{} ssn 123-45-6789 end"
	const want = "{} ssn [REDACTED_SSN] end"
	if got := r.RedactBody(body); got != want {
		t.Errorf("unexpected fallback redaction %q, want %q", got, want)
	}

	const stream = "data: " + body + "\r\ndata: [DONE]\r\n"
	const wantStream = "data: " + want + "\r\ndata: [DONE]\r\n"
	if got := r.RedactBody(stream); got != wantStream {
		t.Errorf("unexpected stream redaction %q, want %q", got, wantStream)
	}
}
