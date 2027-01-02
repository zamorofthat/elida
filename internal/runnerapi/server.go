// Package runnerapi serves registration and opt-in tool decisions only on a private Unix socket.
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
	"elida/internal/toolauth"
)

type Server struct {
	listener net.Listener
	server   *http.Server
}

// Listen never removes a preexisting socket. The containing directory
// protects the bind-to-chmod interval, before Serve accepts any requests.
func Listen(path string, service toolauth.Service, tokens map[string]string) (*Server, error) {
	runs := service.Runs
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
		handle(w, r, service, name)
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

// Decode the flat wire object with presence information. A null or empty
// field cannot disguise a second credential or override a job's profile.
func registration(w http.ResponseWriter, r *http.Request) (session.RegisterRequest, error) {
	var fields map[string]string
	if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 4096), &fields) != nil {
		return session.RegisterRequest{}, session.ErrInvalidRegistration
	}
	for k, v := range fields {
		if v == "" {
			return session.RegisterRequest{}, session.ErrInvalidRegistration
		}
		switch k {
		case "job_id", "session_id", "ticket", "parent_id", "profile":
		default:
			return session.RegisterRequest{}, session.ErrInvalidRegistration
		}
	}
	return session.RegisterRequest{
		JobID: fields["job_id"], SessionID: fields["session_id"], Ticket: fields["ticket"],
		ParentID: session.NodeID(fields["parent_id"]), Profile: session.ProfileID(fields["profile"]),
	}, nil
}

func handle(w http.ResponseWriter, r *http.Request, service toolauth.Service, runner string) {
	runs := service.Runs
	if r.URL.RawQuery != "" {
		http.Error(w, "unexpected query", http.StatusBadRequest)
		return
	}
	if runs.ToolsEnabled() && (r.URL.Path == "/v1/tool-turns" || strings.HasPrefix(r.URL.Path, "/v1/tool-operations/")) {
		tools(w, r, service, runner)
		return
	}
	var root session.AgentRoot
	var ok bool
	status := http.StatusOK
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/nodes":
		req, err := registration(w, r)
		var node session.NodeView
		if err == nil {
			node, err = runs.RegisterNode(r.Context(), session.RunnerPrincipal{Runner: runner}, req)
		}
		if errors.Is(err, session.ErrInvalidRegistration) {
			http.Error(w, "invalid registration", http.StatusBadRequest)
			return
		}
		if errors.Is(err, session.ErrAgentCapacity) {
			http.Error(w, "registration capacity reached", http.StatusTooManyRequests)
			return
		}
		ok = err == nil
		root = session.AgentRoot{JobID: node.JobID, NodeID: string(node.NodeID)}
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
