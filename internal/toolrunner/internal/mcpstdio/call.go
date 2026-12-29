//go:build darwin || linux

package mcpstdio

import (
	"bufio"
	"bytes"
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

const resultBudget = 5 * time.Second

type exchange struct {
	id    string
	reply chan []byte
}

// watch owns stdout even while idle. An unsolicited message or a reply we
// cannot correlate invalidates the generation.
func (c *Client) watch(reader *bufio.Reader) {
	defer func() {
		c.stop()
		c.mu.Lock()
		if c.active != nil {
			close(c.active.reply)
			c.active = nil
		}
		c.mu.Unlock()
	}()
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
		c.mu.Lock()
		active.reply <- bytes.Clone(raw[:len(raw)-1])
		c.active = nil
		c.mu.Unlock()
	}
}

// Revalidate checks the same child's identity and exact tool schemas before
// requesting authority. Neither an old listing nor silence proves freshness.
func (c *Client) Revalidate(ctx context.Context, pinned mcpcatalog.Binding) error {
	if ctx.Err() != nil || c.Binding() != pinned {
		return errDiscovery
	}
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	deadline, _ := check.Deadline()
	err := checkCatalog(func(method string, result discoveryResult) error {
		req, err := c.send(check, pinned, deadline, method, map[string]any{"_meta": clientMeta()})
		if err != nil {
			return errDiscovery
		}
		select {
		case frame := <-req.reply:
			return validateReply(frame, req.id, result)
		case <-check.Done():
			return errDiscovery
		}
	})
	if err != nil || check.Err() != nil || c.ctx.Err() != nil {
		c.stop()
		return errDiscovery
	}
	return nil
}

func (c *Client) send(ctx context.Context, pinned mcpcatalog.Binding, sendBy time.Time, method string, params map[string]any) (*exchange, error) {
	active := &exchange{id: rand.Text(), reply: make(chan []byte, 1)}
	wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": active.id, "method": method, "params": params})
	if err != nil {
		return nil, errNotSent
	}
	wire = append(wire, '\n')
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active != nil || pinned != c.binding || c.ctx.Err() != nil || ctx.Err() != nil || !time.Now().Before(sendBy) {
		return nil, errNotSent
	}
	c.active = active
	if n, err := c.input.Write(wire); err != nil || n != len(wire) {
		c.stop()
		return nil, ErrUnknown
	}
	return active, nil
}

// Read issues the one v1 request. The caller has already checked the allow
// against the full operation. A write error can mean a partial send.
func (c *Client) Read(ctx context.Context, pinned mcpcatalog.Binding, sendBy time.Time) (Result, error) {
	active, err := c.send(ctx, pinned, sendBy, "tools/call", map[string]any{
		"_meta": clientMeta(), "name": mcpcatalog.Tool, "arguments": map[string]string{"id": "dependency-01"},
	})
	if err != nil {
		if errors.Is(err, ErrUnknown) {
			return Result{Outcome: "unknown"}, err
		}
		return Result{}, err
	}
	// stdout, not process exit, determines whether a reply was received.
	timer := time.NewTimer(resultBudget)
	defer timer.Stop()
	select {
	case frame := <-active.reply:
		return c.complete(active, frame)
	case <-ctx.Done():
		c.cancelRead(active)
		// A reply can cross the cancellation notification. Allow a short
		// reporting window within the original result deadline.
		select {
		case frame := <-active.reply:
			return c.complete(active, frame)
		case <-time.After(200 * time.Millisecond):
		case <-timer.C:
		}
	case <-timer.C:
		c.cancelRead(active)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case frame := <-active.reply:
		return c.complete(active, frame)
	default:
		c.stop()
		return Result{Outcome: "unknown"}, ErrUnknown
	}
}

func (c *Client) complete(active *exchange, frame []byte) (Result, error) {
	result := parseResult(frame, active.id)
	if result.Outcome == "unknown" {
		c.stop()
		return result, ErrUnknown
	}
	return result, nil
}

func (c *Client) cancelRead(active *exchange) {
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
