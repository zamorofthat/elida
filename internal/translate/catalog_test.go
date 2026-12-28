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
		strings.Replace(stream, `"input":{}`, `"input":{},"Input":{"other":true}`, 1),
		strings.Replace(stream, `"type":"message_start"`, `"type":"message_start","Choices":[{}]`, 1),
		strings.Replace(stream, `"type":"message_start"`, `"type":"message_start","output":[{}]`, 1),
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
		strings.Replace(raw, `"name":"catalog_read"`, `"name":"catalog_read","Name":"other"`, 1),
		strings.Replace(raw, `"id":"dependency-01"`, `"id":"other","id":"dependency-01"`, 1),
		strings.Replace(raw, `"id":"dependency-01"`, `"id":"dependency-01","path":null`, 1), raw + raw,
	} {
		if ProposedCall([]byte(bad), true, false).ID != "" {
			t.Fatal("accepted invalid parameters")
		}
	}
}

func TestCatalogCallAmbiguousCompletion(t *testing.T) {
	const call = `{"index":0,"id":"call_1","type":"function","function":{"name":"catalog_read","arguments":"{\"id\":\"dependency-01\"}"}}`
	for _, stream := range []bool{false, true} {
		raw := `{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[` + call + `]},"finish_reason":"tool_calls"}]}`
		if stream {
			raw = "data: " + strings.Replace(raw, `"message"`, `"delta"`, 1) + "\n\ndata: [DONE]\n\n"
		}
		if ProposedCall([]byte(raw), false, stream).ID == "" {
			t.Fatal("valid proposal rejected")
		}
		for _, bad := range []string{
			strings.Replace(raw, `"arguments":`, `"Arguments":"{}","arguments":`, 1),
			strings.Replace(raw, `"arguments":`, `"\u0041rguments":"{}","arguments":`, 1),
			strings.Replace(raw, `"tool_calls":[`, `"FUNCTION_CALL":{},"tool_calls":[`, 1),
			strings.Replace(raw, `"choices":[`, `"Choices":[],"choices":[`, 1),
			strings.Replace(raw, `"choices":[`, `"type":"content_block_start","content_block":{},"choices":[`, 1),
			strings.Replace(raw, `"choices":[`, `"type":"response.output_item.done","item":{},"choices":[`, 1),
			strings.Replace(raw, `"choices":[`, `"output":[{}],"choices":[`, 1),
		} {
			if ProposedCall([]byte(bad), false, stream).ID != "" {
				t.Errorf("accepted ambiguous proposal, stream %v", stream)
			}
		}
	}
}

func TestCatalogCallMixedProtocols(t *testing.T) {
	const message = `"type":"message","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","name":"catalog_read","id":"a","input":{"id":"dependency-01"}}]`
	const completion = `"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"b","type":"function","function":{"name":"catalog_read","arguments":"{\"id\":\"dependency-01\"}"}}]},"finish_reason":"tool_calls"}]`
	for _, anthropic := range []bool{false, true} {
		native, other := completion, message
		if anthropic {
			native, other = message, completion
		}
		if ProposedCall([]byte("{"+native+"}"), anthropic, false).ID == "" {
			t.Fatal("invalid positive control")
		}
		for _, extra := range []string{other, strings.NewReplacer(`"choices"`, `"Choices"`, `"content"`, `"Content"`).Replace(other)} {
			if ProposedCall([]byte("{"+native+","+extra+"}"), anthropic, false).ID != "" {
				t.Errorf("mixed proposal accepted, anthropic=%t", anthropic)
			}
		}
	}
}
