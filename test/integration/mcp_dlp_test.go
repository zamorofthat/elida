//go:build darwin || linux

package integration

import (
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"

	"elida/internal/session"
)

// A committed grant restricts sibling inference even if the reader never
// receives the authorization reply or cannot deliver the result.
func TestMCPCatalogDLP(t *testing.T) {
	exe, pin := catalogPeer(t)
	for _, tc := range []struct {
		name    string
		read    mcpCase
		allowed []string
		denied  bool
	}{
		{"lost_authorization", mcpCase{"lost_allow", "authorization_unknown", 0}, []string{"fallback"}, true},
		{"delivery_withheld", mcpCase{"late", "withheld", 1}, []string{"fallback"}, true},
		{"review_refused", mcpCase{"review_denied", "denied", 0}, []string{"fallback"}, false},
		{"permitted_destination", mcpCase{"lost_allow", "authorization_unknown", 0}, []string{"primary"}, false},
		{"unenrolled", mcpCase{"lost_allow", "authorization_unknown", 0}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openMCPSite(t, exe, pin, tc.read.ID, tc.allowed...)
			s.proxy.SetStorage(s.history)
			s.bind(t, "sibling", "root")
			cfg := s.cfg
			cfg.Node = s.nodes["sibling"]
			// Only the original reader goes through the lost-reply fixture.
			cfg.Socket = s.agentFixture.cfg.AgentControls.Socket
			siblingRunner := s.open(t, cfg)
			op := s.run(t, tc.read.ID)

			const marker = "synthetic-sibling-prompt"
			body := strings.Replace(s.body("sibling", ""), "review", marker, 1)
			if !strings.Contains(body, marker) {
				t.Fatal("missing sibling prompt marker")
			}
			turn, err := siblingRunner.Reserve(t.Context(), s.path, []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			s.reply.Store("plain")
			primary, backup := s.primary.Load(), s.fallback.Load()
			w := s.request(t, "sibling", "dev", body, turn.TurnID)
			status, calls := http.StatusOK, int64(1)
			if tc.denied {
				status, calls = http.StatusForbidden, 0
			}
			s.checkEvidence(t, tc.read, op)
			if w.Code != status || s.primary.Load()-primary != calls || s.fallback.Load() != backup {
				t.Fatalf("sibling status %d, primary %d, backup %d", w.Code, s.primary.Load()-primary, s.fallback.Load()-backup)
			}
			sibling := s.current(t, "sibling")
			events, err := s.history.GetSessionEvents(sibling.ID)
			if err != nil {
				t.Fatal(err)
			}
			const reason = "sensitive_destination_denied"
			denials := 0
			for _, event := range events {
				if strings.Contains(string(event.Data), marker) {
					t.Fatal("prompt in audit evidence")
				}
				if event.Type == "out_of_terms_call" {
					var data session.LiveEvent
					if json.Unmarshal(event.Data, &data) != nil || data.Finding != reason || data.Action != "deny" {
						t.Fatal("wrong denial reason")
					}
					denials++
				}
			}
			finding := sibling.Snapshot().LastTermsFinding
			if tc.denied {
				if denials != 1 || finding == nil || finding.Reason != reason || finding.Action != "deny" || !strings.Contains(w.Body.String(), reason) {
					t.Fatal("missing sibling denial evidence", denials)
				}
			} else if denials != 0 || finding != nil {
				t.Fatal("unexpected sibling denial", denials)
			}
		})
	}
}
