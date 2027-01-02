package control

import (
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"elida/internal/approval"
	"elida/internal/session"
)

func TestToolReviewSeparation(t *testing.T) {
	store := session.NewMemoryStore()
	m := session.NewManager(store, time.Minute)
	cfg := approval.Config{Enabled: true, Actions: []string{"tool.execute"}}
	queue := approval.New(cfg)
	runs, err := m.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	h := New(store, m, WithOIDC(fakeLogin{}), WithApprovals(cfg, queue), WithAgentRuns(runs, "issuer", nil))
	defer h.StopStreams()
	for _, who := range []string{"person-approver", "person-operator"} {
		id, openErr := queue.OpenTool(approval.ToolReview{Issuer: "issuer", Subject: who, Runner: "local", Client: "dev", Profile: "writer", Tool: "draft.create", Resource: "dependency-review-v1", Target: "local-drafts", OperationID: "op"}, sha256.Sum256([]byte("private")), time.Now().Add(time.Minute))
		if openErr != nil {
			t.Fatal(openErr)
		}
		path := "approvals/" + id + "/approve"
		for _, role := range []string{"admin", "operator", "viewer"} {
			if opRequest(h, role, "POST", path, "", "").Code != 403 {
				t.Fatal("role", role)
			}
		}
		w := opRequest(h, "approver", "GET", "approvals", "", "")
		for _, label := range []string{`"runner":"local"`, `"subject":"oidc:` + who + `"`, "draft.create", "dependency-review-v1", "local-drafts"} {
			if w.Code != 200 || !strings.Contains(w.Body.String(), label) || strings.Contains(w.Body.String(), "private") {
				t.Fatal("review metadata", label)
			}
		}
		if (opRequest(h, "approver", "POST", path, "", "").Code == 200) != (who != "person-approver") {
			t.Fatal("initiator check", who)
		}
	}
}
