package pdp

import (
	"context"
	"encoding/json/v2"
	"errors"
	"regexp"
)

// ToolInput is the complete allowlist for the separate tool policy endpoint.
type ToolInput struct {
	Client        string `json:"client"`
	Profile       string `json:"profile"`
	Depth         int    `json:"depth"`
	Tool          string `json:"tool"`
	Schema        int    `json:"schema"`
	Destination   string `json:"destination"`
	LocalRevision uint64 `json:"local_revision"`
}

type ToolResult struct {
	Decision Decision `json:"decision"`
	Revision string   `json:"revision"`
}

var revisionLabel = regexp.MustCompile("^[A-Za-z0-9._:/-]{1,128}$")

func (c *Client) DecideTool(ctx context.Context, in ToolInput) (ToolResult, error) {
	denied := ToolResult{Decision: Deny}
	data, err := c.query(ctx, struct {
		Version int    `json:"version"`
		Action  string `json:"action"`
		ToolInput
	}{1, "tool.execute", in})
	if err != nil {
		return denied, err
	}
	var out struct {
		Result     ToolResult `json:"result"`
		DecisionID string     `json:"decision_id"`
	}
	if json.Unmarshal(data, &out, json.RejectUnknownMembers(true)) == nil && revisionLabel.MatchString(out.Result.Revision) {
		switch out.Result.Decision {
		case Allow, Deny, RequireApproval:
			return out.Result, nil
		}
	}
	return denied, errors.New("pdp: invalid tool decision or revision")
}
