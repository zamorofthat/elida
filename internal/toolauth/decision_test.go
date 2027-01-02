package toolauth

import (
	"crypto/rand"
	"testing"

	"elida/internal/session"
)

func TestToolTurnSubset(t *testing.T) {
	job := "ar_" + rand.Text()
	op := NewRead(job, session.NodeID(rand.Text()), rand.Text(), "call1")
	if !op.Valid() {
		t.Fatal("valid operation")
	}
	for _, edit := range []func(*Operation){
		func(v *Operation) { v.Arguments.ID = "dependency-02" },
		func(v *Operation) { v.Schema = 2 },
		func(v *Operation) { v.Version = 2 },
		func(v *Operation) { v.Target = "local-drafts" },
		func(v *Operation) { v.Tool = "draft.create" },
		func(v *Operation) { v.OperationID = "other" },
		func(v *Operation) { v.CallID = "" },
	} {
		bad := op
		edit(&bad)
		if bad.Valid() {
			t.Error("accepted altered operation")
		}
	}
}
