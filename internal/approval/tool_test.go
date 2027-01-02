package approval

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strconv"
	"strings"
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
	if q.ReviewAs(id, "other", "oidc:bob", true) || q.ReviewAs(id, "issuer", "oidc:alice", true) || q.ReviewAs(id, "", "oidc:bob", true) {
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
		if !q.ReviewAs(item.ID, "", "oidc:reviewer", true) || q.ConsumeTool(item.ID, item.binding) {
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

func TestReviewAuditCorrelation(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	q := New(Config{Enabled: true})
	r := httptest.NewRequest("POST", "/chat", nil)
	if q.Require(httptest.NewRecorder(), r, Request{Action: "inference", Subject: "client:dev"}, nil, "") || len(q.List()) != 1 {
		t.Fatal("expected one pending inference review")
	}
	ordinary := q.List()[0].ID
	tool, err := q.OpenTool(ToolReview{Issuer: "issuer", Subject: "alice", Runner: "local", Client: "dev", OperationID: "op-1"}, [32]byte{}, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ id, decision, field, want string }{
		{ordinary, "approved", "approval_id", ordinary},
		{tool, "denied", "operation_id", "op-1"},
	} {
		logs.Reset()
		if !q.ReviewAs(tc.id, "issuer", "oidc:bob", tc.decision == "approved") {
			t.Fatal("review failed")
		}
		var entry map[string]any
		if err := json.Unmarshal(logs.Bytes(), &entry); err != nil {
			t.Fatal(err)
		}
		if entry[tc.field] != tc.want || entry["decision"] != tc.decision || entry["reviewer"] != "oidc:bob" {
			t.Errorf("missing %s or reviewer decision", tc.field)
		}
		if strings.Contains(logs.String(), tool) {
			t.Fatal("private tool approval handle reached the log")
		}
	}
}

func TestToolReviewAuditID(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	q := New(Config{Enabled: true})
	review := ToolReview{Issuer: "issuer", Subject: "alice", Runner: "local", Client: "dev", OperationID: "op-1"}
	var previous string
	for _, decision := range []string{"denied", "approved"} {
		id, err := q.OpenTool(review, [32]byte{}, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(q.List()[0])
		if err != nil {
			t.Fatal(err)
		}
		var record struct {
			AuditID string `json:"audit_id"`
		}
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatal(err)
		}
		if record.AuditID == "" || record.AuditID == previous || record.AuditID == id {
			t.Fatal("expected a distinct public reference for each review")
		}
		previous = record.AuditID
		logs.Reset()
		if q.ReviewAs(record.AuditID, "issuer", "oidc:bob", true) || !q.ReviewAs(id, "issuer", "oidc:bob", decision == "approved") {
			t.Fatal("only the actual handle can decide a review")
		}
		var entry map[string]any
		if err := json.Unmarshal(logs.Bytes(), &entry); err != nil {
			t.Fatal(err)
		}
		if entry["approval_id"] != record.AuditID || entry["operation_id"] != review.OperationID || entry["decision"] != decision || entry["action"] != ToolAction || strings.Contains(logs.String(), id) {
			t.Fatal("review must log only the public reference and operation alongside its decision")
		}
		if q.ConsumeTool(record.AuditID, [32]byte{}) {
			t.Fatal("audit reference consumed an approval")
		}
		q.CancelTool(id, [32]byte{})
	}
}
