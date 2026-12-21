package proxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"

	"elida/internal/config"
	"elida/internal/router"
	"elida/internal/session"
)

type offeredTool struct {
	Type        string
	Name        string
	InputSchema json.RawMessage `json:"input_schema"`
	Function    *struct {
		Name       string
		Parameters json.RawMessage
	}
}

// Decode only the offer. Keep the original body for policy, translation and forwarding.
func chatOffer(body []byte) (session.Terms, bool) {
	var req struct {
		Model      string
		Messages   []json.RawMessage
		Stream     bool
		Max        int `json:"max_tokens"`
		Completion int `json:"max_completion_tokens"`
		Tools      []offeredTool
	}
	if json.Unmarshal(body, &req) != nil || len(req.Messages) == 0 || req.Model == "" || len(req.Model) > 256 || len(req.Tools) > 256 || req.Max < 0 || req.Completion < 0 {
		return session.Terms{}, false
	}
	offer := session.Terms{Model: req.Model, Stream: req.Stream, MaxOutput: max(req.Max, req.Completion), Tools: make(map[string]string)}
	for _, tool := range req.Tools {
		name, raw := tool.Name, tool.InputSchema
		if tool.Function != nil {
			name, raw = tool.Function.Name, tool.Function.Parameters
		}
		if name == "" || len(name) > 256 || offer.Tools[name] != "" {
			return session.Terms{}, false
		}
		if len(raw) == 0 {
			raw = json.RawMessage("{}")
		}
		var schema map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&schema) != nil || schema == nil {
			return session.Terms{}, false
		}
		canonical, err := json.Marshal(schema)
		if err != nil {
			return session.Terms{}, false
		}
		sum := sha256.Sum256(canonical)
		offer.Tools[name] = hex.EncodeToString(sum[:])
	}
	return offer, true
}

func permittedTerms(offer session.Terms, cfg config.AgreementConfig, b *router.Backend, caps config.BackendConfig) session.Terms {
	allowed := offer
	allowed.Tools = maps.Clone(offer.Tools)
	if len(cfg.Models) > 0 && !router.ModelMatches(cfg.Models, offer.Model) || len(b.Models) > 0 && !router.ModelMatches(b.Models, offer.Model) {
		allowed.Model = ""
	}
	for _, names := range [][]string{cfg.Tools, caps.SupportedTools} {
		if names == nil {
			continue
		}
		for name := range allowed.Tools {
			if !slices.Contains(names, name) {
				delete(allowed.Tools, name)
			}
		}
	}
	allowed.Stream = offer.Stream && !cfg.DisableStreaming && !caps.NoStreaming
	for _, limit := range []int{cfg.MaxOutput, b.MaxOutputTokens, b.ContextWindow} {
		if limit > 0 && (allowed.MaxOutput == 0 || limit < allowed.MaxOutput) {
			allowed.MaxOutput = limit
		}
	}
	return allowed
}
