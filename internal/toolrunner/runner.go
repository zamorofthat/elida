// Package toolrunner is the trusted, local dispatch boundary for the pilot.
package toolrunner

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"elida/internal/session"
	"elida/internal/toolauth"
)

type Runner struct {
	client           *http.Client
	base, token, job string
	node             session.NodeID
	read             func(context.Context, string) error
}

// New binds a worker channel to a registered node. The callback owns the
// private catalog and delivers the result. Its contents never enter receipts.
func New(socket, token, job string, node session.NodeID, read func(context.Context, string) error) *Runner {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}, DisableKeepAlives: true}
	client := &http.Client{
		Transport: tr, Timeout: 2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &Runner{client: client, base: "http://local", token: token, job: job, node: node, read: read}
}

var errUnavailable = errors.New("runner authority unavailable")

func (r *Runner) request(ctx context.Context, path string, q, reply any) error {
	method := "POST"
	var body io.Reader
	if q == nil {
		method = "GET"
	} else {
		data, err := json.Marshal(q)
		if err != nil {
			return errUnavailable
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, r.base+path, body)
	if err != nil {
		return errUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return errUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if reply == nil && resp.StatusCode == 204 {
		return nil
	}
	if reply == nil || resp.StatusCode != 200 {
		return errUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, toolauth.MaxBody+1))
	if err != nil || len(data) > toolauth.MaxBody || json.Unmarshal(data, reply, json.RejectUnknownMembers(true)) != nil {
		return errUnavailable
	}
	return nil
}

func (r *Runner) Reserve(ctx context.Context, path string, body []byte) (session.ToolTurnGrant, error) {
	q := session.ToolTurnRequest{JobID: r.job, NodeID: r.node, Method: "POST", Path: path, BodySHA256: fmt.Sprintf("%x", sha256.Sum256(body))}
	var grant session.ToolTurnGrant
	if r.request(ctx, "/v1/tool-turns", q, &grant) != nil || grant.TurnID == "" || !time.Now().Before(grant.ExpiresAt) {
		return session.ToolTurnGrant{}, errUnavailable
	}
	return grant, nil
}

// Dispatch sends one fresh authorization immediately before the fixed read.
// No retries, including after a lost receipt or an uncertain effect.
func (r *Runner) Dispatch(ctx context.Context, op toolauth.Operation) (toolauth.Receipt, error) {
	if !op.Valid() || op.JobID != r.job || op.NodeID != r.node || r.read == nil {
		return toolauth.Receipt{}, session.ErrToolDenied
	}
	q := toolauth.Request{Operation: op, Nonce: rand.Text()}
	var d toolauth.Decision
	deadline := time.Now().Add(2 * time.Second)
	if err := r.request(ctx, "/v1/tool-operations/authorize", q, &d); err != nil {
		return toolauth.Receipt{}, err
	}
	now := time.Now()
	if d.Decision != "allow" || d.OperationID != op.OperationID || d.NodeID != r.node || d.Binding != q.Binding() ||
		ctx.Err() != nil || !now.Before(deadline) || !now.Before(d.ExpiresAt) || d.ExpiresAt.After(now.Add(2*time.Second)) {
		return toolauth.Receipt{}, session.ErrToolDenied
	}
	err := r.read(ctx, op.Arguments.ID)
	receipt := toolauth.Receipt{OperationID: op.OperationID, Outcome: "succeeded"}
	if err != nil {
		receipt.Outcome = "failed"
	}
	return receipt, errors.Join(err, r.Record(ctx, receipt))
}

func (r *Runner) Record(ctx context.Context, receipt toolauth.Receipt) error {
	if !toolauth.BelongsTo(receipt.OperationID, r.job) {
		return session.ErrToolDenied
	}
	return r.request(ctx, "/v1/tool-operations/receipt", receipt, nil)
}

func (r *Runner) Lookup(ctx context.Context, id string) (toolauth.Receipt, error) {
	var receipt toolauth.Receipt
	if !toolauth.BelongsTo(id, r.job) || r.request(ctx, "/v1/tool-operations/"+id, nil, &receipt) != nil || receipt.OperationID != id {
		return toolauth.Receipt{}, errUnavailable
	}
	return receipt, nil
}
