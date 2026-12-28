package translate

import (
	"strings"
	"testing"
)

func TestDraftCall(t *testing.T) {
	const raw = `{"type":"message","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","name":"draft_create","id":"call_1","input":{"template":"dependency-review-v1","target":"local-drafts"}}]}`
	c := ProposedCall([]byte(raw), true, false)
	if c.ID != "call_1" || c.Name != "draft_create" {
		t.Fatal(c)
	}
	for _, bad := range []string{strings.Replace(raw, "local-drafts", "remote", 1), strings.Replace(raw, "draft_create", "catalog_read", 1), strings.Replace(raw, `"target"`, `"other":null,"target"`, 1)} {
		if ProposedCall([]byte(bad), true, false).ID != "" {
			t.Fatal("invalid draft")
		}
	}
}
