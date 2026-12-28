package translate

import (
	"strings"
	"testing"
)

func TestCatalogCall(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"type":"message_start","message":{"role":"assistant","content":[]}}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"catalog_read","input":{}}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"id\":"}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"dependency-01\"}"}}`,
		`data: {"type":"content_block_stop","index":0}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
		`data: {"type":"message_stop"}`,
	}, "\n\n") + "\n\n"
	if ProposedCall([]byte(stream), true, true) != (ToolCall{"call_1", "catalog_read"}) {
		t.Fatal("valid message stream rejected")
	}
	for _, bad := range []string{
		strings.TrimSpace(stream), strings.Replace(stream, `"index":0`, `"index":1`, 1),
		strings.Replace(stream, "dependency-01", "dependency-02", 1),
		strings.Replace(stream, `"input":{}`, `"input":{"extra":1}`, 1),
		strings.Replace(stream, `"stop_reason":"tool_use"`, `"stop_reason":"max_tokens"`, 1),
		stream + "data: {}\n\n",
	} {
		if ProposedCall([]byte(bad), true, true).ID != "" {
			t.Error("accepted malformed stream", bad)
		}
	}
	const raw = `{"type":"message","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","name":"catalog_read","id":"call_1","input":{"id":"dependency-01"}}]}`
	if ProposedCall([]byte(raw), true, false) != (ToolCall{"call_1", "catalog_read"}) {
		t.Fatal("valid message rejected")
	}
	for _, bad := range []string{
		strings.Replace(raw, `"id":"dependency-01"`, `"id":"other","id":"dependency-01"`, 1),
		strings.Replace(raw, `"id":"dependency-01"`, `"id":"dependency-01","path":null`, 1), raw + raw,
	} {
		if ProposedCall([]byte(bad), true, false).ID != "" {
			t.Fatal("accepted invalid parameters")
		}
	}
}
