// Package toolauth defines the closed, versioned operation shared by ELIDA
// and a trusted local runner. No worker selects a handler or an identity.
package toolauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"regexp"
	"strings"
	"time"

	"elida/internal/a2a"
	"elida/internal/mcpcatalog"
	"elida/internal/session"
)

const MaxBody = 16 << 10

type Arguments struct {
	ID       string `json:"id,omitempty"`
	Template string `json:"template,omitempty"`
	Target   string `json:"target,omitempty"`
}

type Operation struct {
	session.ToolBinding
	Tool      string    `json:"tool"`
	Version   int       `json:"version"`
	Schema    int       `json:"schema"`
	Target    string    `json:"target"`
	Arguments Arguments `json:"arguments"`
}

var (
	operationPattern = regexp.MustCompile(`^ar_[A-Z2-7]{26}\.[A-Z2-7]{26}$`)
	opaque           = regexp.MustCompile(`^[A-Z2-7]{26}$`)
	callPattern      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

func ValidReviewID(id string) bool { return opaque.MatchString(id) }

func ValidOperationID(id string) bool { return operationPattern.MatchString(id) }

func BelongsTo(id, job string) bool {
	prefix, _, _ := strings.Cut(id, ".")
	return ValidOperationID(id) && prefix == job
}

func NewRead(job string, node session.NodeID, turn, call string) Operation {
	return Operation{
		ToolBinding: session.ToolBinding{JobID: job, NodeID: node, TurnID: turn, CallID: call, OperationID: job + "." + rand.Text()},
		Tool:        "catalog.read", Version: 1, Schema: 1, Target: "catalog", Arguments: Arguments{ID: "dependency-01"},
	}
}

// NewMCPRead never falls back to an unbound local read.
func NewMCPRead(job string, node session.NodeID, turn, call string, binding mcpcatalog.Binding) Operation {
	if !binding.Valid() {
		return Operation{}
	}
	op := NewRead(job, node, turn, call)
	op.MCP = binding
	return op
}

func NewA2ARead(job string, node session.NodeID, turn, call string, route a2a.CatalogRoute) Operation {
	if !route.Valid() {
		return Operation{}
	}
	op := NewRead(job, node, turn, call)
	op.A2A = route
	return op
}

func NewDraft(job string, node session.NodeID, turn, call string) Operation {
	return Operation{
		ToolBinding: session.ToolBinding{JobID: job, NodeID: node, TurnID: turn, CallID: call, OperationID: job + "." + rand.Text()},
		Tool:        "draft.create", Version: 1, Schema: 1, Target: "local-drafts", Arguments: Arguments{Template: "dependency-review-v1", Target: "local-drafts"},
	}
}

func (o Operation) Valid() bool {
	read := o.Tool == "catalog.read" && o.Target == "catalog" && o.Arguments == (Arguments{ID: "dependency-01"})
	draft := o.Tool == "draft.create" && o.Target == "local-drafts" && o.Arguments == (Arguments{Template: "dependency-review-v1", Target: "local-drafts"})
	if !o.A2A.IsZero() && (!read || !o.MCP.IsZero() || !o.A2A.Valid()) {
		return false
	}
	return (read || draft) && (o.MCP.IsZero() || read && o.MCP.Valid()) && o.Version == 1 && o.Schema == 1 &&
		BelongsTo(o.OperationID, o.JobID) && opaque.MatchString(string(o.NodeID)) && opaque.MatchString(o.TurnID) && callPattern.MatchString(o.CallID)
}

// Nonce binds even a replayed HTTP response to one outstanding dispatch.
type Request struct {
	Operation Operation `json:"operation"`
	Nonce     string    `json:"nonce"`
}

func (q Request) Valid() bool { return opaque.MatchString(q.Nonce) && q.Operation.Valid() }

type Decision struct {
	OperationID string         `json:"operation_id"`
	NodeID      session.NodeID `json:"node_id"`
	Decision    string         `json:"decision"`
	Binding     string         `json:"binding"`
	ExpiresAt   time.Time      `json:"expires_at"`
}

// Binding covers the typed operation and this dispatch's nonce. All fields
// use fixed structs with canonical arguments and no maps.
func (q Request) Binding() string {
	raw, _ := json.Marshal(q)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

type Receipt struct {
	DeliveryWithheld bool   `json:"delivery_withheld,omitzero"`
	OperationID      string `json:"operation_id"`
	Outcome          string `json:"outcome"`
	RecordRef        string `json:"record_ref,omitempty"`
}

// Reject extra members even when their value is empty or null. The two
// adapters have disjoint argument shapes.
func (a *Arguments) UnmarshalJSON(data []byte) error {
	var fields map[string]string
	if json.Unmarshal(data, &fields) != nil {
		return session.ErrToolDenied
	}
	v := Arguments{ID: fields["id"], Template: fields["template"], Target: fields["target"]}
	read := len(fields) == 1 && v.ID != ""
	draft := len(fields) == 2 && v.Template != "" && v.Target != ""
	if !read && !draft {
		return session.ErrToolDenied
	}
	*a = v
	return nil
}
