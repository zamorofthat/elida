package toolauth

import (
	"crypto/rand"
	"encoding/json/v2"
	"strings"
	"testing"

	"elida/internal/a2a"
	"elida/internal/mcpcatalog"
	"elida/internal/session"
)

func TestA2AReadBinding(t *testing.T) {
	job, node, turn := "ar_"+rand.Text(), session.NodeID(rand.Text()), rand.Text()
	local := NewRead(job, node, turn, "call")
	b, err := json.Marshal(local)
	if err != nil || strings.Contains(string(b), "a2a") {
		t.Fatal("changed local operation", err)
	}
	route := a2a.CatalogRoute{AgentID: "stock", PolicySHA256: strings.Repeat("a", 64), ExpiresAt: "2030-01-01T00:00:00Z"}
	op := NewA2ARead(job, node, turn, "call", route)
	if !op.Valid() || NewA2ARead(job, node, turn, "call", a2a.CatalogRoute{}).Valid() {
		t.Fatal("failed to bind A2A read")
	}
	req := Request{Operation: op, Nonce: rand.Text()}
	wire, err := json.Marshal(req)
	var got Request
	if err != nil || json.Unmarshal(wire, &got) != nil || got != req || !got.Valid() {
		t.Fatal("lost destination", err)
	}
	got.Operation.A2A.AgentID = "replacement"
	if req.Binding() == got.Binding() {
		t.Fatal("destination missing from decision digest")
	}
	draft := NewDraft(job, node, turn, "call")
	draft.A2A = route
	reg := mcpcatalog.Registration{ServerID: mcpcatalog.ServerID, Revision: 7, ProtocolVersion: mcpcatalog.ProtocolVersion, SchemaSHA256: mcpcatalog.SchemaDigest(), BinarySHA256: strings.Repeat("a", 64), ResourceSHA256: strings.Repeat("b", 64)}
	op.MCP = reg.NewBinding()
	if !op.MCP.Valid() || draft.Valid() || op.Valid() {
		t.Fatal("accepted wrong adapter")
	}
	for _, raw := range []string{"null", "{}", `{"agent_id":"stock"}`, `{"agent_id":"stock","policy_sha256":"` + route.PolicySHA256 + `","expires_at":"2030-01-01T00:00:00Z","endpoint":"other"}`} {
		encoded := []byte(`{"a2a":` + raw + `,` + string(b[1:]))
		var bad Operation
		if json.Unmarshal(encoded, &bad) == nil {
			t.Fatal("accepted invalid route", raw)
		}
	}
}
