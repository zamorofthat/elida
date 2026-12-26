// Package runnerapi serves root registration only on a private Unix socket.
package runnerapi

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"elida/internal/session"
)

type Server struct {
	listener net.Listener
	server   *http.Server
}

// Listen never removes a preexisting socket. The containing directory
// protects the bind-to-chmod interval, before Serve accepts any requests.
func Listen(path string, runs *session.AgentRuns, tokens map[string]string) (*Server, error) {
	if err := checkDirectory(path); err != nil {
		return nil, err
	}
	if runs == nil || len(tokens) == 0 {
		return nil, errors.New("missing runner configuration")
	}
	names := make(map[[32]byte]string, len(tokens))
	for name, token := range tokens {
		key := sha256.Sum256([]byte(token))
		if name == "" || token == "" || names[key] != "" {
			return nil, errors.New("invalid runner credentials")
		}
		names[key] = name
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		name := names[sha256.Sum256([]byte(token))]
		if !ok || name == "" || len(r.Header.Values("Authorization")) != 1 || len(r.Header.Values("X-API-Key"))+len(r.Header.Values("X-Elida-API-Key")) != 0 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handle(w, r, runs, name)
	})
	return &Server{listener: ln, server: &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8192,
	}}, nil
}

func (s *Server) Serve() error {
	err := s.server.Serve(s.listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) Shutdown(ctx context.Context) error { return s.server.Shutdown(ctx) }

func handle(w http.ResponseWriter, r *http.Request, runs *session.AgentRuns, runner string) {
	if r.URL.RawQuery != "" {
		http.Error(w, "unexpected query", http.StatusBadRequest)
		return
	}
	var root session.AgentRoot
	var ok bool
	status := http.StatusOK
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/nodes":
		var req struct {
			JobID     string `json:"job_id"`
			Ticket    string `json:"ticket"`
			SessionID string `json:"session_id"`
		}
		if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 4096), &req, json.RejectUnknownMembers(true)) != nil || req.JobID == "" || req.Ticket == "" || req.SessionID == "" {
			http.Error(w, "invalid registration", http.StatusBadRequest)
			return
		}
		root, ok = runs.Register(r.Context(), runner, req.JobID, req.Ticket, req.SessionID)
		status = http.StatusCreated
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/jobs/") && strings.HasSuffix(r.URL.Path, "/root"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/jobs/"), "/root")
		root, ok = runs.Root(runner, id)
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, root)
}
