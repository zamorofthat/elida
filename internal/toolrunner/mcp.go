//go:build darwin || linux

package toolrunner

import (
	"context"
	"errors"
	"sync"
	"time"

	"elida/internal/mcpcatalog"
	"elida/internal/session"
	"elida/internal/toolauth"
	"elida/internal/toolrunner/internal/mcpstdio"
)

// ErrMCPUnknown means the read may have reached the peer. Never resend it.
var ErrMCPUnknown = mcpstdio.ErrUnknown

// ErrMCPToolFailed is a confirmed tool error whose failure receipt was stored.
// An unacknowledged receipt returns the reporting error instead.
var ErrMCPToolFailed = errors.New("MCP catalog read failed")

// MCPReaderConfig is supplied by the trusted host. Deliver receives only an
// untrusted status enum, never the original result or execution credentials.
// The callback must accept it locally without waiting for the worker.
type MCPReaderConfig struct {
	Socket, Token, Job   string
	Node                 session.NodeID
	Registration         mcpcatalog.Registration
	Executable, Resource string
	Deliver              func(status string)
}

type mcpReader struct {
	*mcpstdio.Client
	deliver func(string)
	attempt sync.Mutex
}

// NewMCPReader binds a private peer until ctx is canceled or the runner is
// closed. Callers that detach cancellation must call Close to stop the peer
// and invalidate outstanding approval handles.
func NewMCPReader(ctx context.Context, cfg MCPReaderConfig) (*Runner, error) {
	if cfg.Socket == "" || cfg.Token == "" || cfg.Job == "" || cfg.Node == "" || cfg.Deliver == nil {
		return nil, session.ErrToolDenied
	}
	client, err := mcpstdio.Open(ctx, mcpstdio.Config{Registration: cfg.Registration, Executable: cfg.Executable, Resource: cfg.Resource})
	if err != nil {
		return nil, err
	}
	r := New(cfg.Socket, cfg.Token, cfg.Job, cfg.Node, nil)
	r.mcp = &mcpReader{Client: client, deliver: cfg.Deliver}
	return r, nil
}

// A retry shares the same connection. Keep a competing refresh from
// displacing an already authorized read, without holding a session lock.
func (m *mcpReader) begin(ctx context.Context, pinned mcpcatalog.Binding) (func(), error) {
	if !m.attempt.TryLock() {
		return nil, session.ErrToolDenied
	}
	if err := m.Revalidate(ctx, pinned); err != nil {
		m.attempt.Unlock()
		return nil, err
	}
	return m.attempt.Unlock, nil
}

func (m *mcpReader) dispatch(ctx context.Context, r *Runner, op toolauth.Operation, sendBy time.Time) (toolauth.Receipt, error) {
	result, err := m.Read(ctx, op.MCP, sendBy)
	if err != nil {
		if errors.Is(err, mcpstdio.ErrNotSent) {
			return toolauth.Receipt{}, ErrMCPNotSent
		}
		return toolauth.Receipt{}, err
	}
	receipt := toolauth.Receipt{OperationID: op.OperationID, Outcome: result.Outcome, DeliveryWithheld: result.DeliveryWithheld}
	if result.Outcome == "failed" {
		if _, err := r.reportOutcome(ctx, receipt, nil); err != nil {
			return receipt, err
		}
		return receipt, ErrMCPToolFailed
	}
	if !receipt.DeliveryWithheld {
		q := session.MCPDelivery{OperationID: op.OperationID, NodeID: op.NodeID, MCP: op.MCP}
		receipt.DeliveryWithheld = r.request(ctx, "/v1/tool-operations/mcp-deliver", q, nil, "") != nil || ctx.Err() != nil
	}
	if !receipt.DeliveryWithheld {
		m.deliver(result.Status)
	}
	return r.reportOutcome(ctx, receipt, nil)
}
