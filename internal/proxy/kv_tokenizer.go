package proxy

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"time"
)

// Only an operator-controlled local socket receives prompts. Never forward
// client headers, credentials or the deployment's cache salt.
func tokenizerClient(path string, timeout time.Duration) *http.Client {
	if path == "" {
		return nil
	}
	if timeout == 0 {
		timeout = 100 * time.Millisecond
	}
	return &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{MaxConnsPerHost: 8, IdleConnTimeout: time.Minute, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}}}
}

// Group by complete token blocks using the deployed tokenizer. These are
// local lookup keys, independent of vLLM's internal block hash algorithm.
func (k *kvRouter) tokenPrefixes(ctx context.Context, domain, group, model string, body []byte) [][32]byte {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/tokenize", bytes.NewReader(body))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := k.tokenizer.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		return nil
	}
	var out struct {
		Tokens []uint32 `json:"tokens"`
		Count  int      `json:"count"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil || json.Unmarshal(raw, &out) != nil || out.Count != len(out.Tokens) {
		return nil
	}
	mac := hmac.New(sha256.New, k.secret[:])
	ns, _ := json.Marshal([]string{"tokens", domain, group, model})
	mac.Write(ns)
	blocks := min(out.Count/k.cfg.BlockSize, 1024, k.cfg.MaxEntries)
	keys := make([][32]byte, 0, blocks)
	for i, id := range out.Tokens[:blocks*k.cfg.BlockSize] {
		var buf [4]byte
		binary.BigEndian.PutUint32(buf[:], id)
		mac.Write(buf[:])
		if (i+1)%k.cfg.BlockSize == 0 {
			keys = append(keys, [32]byte(mac.Sum(nil)))
		}
	}
	return keys
}
