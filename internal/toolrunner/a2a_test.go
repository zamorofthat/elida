package toolrunner

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"elida/internal/a2a"
	"elida/internal/session"
	"elida/internal/toolauth"
)

func TestA2AReadCannotUseLocalRunner(t *testing.T) {
	job, node := "ar_"+rand.Text(), session.NodeID(rand.Text())
	route := a2a.CatalogRoute{AgentID: "stock", PolicySHA256: strings.Repeat("a", 64), ExpiresAt: time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)}
	op := toolauth.NewA2ARead(job, node, rand.Text(), "call", route)
	r := New("unused", "secret", job, node, func(context.Context, string) error {
		t.Fatal("reached local adapter")
		return nil
	})
	r.client.Transport = runnerTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("requested grant on local runner")
		return nil, session.ErrToolDenied
	})
	if _, err := r.Dispatch(t.Context(), op); !op.Valid() || !errors.Is(err, session.ErrToolDenied) {
		t.Fatal(err)
	}
}
