package approval

import (
	"crypto/sha256"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestToolReviewBinding(t *testing.T) {
	cfg := Config{Enabled: true, Actions: []string{"tool.execute"}}
	if err := cfg.Validate(); err != nil {
		t.Error(err)
	}
	q := New(cfg)
	now := time.Now()
	q.now = func() time.Time { return now }
	review := ToolReview{Issuer: "issuer", Subject: "alice", Runner: "local", Client: "dev", Tool: "draft.create", Target: "local-drafts", Resource: "dependency-review-v1", Profile: "writer", OperationID: "op"}
	binding := sha256.Sum256([]byte("immutable operation"))
	end := now.Add(time.Minute)
	id, err := q.OpenTool(review, binding, end)
	if err != nil || id == "" || !q.List()[0].Expires.Equal(end) {
		t.Fatal("review", err)
	}
	if q.Review(id, "oidc:bob", true) || q.ReviewAs(id, "issuer", "oidc:alice", true) || q.ReviewAs(id, "", "oidc:bob", true) {
		t.Fatal("unverified or self approval")
	}
	if !q.ReviewAs(id, "issuer", "oidc:bob", true) || q.ReviewAs(id, "issuer", "oidc:charlie", false) {
		t.Fatal("expected exactly one reviewer")
	}
	if q.ConsumeTool(id, sha256.Sum256([]byte("other operation"))) {
		t.Fatal("mismatched binding")
	}
	r := httptest.NewRequest("POST", "/control/settings", nil)
	r.Header.Set(Header, id)
	if q.Require(httptest.NewRecorder(), r, Request{Subject: "oidc:alice", Action: "settings.write"}, nil, "") {
		t.Fatal("tool approval accepted by settings")
	}
	if !q.ConsumeTool(id, binding) || q.ConsumeTool(id, binding) {
		t.Fatal("one use")
	}
	for i := range 1024 {
		review.OperationID = strconv.Itoa(i)
		var next string
		next, err = q.OpenTool(review, binding, now.Add(time.Hour))
		if err != nil {
			t.Fatal(i, err)
		}
		if i == 0 {
			id = next
		}
	}
	if _, err = q.OpenTool(review, binding, end); err != ErrFull {
		t.Fatal("queue capacity", err)
	}
	if !q.ReviewAs(id, "issuer", "oidc:bob", true) || !q.ConsumeTool(id, binding) {
		t.Fatal("capacity lost existing approval")
	}
	now = now.Add(5 * time.Minute)
	if len(q.List()) != 0 {
		t.Fatal("default TTL")
	}
}

func TestToolReviewExpiryAndActionSeparation(t *testing.T) {
	q := New(Config{Enabled: true})
	now := time.Now()
	q.now = func() time.Time { return now }
	for _, action := range []string{"inference", "settings.write"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/path", nil)
		req := Request{Action: action, Subject: "user"}
		if q.Require(w, r, req, nil, "") {
			t.Fatal("expected pending review")
		}
		item := q.List()[0]
		if !q.Review(item.ID, "oidc:reviewer", true) || q.ConsumeTool(item.ID, item.binding) {
			t.Fatal("wrong action")
		}
		r.Header.Set(Header, item.ID)
		if !q.Require(w, r, req, nil, "") {
			t.Fatal("unrelated review consumed")
		}
	}
	binding := sha256.Sum256([]byte("bound"))
	id, err := q.OpenTool(ToolReview{Issuer: "issuer", Subject: "alice", Client: "dev", Runner: "local", OperationID: "op"}, binding, now.Add(time.Second))
	if err != nil || !q.ReviewAs(id, "issuer", "oidc:bob", true) {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if q.ConsumeTool(id, binding) {
		t.Fatal("expired approval")
	}
}
