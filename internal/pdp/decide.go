package pdp

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Input is the complete metadata shared with the policy server. Path must be
// an absolute path without a query string. Subject is an identifier, never a key.
type Input struct {
	Action    string `json:"action"`
	Subject   string `json:"subject"`
	SessionID string `json:"session_id"`
	Model     string `json:"model"`
	Method    string `json:"method"`
	Path      string `json:"path"`
}

// Decision is the policy result for a single action.
type Decision string

const (
	Allow           Decision = "allow"
	Deny            Decision = "deny"
	RequireApproval Decision = "require_approval"

	maxPayload = 16 << 10
)

// Decide returns Deny with a sanitized error on any failure. An explicit
// policy denial returns Deny with no error.
func (c *Client) Decide(ctx context.Context, input Input) (Decision, error) {
	size := len(input.Action) + len(input.Subject) + len(input.SessionID) + len(input.Model) + len(input.Method) + len(input.Path)
	if size > maxPayload || (input.Path != "" && !strings.HasPrefix(input.Path, "/")) || strings.ContainsAny(input.Path, "?#") {
		return Deny, errors.New("pdp: invalid request metadata")
	}
	data, err := c.query(ctx, input)
	if err != nil {
		return Deny, err
	}
	// JSON v2 rejects duplicate keys. RejectUnknownMembers also rejects
	// unexpected fields, including "result" with different capitalization.
	// OPA can add a decision_id when decision logging is enabled.
	var response struct {
		Result     any    `json:"result"`
		DecisionID string `json:"decision_id"`
	}
	if err := json.Unmarshal(data, &response, json.RejectUnknownMembers(true)); err != nil {
		return Deny, errors.New("pdp: invalid response")
	}
	switch response.Result {
	case "allow", true:
		return Allow, nil
	case "deny", false:
		return Deny, nil
	case "require_approval":
		return RequireApproval, nil
	default:
		return Deny, errors.New("pdp: missing or unknown decision")
	}
}

func (c *Client) query(ctx context.Context, input any) ([]byte, error) {
	body, err := json.Marshal(struct {
		Input any `json:"input"`
	}{input})
	if err != nil || len(body) > maxPayload {
		return nil, errors.New("pdp: invalid request payload")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("pdp: invalid request")
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, errors.New("pdp: request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pdp: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPayload+1))
	if err != nil || len(data) > maxPayload {
		return nil, errors.New("pdp: unreadable or oversized response")
	}

	return data, nil
}
