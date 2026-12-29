//go:build darwin || linux

package mcpstdio

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
)

// Result separates confirmed execution from the small projection the host
// may deliver. Unknown outcomes never qualify for a receipt.
type Result struct {
	Outcome          string
	Status           string
	DeliveryWithheld bool
}

func parseResult(frame []byte, id string) Result {
	unknown := Result{Outcome: "unknown"}
	var reply struct {
		JSONRPC string `json:"jsonrpc"`
		ID      string `json:"id"`
		Result  struct {
			Type       string         `json:"resultType"`
			IsError    jsontext.Value `json:"isError"`
			Structured jsontext.Value `json:"structuredContent"`
			Content    jsontext.Value `json:"content"`
			Meta       jsontext.Value `json:"_meta"`
		} `json:"result"`
	}
	strict := json.RejectUnknownMembers(true)
	if len(frame) > maxFrame || id == "" || json.Unmarshal(frame, &reply, strict) != nil || reply.JSONRPC != "2.0" || reply.ID != id || reply.Result.Type != "complete" {
		return unknown
	}
	r := reply.Result
	if (r.Meta != nil && r.Meta.Kind() != '{') || !validContent(r.Content) {
		return unknown
	}
	switch string(r.IsError) {
	case "true":
		if r.Structured != nil {
			return unknown
		}
		return Result{Outcome: "failed"}
	case "", "false":
	default:
		return unknown
	}
	var projection struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(r.Structured, &projection, strict) != nil || (projection.Status != "available" && projection.Status != "unavailable") {
		return unknown
	}
	// Permit only an empty content list or the text mirror emitted by the
	// pinned peer. Even then, return the structured status alone.
	var content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if r.Meta != nil || json.Unmarshal(r.Content, &content, strict) != nil || len(content) > 1 ||
		len(content) == 1 && (content[0].Type != "text" || content[0].Text != `{"status":"`+projection.Status+`"}`) {
		return Result{Outcome: "succeeded", DeliveryWithheld: true}
	}
	return Result{Outcome: "succeeded", Status: projection.Status}
}

// Validate the supplemental blocks before using even the execution outcome.
// A well-formed block can still be unsafe to deliver. Only the exact text
// mirror above is ever eligible alongside the structured status.
func validContent(raw jsontext.Value) bool {
	var blocks []struct {
		Type     string  `json:"type"`
		Text     *string `json:"text"`
		URI      string  `json:"uri"`
		Data     *string `json:"data"`
		Mime     string  `json:"mimeType"`
		Resource *struct {
			URI  string  `json:"uri"`
			Text *string `json:"text"`
			Blob *string `json:"blob"`
		} `json:"resource"`
		Meta jsontext.Value `json:"_meta"`
	}
	if raw.Kind() != '[' || json.Unmarshal(raw, &blocks) != nil {
		return false
	}
	for _, block := range blocks {
		if block.Meta != nil && block.Meta.Kind() != '{' {
			return false
		}
		switch block.Type {
		case "text":
			if block.Text == nil {
				return false
			}
		case "resource_link":
			if block.URI == "" {
				return false
			}
		case "resource":
			r := block.Resource
			if r == nil || r.URI == "" || (r.Text == nil) == (r.Blob == nil) {
				return false
			}
		case "image", "audio":
			if block.Data == nil || block.Mime == "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}
