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
			Content    []contentBlock `json:"content"`
			Meta       jsontext.Value `json:"_meta"`
		} `json:"result"`
	}
	strict := json.RejectUnknownMembers(true)
	if len(frame) > maxFrame || id == "" || json.Unmarshal(frame, &reply, strict) != nil || reply.JSONRPC != "2.0" || reply.ID != id || reply.Result.Type != "complete" {
		return unknown
	}
	r := reply.Result
	if (r.Meta != nil && r.Meta.Kind() != '{') || r.Content == nil {
		return unknown
	}
	for _, block := range r.Content {
		if !block.valid() {
			return unknown
		}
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
	if r.Meta != nil || len(r.Content) > 1 || len(r.Content) == 1 && !r.Content[0].mirror(projection.Status) {
		return Result{Outcome: "succeeded", DeliveryWithheld: true}
	}
	return Result{Outcome: "succeeded", Status: projection.Status}
}

// Capture extra members even when their value is null. A valid supplementary
// block can still be ineligible for delivery.
type contentBlock struct {
	Type   string                    `json:"type"`
	Text   *string                   `json:"text"`
	Fields map[string]jsontext.Value `json:",embed"`
}

func (b contentBlock) mirror(status string) bool {
	return b.Type == "text" && len(b.Fields) == 0 && b.Text != nil && *b.Text == `{"status":"`+status+`"}`
}

func (b contentBlock) valid() bool {
	if meta := b.Fields["_meta"]; meta != nil && meta.Kind() != '{' {
		return false
	}
	switch b.Type {
	case "text":
		return b.Text != nil
	case "resource_link":
		return b.Fields["uri"].Kind() == '"' && string(b.Fields["uri"]) != `""`
	case "resource":
		var resource struct {
			URI  string  `json:"uri"`
			Text *string `json:"text"`
			Blob *string `json:"blob"`
		}
		return json.Unmarshal(b.Fields["resource"], &resource) == nil && resource.URI != "" && (resource.Text == nil) != (resource.Blob == nil)
	case "audio", "image":
		return b.Fields["data"].Kind() == '"' && b.Fields["mimeType"].Kind() == '"' && string(b.Fields["mimeType"]) != `""`
	default:
		return false
	}
}
