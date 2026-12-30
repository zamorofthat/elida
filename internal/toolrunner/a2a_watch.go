package toolrunner

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"

	"elida/internal/session"
)

// watchA2A keeps the private connection open through the remote exchange.
// Losing the watch stops local I/O. It says nothing about remote execution.
func (r *Runner) watchA2A(ctx context.Context, q session.A2ADispatch, cancel context.CancelFunc) error {
	data, err := json.Marshal(q)
	if err != nil {
		return ErrA2ANotSent
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.base+"/v1/tool-operations/a2a-watch", bytes.NewReader(data))
	if err != nil {
		return ErrA2ANotSent
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.token)
	ready := make(chan bool, 1)
	go func() {
		defer close(ready)
		defer cancel()
		resp, err := r.client.Do(req)
		if err != nil {
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Elida-Operation-ID") != q.OperationID || resp.ContentLength >= 0 {
			return
		}
		ready <- true
		var b [1]byte
		_, _ = io.ReadFull(resp.Body, b[:])
	}()
	if !<-ready {
		return ErrA2ANotSent
	}
	return nil
}
