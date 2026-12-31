package cli

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/session"
	"elida/internal/storage"
)

func TestA2AAuditCLI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "private history #1.db")
	db, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	root := session.NodeID(rand.Text())
	job := session.AgentJobPrefix + rand.Text()
	event := session.AgentEvent{JobID: job, RootID: root, NodeID: root, At: time.Now().UTC(), Sequence: 1, Kind: "registered", A2AAgent: "private-agent", A2APolicySHA256: strings.Repeat("a", 64), A2ABudget: session.A2ABudget{Limit: 16}}
	result := event
	result.Kind = "read_authorized"
	result.Sequence = 3
	result.OperationID = job + "." + rand.Text()
	result.Reason = "catalog.read"
	result.A2ABudget.Used = 1
	corrupt := event
	corrupt.JobID = session.AgentJobPrefix + rand.Text()
	corrupt.Reason = "private-output"
	if err = db.AppendAgentEvents([]session.AgentEvent{event, result, corrupt}); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(dir, "old.db")
	if err = os.WriteFile(legacy, nil, 0600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing.db")
	for _, tc := range []struct {
		path, id string
		ok       bool
	}{
		{path, job, true}, {path, corrupt.JobID, false}, {path, "private-job", false}, {path, session.AgentJobPrefix + rand.Text(), false},
		{missing, job, false}, {legacy, job, false}, {dir, job, false}, {path + "?mode=rwc", job, false},
	} {
		var out, diag bytes.Buffer
		handled, code := Main([]string{"a2a", "audit", tc.path, tc.id}, "test", &out, &diag)
		if !handled || (code == 0) != tc.ok {
			t.Fatalf("handled %v, exit %d, success expected %v", handled, code, tc.ok)
		}
		for _, private := range []string{job, corrupt.JobID, string(root), result.OperationID, "private", dir} {
			if strings.Contains(out.String()+diag.String(), private) {
				t.Fatal("private data in CLI output")
			}
		}
		if !tc.ok {
			if out.Len() != 0 || diag.Len() == 0 {
				t.Fatal("partial export or silent failure")
			}
			continue
		}
		var audit storage.A2AAudit
		if err = json.Unmarshal(out.Bytes(), &audit); err != nil || diag.Len() != 0 || audit.MissingSequences != 1 || len(audit.Events) != 2 {
			t.Fatal("missing evidence gap", err)
		}
		last := audit.Events[1]
		if last.Kind != "read_authorized" || last.Link != *event.A2ALink() || last.OperationRef != session.A2AOperationRef(result.OperationID) {
			t.Fatal("wrong run or operation")
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("changed history file", err)
	}
	if data, readErr := os.ReadFile(legacy); readErr != nil || len(data) != 0 {
		t.Fatal("initialized legacy database")
	}
	if _, statErr := os.Stat(missing); !os.IsNotExist(statErr) {
		t.Fatal("created missing database")
	}
}
