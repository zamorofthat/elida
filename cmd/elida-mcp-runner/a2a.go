//go:build darwin || linux

package main

import (
	"context"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"elida/internal/a2a"
	"elida/internal/session"
	"elida/internal/toolrunner"
)

// Only the private bootstrap can select a catalog. The destination comes
// exclusively from a fresh policy file matching the enrolled digest.
type agentCatalog struct {
	Route      a2a.CatalogRoute `json:"route"`
	PolicyFile string           `json:"policy_file"`
	Stream     bool             `json:"stream,omitempty"`
	Trust      agentRoots       `json:"ca_pem,omitzero"`
}

type agentRoots struct{ pool *x509.CertPool }

func (r *agentRoots) UnmarshalJSON(data []byte) error {
	var pem string
	pool := x509.NewCertPool()
	if json.Unmarshal(data, &pem) != nil || !pool.AppendCertsFromPEM([]byte(pem)) {
		return session.ErrToolDenied
	}
	r.pool = pool
	return nil
}

func (a *agentCatalog) UnmarshalJSON(data []byte) error {
	type wire agentCatalog
	var value wire
	if json.Unmarshal(data, &value, json.RejectUnknownMembers(true)) != nil || !value.Route.Valid() ||
		!filepath.IsAbs(value.PolicyFile) || filepath.Clean(value.PolicyFile) != value.PolicyFile {
		return session.ErrToolDenied
	}
	*a = agentCatalog(value)
	return nil
}

func (a agentCatalog) policy(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Require a new regular file descriptor on each check so an atomic
	// replacement or withdrawal takes effect between discovery and send.
	file, err := os.OpenFile(a.PolicyFile, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- operator-only absolute path, bytes pinned by the enrolled route
	if err != nil {
		return nil, session.ErrToolDenied
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Size() <= 0 || info.Size() > a2a.MaxPolicyBytes {
		return nil, session.ErrToolDenied
	}
	raw, err := io.ReadAll(io.LimitReader(file, a2a.MaxPolicyBytes+1))
	if err != nil || ctx.Err() != nil || !a.Route.MatchesPolicy(raw) {
		return nil, session.ErrToolDenied
	}
	return raw, nil
}

func (b bootstrap) openReader(ctx context.Context, deliver func(string)) (*toolrunner.Runner, error) {
	a := b.Agent
	if a.Route.IsZero() {
		cfg := b.reader()
		cfg.Deliver = deliver
		// Keep the peer alive for a bounded late reply after cancellation.
		return toolrunner.NewMCPReader(context.WithoutCancel(ctx), cfg)
	}
	if b.Executable != "" || b.Resource != "" || b.Revision != 0 || b.BinarySHA256 != "" || b.ResourceSHA256 != "" {
		return nil, session.ErrToolDenied
	}
	if _, err := a.policy(ctx); err != nil {
		return nil, err
	}
	return toolrunner.NewA2AReader(toolrunner.A2AReaderConfig{
		Socket: b.Socket, Token: b.RunnerToken, Job: b.Job, Node: b.Node,
		Route: a.Route, Policy: a.policy, Stream: a.Stream, Roots: a.Trust.pool, Deliver: deliver,
	})
}

// Retry the unacknowledged evidence write once before this process exits.
// No task response is a direct catalog result.
func taskOutcome(ctx context.Context, err error) string {
	var pending *toolrunner.PendingA2AObservation
	if errors.Is(err, toolrunner.ErrA2ATaskObserved) ||
		(errors.As(err, &pending) && pending.Retry(context.WithoutCancel(ctx)) == nil) {
		return "task_observed"
	}
	return "task_unconfirmed"
}
