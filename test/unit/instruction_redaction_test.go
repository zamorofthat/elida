package unit

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"elida/internal/control"
	"elida/internal/instruction"
	"elida/internal/instructionstore"
	"elida/internal/redaction"
)

func TestInstructionScanRedaction(t *testing.T) {
	// The file redactor requires the label, but the scanner returns just its value.
	const marker = "fixtureCanary"
	const content = "note: " + marker
	scanner, err := instruction.NewScanner([]instruction.Rule{
		{Name: instruction.RulePipeToShell, Patterns: []string{marker}, Severity: "critical", Action: "block"},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name                   string
		enabled                bool
		wantContent, wantMatch string
	}{
		{"enabled", true, "[masked]", ""},
		{"disabled", false, content, marker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			red, err := redaction.NewFromConfig(redaction.Config{
				Enabled:        tc.enabled,
				CustomPatterns: []redaction.PatternConfig{{Name: "note", Pattern: content, Replacement: "[masked]"}},
			})
			if err != nil {
				t.Fatal(err)
			}

			store := newInstructionTestStore(t)
			t.Cleanup(func() { _ = store.Close() })
			reg := instruction.NewRegistry(scanner, instructionstore.NewSQLiteAdapter(store), 4)
			reg.SetRedactor(red)
			file := &instruction.InstructionFile{
				Hash: "current", Content: content, Type: instruction.FileTypeClaudeMD, Confidence: instruction.ConfidenceHigh,
			}
			result := reg.Check("agent", file)
			reg.Stop()
			if !result.ShouldBlock || len(result.Violations) != 1 || result.Violations[0].MatchedText != marker {
				t.Fatal("persistence changed the live scan result")
			}
			got, err := store.GetInstructionFile(file.Hash)
			if err != nil || got == nil {
				t.Fatalf("missing stored record: %v", err)
			}
			check := func(record instruction.Record) {
				t.Helper()
				if record.Hash == "legacy" && record.Diff != tc.wantContent {
					t.Error("unexpected diff in legacy response")
				}
				if record.Content != tc.wantContent || len(record.ScanResults) != 1 {
					t.Errorf("unexpected content or scan count for %s", record.Hash)
					return
				}
				v := record.ScanResults[0]
				if v.RuleName != instruction.RulePipeToShell || v.Action != "block" || v.Severity != "critical" || v.MatchedText != tc.wantMatch {
					t.Errorf("unexpected scan evidence for %s", record.Hash)
				}
			}
			check(*got)

			// Exercise an older row written before the current redaction policy.
			now := time.Now()
			legacy := instruction.Record{
				Hash: "legacy", Content: content, Diff: content, ScanResults: result.Violations,
				FirstSeen: now, LastSeen: now, SessionCount: 1,
			}
			if err = store.SaveInstructionFile(legacy); err != nil {
				t.Fatal(err)
			}
			h, _ := newProvenanceControl(t, store, control.WithRedactor(red))
			for _, path := range []string{"/control/instructions", "/control/instructions/legacy", "/control/instructions/current"} {
				status, body := getBody(h, http.MethodGet, path)
				if status != http.StatusOK {
					t.Fatalf("%s returned %d", path, status)
				}
				if tc.enabled && strings.Contains(string(body), marker) {
					t.Errorf("%s exposed the marker", path)
				}
				if path == "/control/instructions" {
					var list struct{ Files []instruction.Record }
					if err = json.Unmarshal(body, &list); err != nil {
						t.Fatal(err)
					}
					if len(list.Files) != 2 {
						t.Fatalf("got %d files, want 2", len(list.Files))
					}
					for _, row := range list.Files {
						check(row)
					}
				} else {
					var row instruction.Record
					if err = json.Unmarshal(body, &row); err != nil {
						t.Fatal(err)
					}
					check(row)
				}
			}
			saved, err := store.GetInstructionFile(legacy.Hash)
			if err != nil || saved == nil || saved.Content != content || saved.Diff != content || len(saved.ScanResults) != 1 || saved.ScanResults[0].MatchedText != marker {
				t.Fatal("serving history rewrote the legacy row")
			}
		})
	}
}

func TestInstructionScanRedactionHiddenEvidence(t *testing.T) {
	hidden := &instruction.HiddenContent{Total: 1, Lines: []int{2}}
	row := instruction.Record{ScanResults: []instruction.Violation{
		{RuleName: instruction.RuleHiddenContent, Hidden: hidden},
		{RuleName: "custom", MatchedText: "snippet"},
	}}
	row.Redact(&redaction.NoopRedactor{})
	if row.ScanResults[1].MatchedText != "snippet" {
		t.Fatal("no-op redaction removed evidence")
	}
	row.Redact(redaction.NewPatternRedactor())
	if row.ScanResults[0].Hidden != hidden || row.ScanResults[1].MatchedText != "" {
		t.Fatal("expected hidden metadata and no excerpt")
	}
}
