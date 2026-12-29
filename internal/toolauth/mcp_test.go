package toolauth

import (
	"crypto/rand"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"elida/internal/mcpcatalog"
	"elida/internal/session"
)

func TestMCPLegacyWire(t *testing.T) {
	job, node, turn := "ar_"+rand.Text(), session.NodeID(rand.Text()), rand.Text()
	op := NewRead(job, node, turn, "call")
	req := Request{Operation: op, Nonce: rand.Text()}
	reserve := session.ToolTurnRequest{JobID: job, NodeID: node, Method: "POST", Path: "/v1/messages", BodySHA256: strings.Repeat("0", 64)}
	draft := NewDraft(job, node, turn, "call")
	prefix := func(o Operation) string {
		return fmt.Sprintf(`{"job_id":"%s","node_id":"%s","turn_id":"%s","call_id":"call","operation_id":"%s",`, job, node, turn, o.OperationID)
	}
	for _, tc := range []struct {
		value any
		want  string
	}{
		{reserve, fmt.Sprintf(`{"job_id":"%s","node_id":"%s","method":"POST","path":"/v1/messages","body_sha256":"%s"}`, job, node, reserve.BodySHA256)},
		{req, `{"operation":` + prefix(op) + `"tool":"catalog.read","version":1,"schema":1,"target":"catalog","arguments":{"id":"dependency-01"}},"nonce":"` + req.Nonce + `"}`},
		{draft, prefix(draft) + `"tool":"draft.create","version":1,"schema":1,"target":"local-drafts","arguments":{"template":"dependency-review-v1","target":"local-drafts"}}`},
		{Receipt{OperationID: op.OperationID, Outcome: "succeeded"}, `{"operation_id":"` + op.OperationID + `","outcome":"succeeded"}`},
	} {
		raw, err := json.Marshal(tc.value)
		if err != nil || string(raw) != tc.want {
			t.Fatalf("changed local %T: %s (%v)", tc.value, raw, err)
		}
	}
	binding := req.Binding()
	req.Operation.MCP = mcpcatalog.Binding{RegistrationID: mcpcatalog.ServerID, Revision: 1, Generation: rand.Text(), ContractDigest: strings.Repeat("a", 64)}
	if !req.Valid() || req.Binding() == binding {
		t.Fatal("missing binding in grant proof")
	}
	binding = req.Binding()
	req.Operation.MCP.Generation = rand.Text()
	if req.Binding() == binding {
		t.Fatal("grant proof survived process replacement")
	}
	binding = req.Binding()
	req.Nonce = rand.Text()
	if req.Binding() == binding {
		t.Fatal("grant proof survived nonce replacement")
	}
	for _, malformed := range []string{"null", "{}", `{"registration_id":"catalog-local","generation":"x"}`} {
		raw := []byte(`{"mcp":` + malformed + "}")
		for _, dest := range []any{&session.ToolTurnRequest{}, &Operation{}} {
			if json.Unmarshal(raw, dest) == nil {
				t.Fatal("malformed route downgraded to local", malformed)
			}
		}
	}
	for _, outcome := range []string{"failed", "canceled", "succeeded"} {
		rec := Receipt{OperationID: op.OperationID, Outcome: outcome, DeliveryWithheld: true}
		if rec.ValidDraft() || rec.ValidRead() != (outcome == "succeeded") {
			t.Fatal("incorrect delivery status", outcome)
		}
	}
}
