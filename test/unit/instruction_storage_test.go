package unit

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"elida/internal/instruction"
	"elida/internal/instructionstore"
	"elida/internal/storage"
)

func newInstructionTestStore(t *testing.T) *storage.SQLiteStore {
	t.Helper()
	f, err := os.CreateTemp("", "elida-test-*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	t.Cleanup(func() { os.Remove(f.Name()) })

	store, err := storage.NewSQLiteStore(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return store
}

type failedInstructionRead struct {
	instruction.Store
}

func (failedInstructionRead) GetInstructionFile(string) (*instruction.Record, error) {
	return nil, errors.New("read /private/AGENTS.md: synthetic-secret")
}

func TestInstructionLookupFailurePreservesHistory(t *testing.T) {
	store := newInstructionTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	before := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	original := instruction.Record{
		Hash: "existing", FileType: "claude_md", Confidence: "high", Content: "[redacted]",
		SourcePath: "/first/CLAUDE.md", ScanStatus: "clean", FirstSeen: before, LastSeen: before, SessionCount: 7,
	}
	if err := store.SaveInstructionFile(original); err != nil {
		t.Fatal(err)
	}
	logs := captureSlog(t)
	reg := instruction.NewRegistry(nil, failedInstructionRead{instructionstore.NewSQLiteAdapter(store)}, 2)
	reg.Check("later", &instruction.InstructionFile{
		Hash: original.Hash, Type: instruction.FileTypeClaudeMD, Confidence: instruction.ConfidenceHigh,
		SourcePath: "/second/CLAUDE.md", Content: "synthetic file",
	})
	reg.Stop()
	out := logs.String()
	if !strings.Contains(out, "operation=lookup_file") || !strings.Contains(out, "error_type=") {
		t.Fatal("missing storage lookup diagnostics")
	}
	if strings.Contains(out, "/private/AGENTS.md") || strings.Contains(out, "synthetic-secret") {
		t.Fatal("storage diagnostics included private error text")
	}
	if st := reg.Stats(); st.StorageErrors != 1 || st.DroppedJobs != 0 {
		t.Fatalf("want one failed lookup: %+v", st)
	}
	got, err := store.GetInstructionFile(original.Hash)
	if err != nil || got == nil {
		t.Fatalf("read original row: got %v, error %v", got, err)
	}
	if got.SessionCount != original.SessionCount || !got.FirstSeen.Equal(original.FirstSeen) || got.SourcePath != original.SourcePath || got.Content != original.Content {
		t.Fatalf("failed lookup replaced stored evidence: count=%d path=%q first_seen=%v", got.SessionCount, got.SourcePath, got.FirstSeen)
	}
}

func TestSaveAndGetInstructionFile(t *testing.T) {
	store := newInstructionTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	record := instruction.Record{
		Hash:         "abc123",
		FileType:     "claude_md",
		Confidence:   "high",
		SourcePath:   "/project/CLAUDE.md",
		Content:      "# Rules\nBe good.",
		ScanStatus:   "clean",
		ScanResults:  nil,
		FirstSeen:    now,
		LastSeen:     now,
		SessionCount: 1,
	}

	if err := store.SaveInstructionFile(record); err != nil {
		t.Fatal(err)
	}

	got, err := store.GetInstructionFile("abc123")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("expected record, got nil")
		return
	}
	if got.FileType != "claude_md" {
		t.Errorf("file_type = %q, want %q", got.FileType, "claude_md")
	}
	if got.Content != "# Rules\nBe good." {
		t.Errorf("content mismatch")
	}
	if got.SessionCount != 1 {
		t.Errorf("session_count = %d, want 1", got.SessionCount)
	}
}

func TestIncrementSessionCount(t *testing.T) {
	store := newInstructionTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	record := instruction.Record{
		Hash: "abc123", FileType: "claude_md", Confidence: "high",
		Content: "content", ScanStatus: "clean",
		FirstSeen: now, LastSeen: now, SessionCount: 1,
	}
	if err := store.SaveInstructionFile(record); err != nil {
		t.Fatal(err)
	}

	if err := store.IncrementInstructionFileSessionCount("abc123", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	got, _ := store.GetInstructionFile("abc123")
	if got.SessionCount != 2 {
		t.Errorf("session_count = %d, want 2", got.SessionCount)
	}
}

func TestSaveInstructionEvent(t *testing.T) {
	store := newInstructionTestStore(t)

	err := store.SaveInstructionEvent(storage.InstructionEvent{
		Timestamp: time.Now(),
		EventType: "instruction_integrity",
		SessionID: "session-1",
		Severity:  "info",
		Data: map[string]interface{}{
			"hash":        "abc123",
			"file_type":   "claude_md",
			"change_type": "first_seen",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestIncrementNonexistentHash(t *testing.T) {
	store := newInstructionTestStore(t)
	// Should not error — just affects 0 rows
	err := store.IncrementInstructionFileSessionCount("nonexistent", time.Now())
	if err != nil {
		t.Fatal(err)
	}
}

func TestGetInstructionFileNotFound(t *testing.T) {
	store := newInstructionTestStore(t)
	got, err := store.GetInstructionFile("nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Error("expected nil for nonexistent hash")
	}
}

func TestListInstructionFilesFilterByScanStatus(t *testing.T) {
	store := newInstructionTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	if err := store.SaveInstructionFile(instruction.Record{
		Hash: "clean1", FileType: "claude_md", Confidence: "high",
		Content: "clean", ScanStatus: "clean",
		FirstSeen: now, LastSeen: now, SessionCount: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveInstructionFile(instruction.Record{
		Hash: "flagged1", FileType: "claude_md", Confidence: "high",
		Content: "flagged", ScanStatus: "flagged",
		FirstSeen: now, LastSeen: now, SessionCount: 1,
	}); err != nil {
		t.Fatal(err)
	}

	records, err := store.ListInstructionFiles("", "flagged")
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Errorf("expected 1 flagged record, got %d", len(records))
	}
	if records[0].ScanStatus != "flagged" {
		t.Errorf("expected flagged status, got %q", records[0].ScanStatus)
	}
}

func TestListInstructionFiles(t *testing.T) {
	store := newInstructionTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	for i, ft := range []string{"claude_md", "cursorrules", "agents_md"} {
		if err := store.SaveInstructionFile(instruction.Record{
			Hash: ft + "_hash", FileType: ft, Confidence: "high",
			Content: "content " + ft, ScanStatus: "clean",
			FirstSeen: now.Add(time.Duration(i) * time.Minute), LastSeen: now, SessionCount: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}

	records, err := store.ListInstructionFiles("", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 3 {
		t.Errorf("count = %d, want 3", len(records))
	}

	// Filter by type
	records, err = store.ListInstructionFiles("claude_md", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Errorf("filtered count = %d, want 1", len(records))
	}
}
