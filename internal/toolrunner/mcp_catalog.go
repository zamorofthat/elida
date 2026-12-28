//go:build darwin || linux

package toolrunner

import (
	"context"

	"elida/internal/mcpcatalog"
	"elida/internal/toolrunner/internal/mcpstdio"
)

// MCPCatalog owns a verified, discovery-only connection. Its binding confers
// no permission to dispatch a tool.
type MCPCatalog struct {
	client *mcpstdio.Client
}

// OpenMCPCatalog starts the pinned peer for a trusted host. Both paths must
// come from the host, never from an agent, a model response or a job ticket.
func OpenMCPCatalog(ctx context.Context, registration mcpcatalog.Registration, executable, resource string) (*MCPCatalog, error) {
	client, err := mcpstdio.Open(ctx, mcpstdio.Config{
		Registration: registration, Executable: executable, Resource: resource,
	})
	if err != nil {
		return nil, err
	}
	return &MCPCatalog{client: client}, nil
}

// Binding returns the zero value once the connection is invalidated.
func (c *MCPCatalog) Binding() mcpcatalog.Binding { return c.client.Binding() }

// Done closes when the child has exited.
func (c *MCPCatalog) Done() <-chan struct{} { return c.client.Done() }

// Close invalidates the binding and waits for the child to exit.
func (c *MCPCatalog) Close() { c.client.Close() }
