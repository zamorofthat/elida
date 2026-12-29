//go:build darwin || linux

package mcpstdio

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"time"

	"elida/internal/mcpcatalog"
)

const cancelMethod = "notifications/cancelled" //nolint:misspell // Required spelling on the MCP stdio wire.

var (
	errNotSent = errors.New("MCP catalog read not sent")
	ErrUnknown = errors.New("MCP catalog read outcome unknown")
)

type readCall struct {
	id    string
	reply chan Result
}

// watch owns stdout even while idle. An unsolicited message or a reply we
// cannot correlate invalidates the generation.
func (c *Client) watch(reader *bufio.Reader) {
	defer c.stop()
	for {
		if _, err := reader.Peek(1); err != nil {
			return
		}
		c.mu.Lock()
		active := c.active
		c.mu.Unlock()
		if active == nil {
			return
		}
		raw, err := reader.ReadSlice('\n')
		if err != nil || len(raw) > maxFrame+1 || reader.Buffered() != 0 {
			return
		}
		res := parseResult(raw[:len(raw)-1], active.id)
		if res.Outcome == "unknown" {
			return
		}
		c.mu.Lock()
		active.reply <- res
		c.active = nil
		c.mu.Unlock()
	}
}

// Read issues the one v1 request. The caller has already checked the allow
// against the full operation. A write error can mean a partial send.
func (c *Client) Read(ctx context.Context, pinned mcpcatalog.Binding, sendBy time.Time) (Result, error) {
	active := &readCall{id: rand.Text(), reply: make(chan Result, 1)}
	wire, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": active.id, "method": "tools/call",
		"params": map[string]any{"_meta": clientMeta(), "name": mcpcatalog.Tool, "arguments": map[string]string{"id": "dependency-01"}},
	})
	if err != nil {
		return Result{}, errNotSent
	}
	wire = append(wire, '\n')
	c.mu.Lock()
	if c.active != nil || pinned != c.binding || c.ctx.Err() != nil || ctx.Err() != nil || !time.Now().Before(sendBy) {
		c.mu.Unlock()
		return Result{}, errNotSent
	}
	c.active = active
	n, err := c.input.Write(wire)
	c.mu.Unlock()
	if err != nil || n != len(wire) {
		return c.unconfirmed(active)
	}

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case res := <-active.reply:
		return res, nil
	case <-ctx.Done():
		c.cancelRead(active)
		// A reply can cross the cancellation notification. Allow a short
		// reporting window within the original result deadline.
		select {
		case res := <-active.reply:
			return res, nil
		case <-time.After(200 * time.Millisecond):
		case <-timer.C:
		case <-c.ctx.Done():
		}
	case <-timer.C:
		c.cancelRead(active)
	case <-c.ctx.Done():
	}
	return c.unconfirmed(active)
}

func (c *Client) cancelRead(active *readCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active != active || c.ctx.Err() != nil {
		return
	}
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": cancelMethod,
		"params": map[string]any{"_meta": clientMeta(), "requestId": active.id},
	})
	if err == nil {
		_, _ = c.input.Write(append(frame, '\n'))
	}
}

func (c *Client) unconfirmed(active *readCall) (Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case res := <-active.reply:
		return res, nil
	default:
		c.stop()
		return Result{Outcome: "unknown"}, ErrUnknown
	}
}
