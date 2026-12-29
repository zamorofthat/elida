package storage

import (
	"database/sql"
	"math"
	"path/filepath"
	"strconv"
	"testing"

	"elida/internal/mcpcatalog"
	"elida/internal/session"
)

func TestMCPHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(agentEventSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO agent_events(job_id,sequence,node_id,root_id,parent_id,profile,kind,reason,revision,occurred_at) VALUES ('old',1,'node','node','','reader','read_succeeded','catalog.read',1,CURRENT_TIMESTAMP)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		store, err := NewSQLiteStore(path)
		if err != nil {
			t.Fatal(err)
		}
		var server, revision string
		var withheld bool
		err = store.db.QueryRow("SELECT mcp_server,mcp_revision,delivery_withheld FROM agent_events WHERE job_id='old'").Scan(&server, &revision, &withheld)
		if err != nil || server != "" || revision != "" || withheld {
			_ = store.Close()
			t.Fatal("migration changed local history", err)
		}
		if i == 0 {
			ev := session.AgentEvent{JobID: "new", Sequence: 1, NodeID: "node", RootID: "node", Kind: "read_succeeded", Reason: "catalog.read",
				OperationID: "op", MCPServer: mcpcatalog.ServerID, MCPRevision: math.MaxUint64, DeliveryWithheld: true}
			if err = store.AppendAgentEvents([]session.AgentEvent{ev}); err != nil {
				_ = store.Close()
				t.Fatal(err)
			}
		}
		err = store.db.QueryRow("SELECT mcp_server,mcp_revision,delivery_withheld FROM agent_events WHERE job_id='new' AND operation_id='op'").Scan(&server, &revision, &withheld)
		if closeErr := store.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil {
			t.Fatal(err)
		}
		if server != mcpcatalog.ServerID || revision != strconv.FormatUint(math.MaxUint64, 10) || !withheld {
			t.Fatal("lost MCP route or delivery flag across restart")
		}
	}
}
