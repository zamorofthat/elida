//go:build darwin || linux

package toolrunner

import (
	"context"
	"errors"
	"time"

	"elida/internal/mcpcatalog"
	"elida/internal/session"
	"elida/internal/toolauth"
	"elida/internal/toolrunner/internal/mcpstdio"
)

// ErrMCPUnknown means the read may have reached the peer. Never resend it.
var ErrMCPUnknown = mcpstdio.ErrUnknown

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
}

// NewMCPReader binds a single private peer for the lifetime of ctx. Closing
// the reader invalidates the binding and outstanding approval handles.
func NewMCPReader(ctx context.Context, cfg MCPReaderConfig) (*Runner, error) {
	if cfg.Socket == "" || cfg.Token == "" || cfg.Job == "" || cfg.Node == "" || cfg.Deliver == nil {
		return nil, session.ErrToolDenied
	}
	client, err := mcpstdio.Open(ctx, mcpstdio.Config{Registration: cfg.Registration, Executable: cfg.Executable, Resource: cfg.Resource})
	if err != nil {
		return nil, err
	}
	r := New(cfg.Socket, cfg.Token, cfg.Job, cfg.Node, nil)
	r.mcp = &mcpReader{client, cfg.Deliver}
	return r, nil
}

func (m *mcpReader) dispatch(ctx context.Context, r *Runner, op toolauth.Operation, sendBy time.Time) (toolauth.Receipt, error) {
	result, err := m.Read(ctx, op.MCP, sendBy)
	if err != nil {
		return toolauth.Receipt{}, err
	}
	receipt := toolauth.Receipt{OperationID: op.OperationID, Outcome: result.Outcome, DeliveryWithheld: result.DeliveryWithheld}
	if result.Outcome == "failed" {
		return r.reportOutcome(ctx, receipt, errors.New("MCP catalog read failed"))
	}
	if ctx.Err() != nil {
		receipt.DeliveryWithheld = true
	}
	if !receipt.DeliveryWithheld {
		m.deliver(result.Status)
	}
	return r.reportOutcome(ctx, receipt, nil)
}
