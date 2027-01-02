package runnerapi

import (
	"bytes"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"elida/internal/approval"
	"elida/internal/mcpcatalog"
	"elida/internal/session"
	"elida/internal/toolauth"
)

func readerRegistration() mcpcatalog.Registration {
	return mcpcatalog.Registration{ServerID: mcpcatalog.ServerID, Revision: 7, ProtocolVersion: mcpcatalog.ProtocolVersion,
		SchemaSHA256: mcpcatalog.SchemaDigest(), BinarySHA256: strings.Repeat("a", 64), ResourceSHA256: strings.Repeat("b", 64)}
}

func TestMCPDeliveryClaim(t *testing.T) {
	f := reviewWithCatalog(t, false, readerRegistration())
	if w := f.attempt(f.op); w.Code != 200 {
		t.Fatalf("missing grant %d", w.Code)
	}
	q := session.MCPDelivery{OperationID: f.op.OperationID, NodeID: f.op.NodeID, MCP: f.op.MCP}
	body, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	check := func(data []byte, withApproval bool, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", "/v1/tool-operations/mcp-deliver", bytes.NewReader(data))
		if withApproval {
			req.Header.Set(approval.Header, rand.Text())
		}
		w := httptest.NewRecorder()
		handle(w, req, f.service, "local-runner")
		if w.Code != want {
			t.Fatalf("delivery status %d, want %d", w.Code, want)
		}
	}
	check([]byte("{}"), false, 400)
	check(body, true, 400)
	check(body, false, 204)
	check(body, false, 403)
}

func TestMCPRefusalBeforeIntent(t *testing.T) {
	for _, tc := range []struct {
		reply  string
		status int
	}{
		{`{"result":{"decision":"deny","revision":"r2"}}`, 403},
		{`{}`, 503},
	} {
		f := reviewWithCatalog(t, false, readerRegistration())
		f.reply.Store(tc.reply)
		f.service.Runs.SetEventSink(func(batch []session.AgentEvent) error {
			for _, event := range batch {
				if event.OperationID != "" {
					t.Error("refusal created an operation")
				}
			}
			return nil
		})
		w := f.attempt(f.op)
		if w.Code != tc.status || strings.Contains(w.Body.String(), f.op.OperationID) {
			t.Fatalf("unexpected refusal %d", w.Code)
		}
		if _, ok := f.service.Runs.ToolState(session.RunnerPrincipal{Runner: "local-runner"}, f.op.OperationID); ok {
			t.Fatal("refusal created receipt state")
		}
	}
}

func TestMCPReviewDrift(t *testing.T) {
	reg := readerRegistration()
	for _, mode := range []string{"direct", "local-review", "external-review"} {
		t.Run(mode, func(t *testing.T) {
			f := reviewWithCatalog(t, false, reg)
			if mode != "external-review" {
				f.service.Policy = nil
				f.service.ReviewAll = mode == "local-review"
			} else {
				f.reply.Store(`{"result":{"decision":"require_approval","revision":"r1"}}`)
			}
			route := f.op.MCP
			var id string
			if mode != "direct" {
				id = f.open(t)
				list := f.service.Queue.List()
				if len(list) != 1 || list[0].ToolContext.MCPServer != reg.ServerID || list[0].ToolContext.MCPRevision != reg.Revision {
					t.Fatal("review lost route")
				}
				raw, err := json.Marshal(list)
				if err != nil {
					t.Fatal(err)
				}
				for _, secret := range []string{reg.BinarySHA256, reg.ResourceSHA256, route.Generation, route.ContractDigest} {
					if bytes.Contains(raw, []byte(secret)) {
						t.Fatal("review exposed private binding")
					}
				}
				if !f.service.Queue.ReviewAs(id, "issuer", "oidc:bob", true) {
					t.Fatal("approval")
				}
			}
			var ids []string
			if id != "" {
				ids = []string{id}
			}
			before := f.queries.Load()
			for field, change := range map[string]func(*toolauth.Operation){
				"missing":   func(o *toolauth.Operation) { o.MCP = mcpcatalog.Binding{} },
				"server":    func(o *toolauth.Operation) { o.MCP.RegistrationID = "other" },
				"revision":  func(o *toolauth.Operation) { o.MCP.Revision++ },
				"contract":  func(o *toolauth.Operation) { o.MCP.ContractDigest = strings.Repeat("c", 64) },
				"process":   func(o *toolauth.Operation) { o.MCP = reg.NewBinding() },
				"schema":    func(o *toolauth.Operation) { o.Schema++ },
				"arguments": func(o *toolauth.Operation) { o.Arguments.ID = "other" },
				"draft": func(o *toolauth.Operation) {
					*o = toolauth.NewDraft(o.JobID, o.NodeID, o.TurnID, o.CallID)
					o.MCP = route
				},
			} {
				altered := f.op
				change(&altered)
				w := f.attempt(altered, ids...)
				if w.Code != 400 && w.Code != 403 {
					t.Errorf("%s: unexpected status %d", field, w.Code)
				}
			}
			if f.queries.Load() != before {
				t.Fatal("invalid route reached external policy")
			}
			if id != "" {
				altered := f.op
				altered.OperationID = altered.JobID + "." + rand.Text()
				if w := f.attempt(altered, id); w.Code != 409 {
					t.Fatalf("changed operation status %d", w.Code)
				}
			}
			if w := f.attempt(f.op, ids...); w.Code != 200 {
				t.Fatalf("matching grant: %d %s", w.Code, w.Body)
			}
			if w := f.attempt(f.op, ids...); w.Code == 200 {
				t.Fatal("second grant for a spent turn")
			}
			if mode == "external-review" && f.queries.Load() != 2 {
				t.Fatal("policy not rechecked on approved retry")
			}
			runner := session.RunnerPrincipal{Runner: "local-runner"}
			receipt := toolauth.Receipt{OperationID: f.op.OperationID, Outcome: "succeeded", DeliveryWithheld: true}
			for range 2 {
				if err := f.service.Record(t.Context(), runner, receipt); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := f.service.Lookup(t.Context(), runner, receipt.OperationID); err != nil || got != receipt {
				t.Fatal("lost receipt", err)
			}
			receipt.DeliveryWithheld = false
			if err := f.service.Record(t.Context(), runner, receipt); !errors.Is(err, session.ErrToolConflict) {
				t.Fatal("overwrote delivery status", err)
			}
		})
	}
}
