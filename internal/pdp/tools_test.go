package pdp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestToolPolicyPrecedence(t *testing.T) {
	for _, reply := range []string{
		`{"decision":"allow","revision":"r1"}`,
		`{"decision":"require_approval","revision":"r1"}`,
		`{"decision":"deny","revision":"r1"}`,
		`true`,
		`"allow"`,
		`{"decision":"allow"}`,
		`{"decision":"allow","revision":""}`,
		`{"decision":"deny","decision":"allow","revision":"r1"}`,
		`{"decision":"allow","revision":"` + strings.Repeat("a", 129) + `"}`,
		`{"decision":"allow","revision":"r1","extra":1}`,
		"timeout",
	} {
		t.Run(reply, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Input map[string]any `json:"input"`
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Input) != 9 || req.Input["action"] != "tool.execute" || req.Input["client"] != "dev" || req.Input["local_revision"] != float64(3) || req.Input["version"] != float64(1) {
					t.Error("metadata", req.Input)
				}
				if reply == "timeout" {
					<-r.Context().Done()
					return
				}
				_, _ = io.WriteString(w, `{"result":`+reply+`}`)
			}))
			defer server.Close()
			c, err := New(Config{Enabled: true, Endpoint: server.URL, Timeout: 200 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			res, err := c.DecideTool(t.Context(), ToolInput{Client: "dev", Profile: "reader", Depth: 1, Tool: "catalog.read", Schema: 1, Destination: "catalog", LocalRevision: 3})
			switch reply {
			case `{"decision":"allow","revision":"r1"}`,
				`{"decision":"require_approval","revision":"r1"}`,
				`{"decision":"deny","revision":"r1"}`:
				if err != nil || res.Revision != "r1" || !strings.Contains(reply, `"decision":"`+string(res.Decision)+`"`) {
					t.Fatal(res, err)
				}
			default:
				if err == nil || res.Decision != Deny {
					t.Fatal("expected denial", res, err)
				}
			}
		})
	}
}
