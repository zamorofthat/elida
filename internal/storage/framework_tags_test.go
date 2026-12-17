package storage

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestHistoryKeepsFrameworkTags(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	tags := []string{"owasp-llm-2026:LLM01", "mitre-atlas:AML.T0051"}
	if err = store.SaveSession(SessionRecord{ID: "s1", State: "timeout", StartTime: now.Add(-time.Minute), EndTime: now,
		Backend: "b", ClientAddr: "c", Violations: []Violation{{RuleName: "r", Severity: "warning", FrameworkRef: "OWASP-LLM01", Frameworks: tags}}}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSession("s1")
	if err != nil || got == nil || len(got.Violations) != 1 {
		t.Fatalf("GetSession: %+v %v", got, err)
	}
	if !slices.Equal(got.Violations[0].Frameworks, tags) || got.Violations[0].FrameworkRef != "OWASP-LLM01" {
		t.Fatalf("violation = %+v", got.Violations[0])
	}
}

// A violation saved without tags is stored without a frameworks key, the
// shape every row written before tags existed has, and reads back with its
// framework_ref.
func TestHistoryRowWithoutFrameworksStillLoads(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	if err = store.SaveSession(SessionRecord{ID: "old", State: "timeout", StartTime: now.Add(-time.Minute), EndTime: now,
		Backend: "b", ClientAddr: "c", Violations: []Violation{{RuleName: "r", FrameworkRef: "OWASP-LLM01"}}}); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err = store.db.QueryRow(`SELECT violations FROM sessions WHERE id = 'old'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, `"frameworks"`) {
		t.Fatalf("stored violations = %s; an untagged violation must not write a frameworks key", raw)
	}
	got, err := store.GetSession("old")
	if err != nil || got == nil || got.Violations[0].FrameworkRef != "OWASP-LLM01" || got.Violations[0].Frameworks != nil {
		t.Fatalf("GetSession = %+v %v", got, err)
	}
}
