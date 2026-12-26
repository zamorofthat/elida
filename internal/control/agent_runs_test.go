package control

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/identity"
	"elida/internal/session"
)

type jobLogin struct{ fakeLogin }

func (v jobLogin) Verify(ctx context.Context, token string) (identity.Principal, error) {
	if token == "expired" {
		return identity.Principal{Role: "operator", Subject: "person-operator", ExpiresAt: time.Now().Add(-time.Hour)}, nil
	}
	if token == "unassigned" {
		return identity.Principal{Role: "operator", Subject: "someone", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	return v.fakeLogin.Verify(ctx, token)
}

func TestAgentRunIdentity(t *testing.T) {
	store := session.NewMemoryStore()
	m := session.NewManager(store, time.Minute)
	runs, err := m.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	runners := []config.AgentRunner{{Name: "local", Client: "dev", Operators: []string{"person-operator"}, Profiles: []string{"supervisor"}}}
	h := New(store, m, WithAuth("admin-key"), WithOIDC(jobLogin{}), WithAgentRuns(runs, "https://issuer.example", runners))
	defer h.StopStreams()
	const body = `{"runner":"local","profile":"supervisor"}`
	for _, token := range []string{"", "viewer", "approver", "admin", "admin-key", "runner-key", "unassigned", "expired"} {
		w := opRequest(h, token, "POST", "agent-runs", body, "")
		if w.Code != 401 && w.Code != 403 {
			t.Errorf("accepted %q: %d", token, w.Code)
		}
	}
	for _, bad := range []string{
		`{"runner":"local","profile":"supervisor","subject":"ops"}`,
		`{"runner":"local","runner":"local","profile":"supervisor"}`,
		body + body, strings.Repeat(" ", 4096) + body,
		strings.Replace(body, "local", "other", 1), strings.Replace(body, "supervisor", "owner", 1),
	} {
		if w := opRequest(h, "operator", "POST", "agent-runs", bad, ""); w.Code != 400 && w.Code != 403 {
			t.Errorf("bad body returned %d", w.Code)
		}
	}
	w := opRequest(h, "operator", "POST", "agent-runs", body, "")
	var grant session.AgentTicket
	if w.Code != 201 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &grant) != nil || grant.JobID == "" || grant.Ticket == "" || time.Until(grant.Deadline) <= 0 || time.Until(grant.Deadline) > time.Minute {
		t.Fatalf("invalid ticket response, status %d", w.Code)
	}
	for url, method := range map[string]string{"/v1/nodes": "POST", "/v1/jobs/" + grant.JobID + "/root": "GET"} {
		r := httptest.NewRequest(method, url, nil)
		r.Header.Set("Authorization", "Bearer runner-key")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if _, pattern := h.mux.Handler(r); pattern != "/{path...}" || rec.Code == 201 || strings.Contains(rec.Body.String(), grant.Ticket) {
			t.Fatal("runner API on control listener")
		}
	}
}
