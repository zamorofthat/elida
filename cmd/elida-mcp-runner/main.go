//go:build darwin || linux

// Command elida-mcp-runner handles one inference turn for a registered
// reader. Its input and output pipes belong to the trusted operator.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"elida/internal/mcpcatalog"
	"elida/internal/session"
	"elida/internal/toolauth"
	"elida/internal/toolrunner"
	"elida/internal/translate"

	"golang.org/x/net/http/httpguts"
)

const maxFrame = 1 << 20

type bootstrap struct {
	Socket         string         `json:"runner_socket"`
	RunnerToken    string         `json:"runner_token"`
	Job            string         `json:"job_id"`
	Node           session.NodeID `json:"node_id"`
	Session        string         `json:"session_id"`
	SessionHeader  sessionHeader  `json:"session_header,omitempty"`
	ProxyKey       string         `json:"proxy_key"`
	ProxyPort      int            `json:"proxy_port"`
	ProxyTLS       proxyTLS       `json:"proxy_tls,omitzero"`
	Path           string         `json:"path"`
	Agent          agentCatalog   `json:"a2a_catalog,omitzero"`
	Executable     string         `json:"executable"`
	Resource       string         `json:"resource"`
	Revision       uint64         `json:"revision"`
	BinarySHA256   string         `json:"binary_sha256"`
	ResourceSHA256 string         `json:"resource_sha256"`
}

type sessionHeader string

// Only omission selects the default. Reject collisions before the host
// opens the catalog or reserves a turn on the private socket.
func (h *sessionHeader) UnmarshalJSON(data []byte) error {
	var name string
	if json.Unmarshal(data, &name) != nil || !httpguts.ValidHeaderFieldName(name) {
		return errors.New("invalid session header")
	}
	switch strings.ToLower(name) {
	case "authorization", "proxy-authorization", "cookie", "api-key", "x-api-key", "x-elida-api-key",
		"anthropic-version", "anthropic-beta",
		"x-elida-agent-turn", "x-elida-approval-id", "x-backend", "x-forwarded-for", "x-real-ip", "forwarded",
		"host", "accept", "accept-encoding", "user-agent", "connection", "keep-alive", "proxy-connection",
		"content-type", "content-length", "content-encoding", "transfer-encoding", "upgrade", "expect", "te", "trailer":
		return errors.New("reserved session header")
	}
	*h = sessionHeader(name)
	return nil
}

type proxyTLS struct {
	config *tls.Config
}

// Only omission selects HTTP. Reject malformed settings before reserving a turn.
func (p *proxyTLS) UnmarshalJSON(data []byte) error {
	var settings map[string]string
	if json.Unmarshal(data, &settings) != nil || settings == nil {
		return errors.New("invalid proxy TLS settings")
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	for key, value := range settings {
		if strings.TrimSpace(value) == "" {
			return errors.New("empty proxy TLS option")
		}
		switch key {
		case "server_name":
			cfg.ServerName = value
		case "ca_pem":
			cfg.RootCAs = x509.NewCertPool()
			if !cfg.RootCAs.AppendCertsFromPEM([]byte(value)) {
				return errors.New("invalid proxy CA")
			}
		default:
			return errors.New("unknown proxy TLS option")
		}
	}
	p.config = cfg
	return nil
}

func (b bootstrap) reader() toolrunner.MCPReaderConfig {
	return toolrunner.MCPReaderConfig{Socket: b.Socket, Token: b.RunnerToken, Job: b.Job, Node: b.Node,
		Executable: b.Executable, Resource: b.Resource,
		Registration: mcpcatalog.Registration{
			ServerID: mcpcatalog.ServerID, ProtocolVersion: mcpcatalog.ProtocolVersion, SchemaSHA256: mcpcatalog.SchemaDigest(),
			Revision: b.Revision, BinarySHA256: b.BinarySHA256, ResourceSHA256: b.ResourceSHA256,
		},
	}
}

func (b bootstrap) valid() bool {
	return b.ProxyPort > 0 && b.ProxyPort <= 65535 && (b.Path == "/v1/messages" || b.Path == "/v1/chat/completions") &&
		filepath.IsAbs(b.Socket) && filepath.Clean(b.Socket) == b.Socket &&
		b.RunnerToken != "" && b.ProxyKey != "" && b.RunnerToken != b.ProxyKey &&
		!strings.ContainsAny(b.ProxyKey+b.RunnerToken, "\r\n") &&
		session.SafeID(b.Session) && strings.HasPrefix(b.Session, b.Job+".") &&
		strings.HasPrefix(b.Job, "ar_") && toolauth.ValidReviewID(strings.TrimPrefix(b.Job, "ar_")) && toolauth.ValidReviewID(string(b.Node))
}

// An inherited stdin pipe can stay blocked in read after Close. On
// cancellation this one-shot host abandons that read and closes its peer.
// The blocked goroutine owns only stdin until the process exits.
func readLine(ctx context.Context, in *bufio.Reader) []byte {
	ready := make(chan []byte, 1)
	go func() {
		line, err := in.ReadSlice('\n')
		if err != nil {
			line = nil
		}
		ready <- line
	}()
	select {
	case <-ctx.Done():
		return nil
	case line := <-ready:
		return line
	}
}

// Read exactly one newline-terminated object. Preserve whitespace for the
// proxy's independent comparison with the reserved request digest.
func readObject(ctx context.Context, in *bufio.Reader, limit int) []byte {
	frame := readLine(ctx, in)
	if len(frame) == 0 || len(frame) > limit+1 {
		return nil
	}
	raw := jsontext.Value(frame[:len(frame)-1])
	if raw.Kind() != '{' || !raw.IsValid() {
		return nil
	}
	return bytes.Clone(raw)
}

// Only a local ELIDA listener receives the named client credential. Never
// follow a redirect or use proxy settings inherited from the environment.
func proposal(ctx context.Context, b bootstrap, turn string, body []byte) string {
	scheme := "http"
	if b.ProxyTLS.config != nil {
		scheme = "https"
	}
	endpoint := scheme + "://127.0.0.1:" + strconv.Itoa(b.ProxyPort) + b.Path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return ""
	}
	req.Header.Set("Content-Type", "application/json")
	if b.Path == "/v1/messages" {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	req.Header.Set("X-Elida-API-Key", b.ProxyKey)
	header := b.SessionHeader
	if header == "" {
		header = "X-Session-ID"
	}
	req.Header.Set(string(header), b.Session)
	req.Header.Set("X-Elida-Agent-Turn", turn)
	client := http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true, DisableCompression: true, TLSClientConfig: b.ProxyTLS.config},
		Timeout:       2 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || len(resp.Header.Values("Content-Type")) != 1 || resp.ContentLength > maxFrame {
		return ""
	}
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || (media != "application/json" && media != "text/event-stream") {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxFrame+1))
	if err != nil || len(data) > maxFrame {
		return ""
	}
	call := translate.ProposedCall(data, b.Path == "/v1/messages", media == "text/event-stream")
	if call.Name != mcpcatalog.Tool {
		return ""
	}
	return call.ID
}

// Recovery deliberately has no dispatch method. A lost acknowledgment
// can authorize only a repeat of the same confirmed receipt.
type history interface {
	Lookup(context.Context, string) (toolauth.Receipt, error)
	Record(context.Context, toolauth.Receipt) error
}

func recoverReceipt(ctx context.Context, h history, rec toolauth.Receipt) bool {
	if !rec.ValidRead() {
		return false
	}
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	state, err := h.Lookup(check, rec.OperationID)
	if err != nil || state.OperationID != rec.OperationID {
		return false
	}
	if state == rec {
		return true
	}
	return state.Outcome == "unknown" && h.Record(check, rec) == nil
}

type result struct {
	Outcome   string `json:"outcome"`
	Operation string `json:"operation_id,omitempty"`
	Status    string `json:"status,omitempty"`
	Withheld  bool   `json:"delivery_withheld,omitzero"`
	Pending   bool   `json:"receipt_pending,omitzero"`
}

func run(ctx context.Context, in *bufio.Reader, out io.Writer) result {
	denied := result{Outcome: "denied"}
	var b bootstrap
	if json.Unmarshal(readObject(ctx, in, toolauth.MaxBody), &b, json.RejectUnknownMembers(true)) != nil || !b.valid() {
		return denied
	}
	body := readObject(ctx, in, maxFrame)
	if body == nil || ctx.Err() != nil {
		return denied
	}
	var status string
	reader, err := b.openReader(ctx, func(value string) { status = value })
	if err != nil {
		return denied
	}
	defer reader.Close()
	turn, err := reader.Reserve(ctx, b.Path, body)
	if err != nil {
		return denied
	}
	call := proposal(ctx, b, turn.TurnID, body)
	if call == "" || ctx.Err() != nil {
		return denied
	}
	var op toolauth.Operation
	if b.Agent.Route.IsZero() {
		binding, bindingErr := reader.MCPBinding()
		if bindingErr != nil {
			return denied
		}
		op = toolauth.NewMCPRead(b.Job, b.Node, turn.TurnID, call, binding)
	} else {
		op = toolauth.NewA2ARead(b.Job, b.Node, turn.TurnID, call, b.Agent.Route)
	}
	rec, err := reader.Dispatch(ctx, op)
	var review *toolrunner.PendingReview
	if errors.As(err, &review) {
		if json.MarshalEncode(jsontext.NewEncoder(out), result{Outcome: "approval_required"}) != nil {
			return denied
		}
		// A private signal merely requests a fresh ELIDA check. It cannot
		// supply an approval ID, operation, destination or arguments.
		retry := readLine(ctx, in)
		if string(retry) != "retry\n" || ctx.Err() != nil {
			return denied
		}
		rec, err = review.Retry(ctx)
	}
	switch {
	case errors.Is(err, toolrunner.ErrA2ATaskUnconfirmed), errors.Is(err, toolrunner.ErrA2ATaskObserved):
		return result{Outcome: taskOutcome(ctx, err), Operation: op.OperationID}
	case errors.Is(err, toolrunner.ErrMCPAuthorizationUnknown), errors.Is(err, toolrunner.ErrA2AAuthorizationUnknown):
		return result{Outcome: "authorization_unknown", Operation: op.OperationID}
	case errors.Is(err, toolrunner.ErrMCPNotSent), errors.Is(err, toolrunner.ErrA2ANotSent):
		return result{Outcome: "not_sent", Operation: op.OperationID}
	case errors.Is(err, toolrunner.ErrMCPUnknown), errors.Is(err, toolrunner.ErrA2AUnknown):
		return result{Outcome: "unknown", Operation: op.OperationID}
	}
	if !rec.ValidRead() {
		return denied
	}
	pending := err != nil && !errors.Is(err, toolrunner.ErrMCPToolFailed) && !recoverReceipt(ctx, reader, rec)
	return result{Outcome: rec.Outcome, Operation: rec.OperationID, Status: status, Withheld: rec.DeliveryWithheld, Pending: pending}
}

func pipe(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeNamedPipe != 0
}

func execute() int {
	if len(os.Args) != 1 || !pipe(os.Stdin) || !pipe(os.Stdout) {
		return 1
	}
	signals, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(signals, 10*time.Minute)
	defer cancel()
	reply := run(ctx, bufio.NewReaderSize(os.Stdin, maxFrame+1), os.Stdout)
	if json.MarshalEncode(jsontext.NewEncoder(os.Stdout), reply) != nil || reply.Outcome != "succeeded" || reply.Pending {
		return 1
	}
	return 0
}

func main() { os.Exit(execute()) }
