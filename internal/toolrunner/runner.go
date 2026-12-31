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

	"elida/internal/approval"
	"elida/internal/mcpcatalog"
	"elida/internal/session"
	"elida/internal/toolauth"
)

type catalogReader interface {
	Binding() mcpcatalog.Binding
	begin(context.Context, mcpcatalog.Binding) (func(), error)
	dispatch(context.Context, *Runner, toolauth.Operation, time.Time) (toolauth.Receipt, error)
	Close()
}

type Runner struct {
	agent            *a2aReader
	mcp              catalogReader
	client           *http.Client
	base, token, job string
	node             session.NodeID
	read             func(context.Context, string) error
	drafts           *DraftStore
	reviewID         string // set only on a private copy for one retry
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

// ErrMCPAuthorizationUnknown means the private API may have committed
// the grant, but the runner received no trustworthy decision.
var ErrMCPAuthorizationUnknown = errors.New("MCP authorization unknown")

// ErrMCPNotSent preserves a confirmed grant when the read could not start.
var ErrMCPNotSent = errors.New("MCP read not sent after authorization")

func (r *Runner) request(ctx context.Context, path string, q, reply any, reviewID string) error {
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
	if reviewID != "" {
		req.Header.Set(approval.Header, reviewID)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return errUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if reply == nil && resp.StatusCode == 204 {
		return nil
	}
	if auth, ok := q.(toolauth.Request); ok && resp.StatusCode == http.StatusForbidden && reviewID == "" {
		var challenge struct {
			Error string `json:"error"`
			ID    string `json:"approval_id"`
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, toolauth.MaxBody+1))
		if readErr == nil && len(data) <= toolauth.MaxBody && json.Unmarshal(data, &challenge, json.RejectUnknownMembers(true)) == nil && challenge.Error == "approval_required" && toolauth.ValidReviewID(challenge.ID) {
			return &PendingReview{r, auth.Operation, challenge.ID}
		}
	}
	// Keep explicit authorization refusals distinguishable from a lost
	// response. Transport errors cannot establish a policy decision.
	if _, ok := q.(toolauth.Request); ok {
		switch resp.StatusCode {
		case http.StatusForbidden:
			return session.ErrToolDenied
		case http.StatusConflict:
			return session.ErrToolConflict
		case http.StatusServiceUnavailable:
			return session.ErrToolUnavailable
		}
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

// Close stops the managed MCP peer or releases the A2A reader’s idle connections.
func (r *Runner) Close() {
	if r == nil {
		return
	}
	if r.mcp != nil {
		r.mcp.Close()
	}
	if r.agent != nil {
		r.agent.transport.CloseIdleConnections()
	}
}

// MCPBinding is valid only while the pinned process is alive.
func (r *Runner) MCPBinding() (mcpcatalog.Binding, error) {
	if r != nil && r.mcp != nil {
		if b := r.mcp.Binding(); b.Valid() {
			return b, nil
		}
	}
	return mcpcatalog.Binding{}, session.ErrToolDenied
}

func (r *Runner) Reserve(ctx context.Context, path string, body []byte) (session.ToolTurnGrant, error) {
	q := session.ToolTurnRequest{JobID: r.job, NodeID: r.node, Method: "POST", Path: path, BodySHA256: fmt.Sprintf("%x", sha256.Sum256(body))}
	if r.agent != nil {
		q.A2A = r.agent.route
	}
	if r.mcp != nil {
		binding, err := r.MCPBinding()
		if err != nil {
			return session.ToolTurnGrant{}, err
		}
		q.MCP = binding
	}
	var grant session.ToolTurnGrant
	if r.request(ctx, "/v1/tool-turns", q, &grant, "") != nil || grant.TurnID == "" || !time.Now().Before(grant.ExpiresAt) {
		return session.ToolTurnGrant{}, errUnavailable
	}
	return grant, nil
}

// PendingReview stays in the trusted runner. The worker receives no
// handle and cannot substitute another operation when the runner retries.
type PendingReview struct {
	runner    *Runner
	operation toolauth.Operation
	id        string
}

func (*PendingReview) Error() string { return "approval required" }
func (p *PendingReview) Retry(ctx context.Context) (toolauth.Receipt, error) {
	if p == nil || p.runner == nil || !toolauth.ValidReviewID(p.id) {
		return toolauth.Receipt{}, session.ErrToolDenied
	}
	retry := *p.runner
	retry.reviewID = p.id
	return retry.Dispatch(ctx, p.operation)
}

// Dispatch validates both first attempts and retries. Only PendingReview
// can supply a handle, paired with the original operation captured by value.
func (r *Runner) Dispatch(ctx context.Context, op toolauth.Operation) (toolauth.Receipt, error) {
	if r == nil || !op.Valid() || op.JobID != r.job || op.NodeID != r.node {
		return toolauth.Receipt{}, session.ErrToolDenied
	}
	draft := op.Tool == "draft.create"
	if r.agent != nil {
		if op.A2A != r.agent.route {
			return toolauth.Receipt{}, session.ErrToolDenied
		}
	} else if !op.A2A.IsZero() {
		return toolauth.Receipt{}, session.ErrToolDenied
	} else if r.mcp != nil {
		if op.MCP.IsZero() {
			return toolauth.Receipt{}, session.ErrToolDenied
		}
		release, err := r.mcp.begin(ctx, op.MCP)
		if err != nil {
			return toolauth.Receipt{}, session.ErrToolDenied
		}
		defer release()
	} else if !op.MCP.IsZero() || draft && r.drafts == nil || !draft && r.read == nil {
		return toolauth.Receipt{}, session.ErrToolDenied
	}
	q := toolauth.Request{Operation: op, Nonce: rand.Text()}
	var d toolauth.Decision
	deadline := time.Now().Add(2 * time.Second)
	if err := r.request(ctx, "/v1/tool-operations/authorize", q, &d, r.reviewID); err != nil {
		if r.agent != nil && errors.Is(err, errUnavailable) {
			return unconfirmedA2A(op, ErrA2AAuthorizationUnknown)
		}
		if r.mcp != nil && errors.Is(err, errUnavailable) {
			return toolauth.Receipt{}, ErrMCPAuthorizationUnknown
		}
		return toolauth.Receipt{}, err
	}
	now := time.Now()
	bound := d.OperationID == op.OperationID && d.NodeID == r.node && d.Binding == q.Binding()
	if bound && d.Decision == "deny" {
		return toolauth.Receipt{}, session.ErrToolDenied
	}
	if !bound || d.Decision != "allow" || d.ExpiresAt.After(now.Add(2*time.Second)) {
		if r.agent != nil {
			return unconfirmedA2A(op, ErrA2AAuthorizationUnknown)
		}
		if r.mcp != nil {
			return toolauth.Receipt{}, ErrMCPAuthorizationUnknown
		}
		return toolauth.Receipt{}, session.ErrToolDenied
	}
	if !now.Before(deadline) || !now.Before(d.ExpiresAt) || draft && !toolauth.ValidReviewID(r.reviewID) {
		if r.agent != nil {
			return unconfirmedA2A(op, ErrA2ANotSent)
		}
		if r.mcp != nil {
			return toolauth.Receipt{}, ErrMCPNotSent
		}
		return toolauth.Receipt{}, session.ErrToolDenied
	}
	if d.ExpiresAt.Before(deadline) {
		deadline = d.ExpiresAt
	}
	if draft {
		return r.createDraft(ctx, op, deadline)
	}
	if r.agent != nil {
		return r.agent.dispatch(ctx, r, op, deadline)
	}
	if r.mcp != nil {
		return r.mcp.dispatch(ctx, r, op, deadline)
	}
	if ctx.Err() != nil {
		return toolauth.Receipt{}, session.ErrToolDenied
	}
	err := r.read(ctx, op.Arguments.ID)
	receipt := toolauth.Receipt{OperationID: op.OperationID, Outcome: "succeeded"}
	if err != nil {
		receipt.Outcome = "failed"
	}
	return r.reportOutcome(ctx, receipt, err)
}

// Once the adapter returns a known outcome, give its receipt a bounded
// delivery window even if the caller canceled during the operation.
func (r *Runner) reportOutcome(ctx context.Context, rec toolauth.Receipt, effectErr error) (toolauth.Receipt, error) {
	report, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	return rec, errors.Join(effectErr, r.Record(report, rec))
}

func (r *Runner) Record(ctx context.Context, receipt toolauth.Receipt) error {
	if !toolauth.BelongsTo(receipt.OperationID, r.job) {
		return session.ErrToolDenied
	}
	if r.drafts != nil {
		if !receipt.ValidDraft() {
			return session.ErrToolDenied
		}
		evidence, err := r.observed(ctx, receipt.OperationID)
		if err != nil || (receipt.Outcome == "succeeded" || evidence.Outcome == "succeeded") && evidence != receipt {
			return session.ErrToolConflict
		}
	} else if !receipt.ValidRead() {
		return session.ErrToolDenied
	}
	return r.request(ctx, "/v1/tool-operations/receipt", receipt, nil, "")
}

func (r *Runner) Lookup(ctx context.Context, id string) (toolauth.Receipt, error) {
	var receipt toolauth.Receipt
	if !toolauth.BelongsTo(id, r.job) || r.request(ctx, "/v1/tool-operations/"+id, nil, &receipt, "") != nil || receipt.OperationID != id {
		return toolauth.Receipt{}, errUnavailable
	}
	if (receipt.Outcome == "unknown" || receipt.Outcome == "denied") && receipt.RecordRef == "" ||
		r.drafts != nil && receipt.ValidDraft() || r.drafts == nil && receipt.ValidRead() {
		return receipt, nil
	}
	return toolauth.Receipt{}, errUnavailable
}
