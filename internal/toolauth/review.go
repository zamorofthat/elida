package toolauth

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"strings"

	"elida/internal/approval"
	"elida/internal/pdp"
	"elida/internal/session"
)

type Service struct {
	Runs      *session.AgentRuns
	Queue     *approval.Queue
	Policy    *pdp.Client
	ReviewAll bool
	Drafts    DraftHistory
	Clients   map[string]string
}

func (s *Service) Authorize(ctx context.Context, p session.RunnerPrincipal, op Operation, id string) (Decision, error) {
	if !op.Valid() || id != "" && !ValidReviewID(id) {
		return Decision{}, session.ErrToolDenied
	}
	var evaluate func(context.Context, session.ToolFacts) (session.ToolGate, error)
	if s.Policy != nil || s.ReviewAll || op.Tool == "draft.create" || id != "" {
		evaluate = func(ctx context.Context, f session.ToolFacts) (session.ToolGate, error) {
			return s.review(ctx, f, op, id)
		}
	}
	until, err := s.Runs.ReserveTool(ctx, p, op.ToolBinding, op.Tool, evaluate)
	if err != nil {
		return Decision{}, err
	}
	return Decision{OperationID: op.OperationID, NodeID: op.NodeID, Decision: "allow", ExpiresAt: until.UTC()}, nil
}

func (s *Service) review(ctx context.Context, f session.ToolFacts, op Operation, id string) (session.ToolGate, error) {
	actor := f.Initiator
	if op.Tool == "draft.create" {
		if s.Drafts == nil {
			return session.ToolGate{}, session.ErrToolUnavailable
		}
		if actor.Client == "" || s.Clients[actor.Runner] != actor.Client {
			return session.ToolGate{}, session.ErrToolDenied
		}
	}
	destination := op.Target
	if !f.Turn.A2A.IsZero() {
		// Keep operator pins local while letting policy distinguish a remote read.
		destination = "a2a-catalog"
	}
	result := pdp.ToolResult{Decision: pdp.Allow}
	if s.Policy != nil {
		var err error
		result, err = s.Policy.DecideTool(ctx, pdp.ToolInput{
			Client: actor.Client, Profile: string(f.Profile), Depth: f.Depth,
			Tool: op.Tool, Schema: op.Schema, Destination: destination, LocalRevision: f.Revision,
		})
		if err != nil {
			return session.ToolGate{}, session.ErrToolUnavailable
		}
		if result.Decision == pdp.Deny {
			return session.ToolGate{Denied: true}, nil
		}
	}
	required := s.ReviewAll || op.Tool == "draft.create" || result.Decision == pdp.RequireApproval
	if !required {
		return session.ToolGate{ID: id}, nil
	}
	if s.Queue == nil {
		return session.ToolGate{}, session.ErrToolUnavailable
	}

	// The dispatch nonce changes on retry. All facts checked by the reviewer
	// are typed values and fixed arrays, independent of that transport nonce.
	data, err := json.Marshal(struct {
		Facts     session.ToolFacts
		Operation Operation
		Policy    pdp.ToolResult
	}{f, op, result}, json.Deterministic(true))
	if err != nil {
		return session.ToolGate{}, session.ErrToolDenied
	}
	binding := sha256.Sum256(data)
	resource := op.Arguments.ID
	if op.Tool == "draft.create" {
		resource = op.Arguments.Template
	}
	path := make([]string, 0, len(f.Chain))
	for i := len(f.Chain) - 1; i >= 0; i-- {
		if f.Chain[i].Node != "" {
			path = append(path, string(f.Chain[i].Node))
		}
	}
	labels := approval.ToolReview{
		Context: approval.ToolContext{
			NodePath: strings.Join(path, "/"), LocalRevision: f.Revision, ExternalRevision: result.Revision,
			A2AAgent: f.Turn.A2A.AgentID, A2APolicySHA256: f.Turn.A2A.PolicySHA256,
			MCPServer: f.Turn.MCP.RegistrationID, MCPRevision: f.Turn.MCP.Revision,
		},
		Issuer: actor.Issuer, Subject: actor.Subject, Runner: actor.Runner, Client: actor.Client,
		Profile: string(f.Profile), Tool: op.Tool, Resource: resource, Target: destination, OperationID: op.OperationID,
	}
	return session.ToolGate{ID: id, Required: true, Binding: binding,
		Cancel: func(handle string) { s.Queue.CancelTool(handle, binding) },
		Open:   func() (string, error) { return s.Queue.OpenTool(labels, binding, f.ExpiresAt) },
		Approved: func(consume bool) bool {
			if consume {
				return s.Queue.ConsumeTool(id, binding)
			}
			return s.Queue.ToolApproved(id, binding)
		},
	}, nil
}
