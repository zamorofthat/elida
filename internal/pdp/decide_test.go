package pdp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testClient(t *testing.T, cfg Config) *Client {
	t.Helper()
	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestDecideSendsOnlyMetadata(t *testing.T) {
	t.Setenv("ELIDA_TEST_PDP_TOKEN", "private-token")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.RequestURI != "/v1/data/elida" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request: %s %s %s", r.Method, r.RequestURI, r.Header.Get("Content-Type"))
		}
		if r.Header.Get("Authorization") != "Bearer private-token" {
			t.Error("missing bearer token")
		}
		var got map[string]map[string]string
		want := map[string]map[string]string{"input": {
			"action": "inference", "subject": "operator", "session_id": "s1",
			"model": "demo", "method": "POST", "path": "/v1/chat/completions",
		}}
		body, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(body, &got) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("unexpected decision payload: %s", body)
		}
		_, _ = io.WriteString(w, `{"decision_id":"xyz","result":"require_approval"}`)
	}))
	defer server.Close()
	client := testClient(t, Config{Enabled: true, Endpoint: server.URL + "/v1/data/elida", TokenEnv: "ELIDA_TEST_PDP_TOKEN"})
	got, err := client.Decide(t.Context(), Input{
		Action: "inference", Subject: "operator", SessionID: "s1",
		Model: "demo", Method: "POST", Path: "/v1/chat/completions",
	})
	if err != nil || got != RequireApproval {
		t.Fatalf("Decide = %q, %v", got, err)
	}
}

func TestDecideResponses(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  int
		body    string
		want    Decision
		wantErr bool
	}{
		{"allow", 200, `{"result":"allow"}`, Allow, false},
		{"deny", 200, `{"result":"deny"}`, Deny, false},
		{"true", 200, `{"result":true}`, Allow, false},
		{"false", 200, `{"result":false}`, Deny, false},
		{"undefined", 200, `{}`, Deny, true},
		{"null", 200, `{"result":null}`, Deny, true},
		{"unknown", 200, `{"result":"secret"}`, Deny, true},
		{"number", 200, `{"result":1}`, Deny, true},
		{"wrong case", 200, `{"Result":"allow"}`, Deny, true},
		{"object", 200, `{"result":{"allow":true}}`, Deny, true},
		{"duplicate", 200, `{"result":"deny","res\u0075lt":"allow"}`, Deny, true},
		{"conflicting", 200, `{"result":"allow","deny":true}`, Deny, true},
		{"trailing", 200, `{"result":"allow"}{}`, Deny, true},
		{"truncated", 200, `{"result":"allow"`, Deny, true},
		{"oversize", 200, `{"result":"allow"}` + strings.Repeat(" ", 16<<10), Deny, true},
		{"partial", 206, `{"result":"allow"}`, Deny, true},
		{"unavailable", 503, `{"result":"allow","message":"secret"}`, Deny, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" {
					t.Error("unexpected credentials")
				}
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()
			client := testClient(t, Config{Enabled: true, Endpoint: server.URL})
			got, err := client.Decide(t.Context(), Input{Action: "inference"})
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Fatalf("Decide = %q, %v, want %q, error=%t", got, err, tt.want, tt.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Error("decision error disclosed response content")
			}
		})
	}
}

func TestDecideDoesNotFollowRedirects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			t.Error("redirect target received a request")
			_, _ = io.WriteString(w, `{"result":"allow"}`)
			return
		}
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	client := testClient(t, Config{Enabled: true, Endpoint: server.URL})
	if got, err := client.Decide(t.Context(), Input{Action: "inference"}); err == nil || got != Deny {
		t.Fatalf("redirect decision = %q, %v", got, err)
	}
}

func TestDecideCanceled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("already canceled request reached the policy server")
		_, _ = io.WriteString(w, `{"result":"allow"}`)
	}))
	defer server.Close()
	client := testClient(t, Config{Enabled: true, Endpoint: server.URL})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := client.Decide(ctx, Input{Action: "inference"}); got != Deny || err == nil {
		t.Errorf("canceled decision = %q, %v", got, err)
	}
}

func TestDecideTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
			_, _ = io.WriteString(w, `{"result":"allow"}`)
		}
	}))
	defer server.Close()
	client := testClient(t, Config{Enabled: true, Endpoint: server.URL + "/secret", Timeout: 50 * time.Millisecond})
	got, err := client.Decide(t.Context(), Input{Action: "inference"})
	if got != Deny || err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("expected sanitized failure, got %q, %v", got, err)
	}
}

func TestDecideRejectsUnsafeMetadata(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unsafe metadata sent to policy server")
	}))
	defer server.Close()
	client := testClient(t, Config{Enabled: true, Endpoint: server.URL})
	for _, in := range []Input{
		{Action: "inference", Path: "/v1?token=secret"},
		{Action: "inference", Path: "https://user:secret@backend.example/v1"},
		{Action: "inference", Model: strings.Repeat("x", 16<<10)},
	} {
		if got, err := client.Decide(t.Context(), in); got != Deny || err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("expected sanitized failure, got %q, %v", got, err)
		}
	}
}
