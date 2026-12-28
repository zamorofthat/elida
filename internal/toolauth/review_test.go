package toolauth

import (
	"crypto/rand"
	"testing"
	"time"

	"elida/internal/approval"
	"elida/internal/session"
)

func TestToolReviewBinding(t *testing.T) {
	op := NewDraft("ar_"+rand.Text(), session.NodeID(rand.Text()), rand.Text(), "call-a")
	if !op.Valid() {
		t.Fatal("valid draft rejected")
	}
	for _, change := range []func(*Operation){
		func(o *Operation) { o.Arguments.ID = "dependency-01" },
		func(o *Operation) { o.Arguments.Template = "other" },
		func(o *Operation) { o.Arguments.Target = "remote" },
		func(o *Operation) { o.Target = "catalog" },
		func(o *Operation) { o.Tool = "catalog.read" },
		func(o *Operation) { o.Schema++ },
		func(o *Operation) { o.Version++ },
	} {
		bad := op
		change(&bad)
		if bad.Valid() {
			t.Fatal("altered draft accepted")
		}
	}
}

func TestToolReviewCrossClient(t *testing.T) {
	s := Service{Queue: approval.New(approval.Config{Enabled: true}), ReviewAll: true}
	f := session.ToolFacts{Initiator: session.AgentInitiator{Issuer: "issuer", Subject: "alice", Runner: "local", Client: "dev"}, Profile: "reader", ExpiresAt: time.Now().Add(time.Minute)}
	op := NewRead("ar_"+rand.Text(), session.NodeID(rand.Text()), rand.Text(), "call")
	gate, err := s.review(t.Context(), f, op, "")
	if err != nil {
		t.Fatal(err)
	}
	id, err := gate.Open()
	if err != nil || !s.Queue.ReviewAs(id, "issuer", "oidc:bob", true) {
		t.Fatal("approval", err)
	}
	for _, change := range []func(*session.ToolFacts){
		func(v *session.ToolFacts) { v.Initiator.Client = "other" },
		func(v *session.ToolFacts) { v.Initiator.Runner = "another" },
		func(v *session.ToolFacts) { v.Initiator.Subject = "another" },
		func(v *session.ToolFacts) { v.Chain[1].Resumes++ },
		func(v *session.ToolFacts) { v.Chain[1].AgreementHash = "changed" },
		func(v *session.ToolFacts) { v.Chain[0].Incarnation = "new" },
		func(v *session.ToolFacts) { v.SchemaDigest = "different" },
		func(v *session.ToolFacts) { v.Backend = "fallback" },
		func(v *session.ToolFacts) { v.Revision++ },
	} {
		other := f
		change(&other)
		retry, retryErr := s.review(t.Context(), other, op, id)
		if retryErr != nil || retry.Approved(true) {
			t.Fatal("changed context authorized", retryErr)
		}
	}
	retry, err := s.review(t.Context(), f, op, id)
	if err != nil || !retry.Approved(true) || retry.Approved(true) {
		t.Fatal("valid approval lost or replayed")
	}
}
