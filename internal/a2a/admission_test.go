package a2a

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func reviewed(endpoint, body string) string {
	return fmt.Sprintf(`{"agent_id":"catalog-agent","endpoint":%q,"enabled":true,"expires_at":%q,
 "inventory":{"protocol_version":"1.0","binding":"JSONRPC","card_sha256":"%x",
 "skill_ids":["catalog.read"],"streaming":true,"push_notifications":false,"extended_agent_card":true}}`,
		endpoint, time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano), sha256.Sum256([]byte(body)))
}

func TestCheckAgentCard(t *testing.T) {
	var hits, other atomic.Int32
	var drift atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.RequestURI != "/.well-known/agent-card.json" {
			other.Add(1)
			return
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		b := strings.ReplaceAll(card, "ENDPOINT", "https://"+r.Host+"/catalog")
		if drift.Load() {
			b = strings.Replace(b, "private description", "updated description", 1)
		}
		_, _ = io.WriteString(w, b)
	}))
	defer server.Close()
	endpoint := server.URL + "/catalog"
	b := strings.ReplaceAll(card, "ENDPOINT", endpoint)
	policy := reviewed(endpoint, b)
	fetch := func(ctx context.Context, binding, url string) (Inventory, error) {
		return discover(ctx, server.Client().Transport, binding, url)
	}
	match, err := check(t.Context(), strings.NewReader(policy), fetch)
	if err != nil || match.AgentID != "catalog-agent" || match.CardSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(b))) || !match.ExpiresAt.After(time.Now()) {
		t.Fatalf("match %+v, err %v", match, err)
	}
	output, err := json.Marshal(match)
	if err != nil || strings.Contains(string(output), server.URL) || strings.Contains(string(output), "private") {
		t.Fatalf("unsafe output %s", output)
	}
	changedScope := map[string][2]string{
		"wrong path":       {endpoint, endpoint + "/different"},
		"missing skill":    {`"catalog.read"`, `"catalog.write"`},
		"additional skill": {`"catalog.read"`, `"catalog.read","catalog.list"`},
		"streaming":        {`"streaming":true`, `"streaming":false`},
		"push":             {`"push_notifications":false`, `"push_notifications":true`},
		"extended":         {`"extended_agent_card":true`, `"extended_agent_card":false`},
	}
	for name, pair := range changedScope {
		t.Run(name, func(t *testing.T) {
			modified := strings.Replace(policy, pair[0], pair[1], 1)
			if got, err := check(t.Context(), strings.NewReader(modified), fetch); err == nil || got != (Match{}) {
				t.Fatalf("accepted changed scope %+v", got)
			}
		})
	}
	drift.Store(true)
	if got, err := check(t.Context(), strings.NewReader(policy), fetch); err == nil || got != (Match{}) {
		t.Fatal("metadata drift passed the pin")
	}
	if int(hits.Load()) != len(changedScope)+2 || other.Load() != 0 {
		t.Fatalf("card hits %d, other %d", hits.Load(), other.Load())
	}
}

func TestCheckRejectsInvalidPolicyBeforeDiscovery(t *testing.T) {
	policy := reviewed("https://example.org", "fixture")
	var stamp struct {
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal([]byte(policy), &stamp); err != nil {
		t.Fatal(err)
	}
	for name, pair := range map[string][2]string{
		"invalid JSON":        {policy, "{"},
		"disabled":            {`"enabled":true`, `"enabled":false`},
		"expired":             {stamp.ExpiresAt, "2001-01-01T00:00:00Z"},
		"unknown":             {`"enabled"`, `"private":42,"enabled"`},
		"duplicate":           {`"enabled"`, `"enabled":false,"enabled"`},
		"nested unknown":      {`"binding"`, `"private":true,"binding"`},
		"invalid identity":    {"catalog-agent", "private agent"},
		"unsupported version": {`"1.0"`, `"0.3"`},
		"digest":              {fmt.Sprintf("%x", sha256.Sum256([]byte("fixture"))), "private"},
		"empty skills":        {`["catalog.read"]`, "[]"},
		"duplicate skill":     {`"catalog.read"`, `"catalog.read","catalog.read"`},
		"unsafe skill":        {"catalog.read", "private skill"},
		"oversized":           {policy, policy + strings.Repeat(" ", maxPolicyBytes)},
		"trailing value":      {policy, policy + "{}"},
	} {
		t.Run(name, func(t *testing.T) {
			modified := strings.Replace(policy, pair[0], pair[1], 1)
			if modified == policy {
				t.Fatal("unchanged policy")
			}
			fetch := func(context.Context, string, string) (Inventory, error) {
				t.Fatal("invalid policy contacted the agent")
				return Inventory{}, nil
			}
			got, err := check(t.Context(), strings.NewReader(modified), fetch)
			if err == nil || got != (Match{}) || strings.Contains(err.Error(), "private") {
				t.Fatalf("got %+v err %v", got, err)
			}
		})
	}
	if _, err := Check(t.Context(), strings.NewReader("{}")); err == nil {
		t.Fatal("accepted empty policy")
	}
}

func TestCheckRechecksAuthorityAfterFetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const endpoint = "https://example.org"
		body := strings.ReplaceAll(card, "ENDPOINT", endpoint)
		fetch := func(_ context.Context, binding, url string) (Inventory, error) {
			time.Sleep(time.Hour)
			return inspect([]byte(body), binding, url)
		}
		got, err := check(t.Context(), strings.NewReader(reviewed(endpoint, body)), fetch)
		if err == nil || got != (Match{}) {
			t.Fatal("pin expired during lookup")
		}
	})
}

func TestCheckDoesNotTrustUnverifiedResponse(t *testing.T) {
	const endpoint = "https://example.org"
	body := strings.ReplaceAll(card, "ENDPOINT", endpoint)
	for _, cause := range []string{"cancel", "error", "binding", "extra skill"} {
		t.Run(cause, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fetch := func(_ context.Context, binding, url string) (Inventory, error) {
				inv, err := inspect([]byte(body), binding, url)
				switch cause {
				case "cancel":
					cancel()
				case "error":
					err = errors.New("private")
				case "binding":
					inv.Binding = "HTTP+JSON"
				case "extra skill":
					inv.SkillIDs = append(inv.SkillIDs, "catalog.write")
				}
				return inv, err
			}
			got, err := check(ctx, strings.NewReader(reviewed(endpoint, body)), fetch)
			if err == nil || got != (Match{}) || strings.Contains(err.Error(), "private") {
				t.Fatalf("got %+v err %v", got, err)
			}
		})
	}
}

func TestCheckExactSkillSet(t *testing.T) {
	const endpoint = "https://example.org"
	body := strings.Replace(card, `"skills":[`, `"skills":[{"id":"catalog.list","name":"List","description":"List packages","tags":["list"]},`, 1)
	body = strings.ReplaceAll(body, "ENDPOINT", endpoint)
	reviewedPolicy := strings.Replace(reviewed(endpoint, body), `["catalog.read"]`, `["catalog.read","catalog.list"]`, 1)
	fetch := func(_ context.Context, binding, url string) (Inventory, error) {
		return inspect([]byte(body), binding, url)
	}
	if _, err := check(t.Context(), strings.NewReader(reviewedPolicy), fetch); err != nil {
		t.Fatalf("reordered scope was rejected: %v", err)
	}
}
