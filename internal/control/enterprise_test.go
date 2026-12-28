package control

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/approval"
	"elida/internal/fleet"
	"elida/internal/identity"
	"elida/internal/session"
)

type fakeLogin struct{}

func (fakeLogin) Verify(_ context.Context, token string) (identity.Principal, error) {
	if token == "unmapped" {
		return identity.Principal{}, identity.ErrNoRole
	}
	if !identity.ValidRole(token) {
		return identity.Principal{}, identity.ErrInvalidToken
	}
	return identity.Principal{Subject: "person-" + token, Role: token, ExpiresAt: time.Now().Add(time.Minute)}, nil
}

func opRequest(h *Handler, token, method, path, body, id string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/control/"+path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if id != "" {
		r.Header.Set(approval.Header, id)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestControlRoles(t *testing.T) {
	store := session.NewMemoryStore()
	h := New(store, session.NewManager(store, time.Minute), WithAuth(""), WithOIDC(fakeLogin{}))
	defer h.StopStreams()
	for _, tc := range []struct {
		token, method, path string
		status              int
	}{
		{"", "GET", "health", 200}, {"", "GET", "sessions", 401}, {"bad", "GET", "stats", 401}, {"unmapped", "GET", "stats", 403},
		{"viewer", "GET", "stats", 200}, {"viewer", "GET", "sessions", 403}, {"viewer", "GET", "settings", 403},
		{"operator", "GET", "sessions", 200}, {"operator", "GET", "sessions/s/turns", 403}, {"operator", "PUT", "settings", 403},
		{"operator", "POST", "sessions/missing/kill", 404}, {"operator", "GET", "sessions/../settings", 403},
		{"approver", "GET", "sessions", 403}, {"admin", "GET", "sessions", 200}, {"admin", "GET", "approvals", 403},
		{"viewer", "GET", "outcomes", 403},
	} {
		w := opRequest(h, tc.token, tc.method, tc.path, "", "")
		if w.Code != tc.status {
			t.Errorf("%+v got %d %s", tc, w.Code, w.Body.String())
		}
	}
	r := httptest.NewRequest("GET", "/control/stats", nil)
	r.Header.Set("X-API-Key", "wrong")
	r.Header.Set("Authorization", "Bearer admin")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal("mixed credentials accepted")
	}
}

func TestApprovalForSessionResume(t *testing.T) {
	store := session.NewMemoryStore()
	m := session.NewManager(store, time.Minute)
	m.GetOrCreate("s", "backend", "")
	cfg := approval.Config{Enabled: true, Actions: []string{"session.resume", "settings.write"}}
	q := approval.New(cfg)
	h := New(store, m, WithAuth("key"), WithOIDC(fakeLogin{}), WithApprovals(cfg, q))
	defer h.StopStreams()
	if w := opRequest(h, "operator", "POST", "sessions/s/kill", "", ""); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	w := opRequest(h, "operator", "POST", "sessions/s/resume", "", "")
	var pending struct {
		ID string `json:"approval_id"`
	}
	if w.Code != 403 || json.Unmarshal(w.Body.Bytes(), &pending) != nil || pending.ID == "" {
		t.Fatalf("expected pending, got %d %s", w.Code, w.Body.String())
	}
	if w := opRequest(h, "approver", "GET", "approvals", "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), pending.ID) {
		t.Fatal(w.Body.String())
	}
	review := "approvals/" + pending.ID + "/approve"
	for _, token := range []string{"key", "operator", "admin"} {
		if opRequest(h, token, "POST", review, "", "").Code != 403 {
			t.Fatal("non-reviewer approved")
		}
	}
	if opRequest(h, "approver", "POST", review, "", "").Code != 200 {
		t.Fatal("review failed")
	}
	if opRequest(h, "key", "POST", "sessions/s/resume", "", pending.ID).Code != 403 {
		t.Fatal("approval transferred")
	}
	if opRequest(h, "operator", "POST", "sessions/s/resume", "", pending.ID).Code != 200 {
		t.Fatal("resume failed")
	}
	if len(q.List()) != 0 {
		t.Fatal("approval not consumed")
	}
	for _, path := range []string{"settings", "settings/local", "%73ettings"} {
		w := opRequest(h, "admin", "PUT", path, "private", "")
		if w.Code != 403 || !strings.Contains(w.Body.String(), "approval_required") {
			t.Errorf("unguarded %s %d", path, w.Code)
		}
	}
}

func TestResumeApprovalOnlyAuthorizesOneKill(t *testing.T) {
	for name, store := range map[string]session.Store{"memory": session.NewMemoryStore(), "copy": session.NewCopyStore()} {
		t.Run(name, func(t *testing.T) {
			m := session.NewManager(store, time.Minute)
			stale := m.GetOrCreate("s", "backend", "")
			cfg := approval.Config{Enabled: true, Actions: []string{"session.resume"}}
			h := New(store, m, WithOIDC(fakeLogin{}), WithApprovals(cfg, approval.New(cfg)))
			defer h.StopStreams()
			resume := func(id string) *httptest.ResponseRecorder {
				return opRequest(h, "operator", "POST", "sessions/s/resume", "", id)
			}
			grant := func() string {
				t.Helper()
				w := resume("")
				var pending struct {
					ID string `json:"approval_id"`
				}
				if w.Code != 403 || json.Unmarshal(w.Body.Bytes(), &pending) != nil || pending.ID == "" {
					t.Fatalf("expected pending approval, got %d %s", w.Code, w.Body.String())
				}
				if w = opRequest(h, "approver", "POST", "approvals/"+pending.ID+"/approve", "", ""); w.Code != 200 {
					t.Fatalf("review failed: %d %s", w.Code, w.Body.String())
				}
				return pending.ID
			}
			if !m.Kill("s") {
				t.Fatal("first kill failed")
			}
			first, spare := grant(), grant()
			if resume(first).Code != 200 || !m.Kill("s") {
				t.Fatal("could not resume and kill the session again")
			}
			// An in-flight request from before the first kill can finish late.
			m.Persist(stale)
			if w := resume(spare); w.Code != 403 {
				t.Fatalf("prior approval accepted after second kill: %d %s", w.Code, w.Body.String())
			}
			if s, ok := m.Get("s"); !ok || s.GetState() != session.Killed {
				t.Fatal("second kill was lifted")
			}
			if w := resume(grant()); w.Code != 200 {
				t.Fatalf("current approval refused: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestFleetChangeNeedsHumanReview(t *testing.T) {
	t.Setenv("AGENT_KEY", strings.Repeat("x", 40))
	f, err := fleet.New(fleet.Config{StateFile: filepath.Join(t.TempDir(), "fleet.json"), Agents: []fleet.AgentConfig{{ID: "east", TokenEnv: "AGENT_KEY"}}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := approval.Config{Enabled: true, Actions: []string{"fleet.write"}}
	q := approval.New(cfg)
	h := New(nil, nil, WithOIDC(fakeLogin{}), WithApprovals(cfg, q), WithFleetManager(f))
	defer h.StopStreams()
	const policy = `{"id":"east","revision":1,"suspended":false,"allowed_models":["local"]}`
	if opRequest(h, "operator", "PUT", "fleet", policy, "").Code != 403 || len(q.List()) != 0 {
		t.Fatal("operator proposed a fleet policy")
	}
	if opRequest(h, "admin", "PUT", "fleet", policy, "").Code != 403 || len(q.List()) != 1 {
		t.Fatal("unguarded fleet change")
	}
	req := q.List()[0]
	if req.Target != "east" || opRequest(h, "approver", "POST", "approvals/"+req.ID+"/deny", "", "").Code != 200 {
		t.Fatal("denial failed")
	}
	if opRequest(h, "admin", "PUT", "fleet", policy, req.ID).Code != 403 {
		t.Fatal("denial bypassed")
	}
	pending := opRequest(h, "admin", "PUT", "fleet", policy, "")
	var retry struct {
		ID string `json:"approval_id"`
	}
	if json.Unmarshal(pending.Body.Bytes(), &retry) != nil || !q.ReviewAs(retry.ID, "", "oidc:other", true) {
		t.Fatal("approval failed")
	}
	if opRequest(h, "admin", "PUT", "fleet", strings.ReplaceAll(policy, "local", "remote"), retry.ID).Code != 403 {
		t.Fatal("changed model accepted")
	}
	if opRequest(h, "admin", "PUT", "fleet", policy, retry.ID).Code != 200 {
		t.Fatal("policy update failed")
	}
}
