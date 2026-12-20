package proxy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
)

// Prefixes are private to one router process. Exact bytes are conservative
// evidence of reuse, never a claim that the backend still holds the blocks.
func (k *kvRouter) prefixes(domain, group, model string, body []byte) [][32]byte {
	var head struct {
		Messages []json.RawMessage `json:"messages"`
		Tools    json.RawMessage   `json:"tools"`
		Template json.RawMessage   `json:"chat_template"`
		Options  json.RawMessage   `json:"chat_template_kwargs"`
		Adapter  json.RawMessage   `json:"lora_request"`
	}
	if json.Unmarshal(body, &head) != nil {
		return nil
	}
	mac := hmac.New(sha256.New, k.secret[:])
	enc := json.NewEncoder(mac)
	if enc.Encode([]any{"prefix", domain, group, model, head.Tools, head.Template, head.Options, head.Adapter}) != nil {
		return nil
	}
	n := min(len(head.Messages), k.cfg.FingerprintMessages)
	keys := make([][32]byte, 0, n)
	for _, message := range head.Messages[:n] {
		if enc.Encode(message) != nil {
			return nil
		}
		keys = append(keys, [32]byte(mac.Sum(nil)))
	}
	return keys
}
