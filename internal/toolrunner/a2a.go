package toolrunner

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"

	"elida/internal/a2a"
	"elida/internal/session"
	"elida/internal/toolauth"
)

var (
	ErrA2AAuthorizationUnknown = errors.New("A2A authorization unknown")
	ErrA2ANotSent              = errors.New("A2A read not sent after authorization")
	ErrA2AUnknown              = errors.New("A2A remote outcome unknown")
	ErrA2ATaskObserved         = errors.New("A2A task recorded without a catalog result")
	ErrA2ATaskUnconfirmed      = errors.New("A2A task evidence unconfirmed")
)

// A2AReaderConfig stays with the trusted host. Policy must return a fresh,
// bounded snapshot of the reviewed file and respect context cancellation.
// Nil Roots uses system trust. Deliver accepts only the catalog status.
type A2AReaderConfig struct {
	Socket, Token, Job string
	Node               session.NodeID
	Route              a2a.CatalogRoute
	Policy             func(context.Context) ([]byte, error)
	Roots              *x509.CertPool
	Deliver            func(string)
	Stream             bool // Requires streaming in both the pinned inventory and the fresh card.
}

type a2aReader struct {
	route     a2a.CatalogRoute
	policy    func(context.Context) ([]byte, error)
	roots     *x509.CertPool
	transport *http.Transport
	deliver   func(string)
	stream    bool
}

func NewA2AReader(cfg A2AReaderConfig) (*Runner, error) {
	until, ok := cfg.Route.Deadline()
	if cfg.Socket == "" || cfg.Token == "" || cfg.Job == "" || cfg.Node == "" || cfg.Policy == nil || cfg.Deliver == nil || !ok || !time.Now().Before(until) {
		return nil, session.ErrToolDenied
	}
	if cfg.Roots != nil {
		cfg.Roots = cfg.Roots.Clone()
	}
	r := New(cfg.Socket, cfg.Token, cfg.Job, cfg.Node, nil)
	r.agent = &a2aReader{
		route: cfg.Route, policy: cfg.Policy, roots: cfg.Roots, deliver: cfg.Deliver,
		stream: cfg.Stream, transport: a2a.NewTransport(cfg.Roots),
	}
	return r, nil
}

// Preserve the lookup key without submitting an inferred terminal receipt.
func unconfirmedA2A(op toolauth.Operation, err error) (toolauth.Receipt, error) {
	return toolauth.Receipt{OperationID: op.OperationID, Outcome: "unknown"}, err
}

func (a *a2aReader) policyCurrent(ctx context.Context) bool {
	until, ok := ctx.Deadline()
	if !ok || ctx.Err() != nil {
		return false
	}
	raw, err := a.policy(ctx)
	return err == nil && a.route.MatchesPolicy(raw) && ctx.Err() == nil && time.Now().Before(until)
}

func (a *a2aReader) dispatch(ctx context.Context, r *Runner, op toolauth.Operation, deadline time.Time) (toolauth.Receipt, error) {
	until, _ := a.route.Deadline()
	if until.Before(deadline) {
		deadline = until
	}
	send, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	raw, err := a.policy(send)
	if err != nil || send.Err() != nil {
		return unconfirmedA2A(op, ErrA2ANotSent)
	}
	target, err := a.route.Resolve(send, raw, a.roots)
	if err != nil || a.stream && !target.Streaming {
		return unconfirmedA2A(op, ErrA2ANotSent)
	}
	// A policy can be revoked while the card request is outstanding.
	if !a.policyCurrent(send) {
		return unconfirmedA2A(op, ErrA2ANotSent)
	}
	q := session.A2ADispatch{OperationID: op.OperationID, NodeID: op.NodeID, Route: op.A2A}
	if err = r.watchA2A(send, q, cancel); err != nil {
		return unconfirmedA2A(op, err)
	}
	record := func(task remoteTask, number uint32) error { return r.reportA2ATask(ctx, op, task, number) }
	confirmed := false
	report := func(observation string) {
		// The watch can be revoked after the POST. Keep only a bounded
		// local evidence write alive, never a second remote request.
		audit, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer stop()
		evidence := session.A2ATransport{A2ADispatch: q, Observation: observation}
		confirmed = r.request(audit, "/v1/tool-operations/a2a-transport", evidence, nil, "") == nil
	}
	reply, err := a.send(send, target, record, report)
	if err != nil {
		return unconfirmedA2A(op, err)
	}
	if reply.task != nil {
		if err = record(*reply.task, 1); err != nil {
			return unconfirmedA2A(op, err)
		}
		return unconfirmedA2A(op, ErrA2ATaskObserved)
	}
	withheld := !confirmed || r.request(send, "/v1/tool-operations/a2a-deliver", q, nil, "") != nil || send.Err() != nil
	rec := toolauth.Receipt{OperationID: op.OperationID, Outcome: "succeeded", DeliveryWithheld: withheld}
	if !rec.DeliveryWithheld {
		a.deliver(reply.status)
	}
	return r.reportOutcome(ctx, rec, nil)
}

// The reviewed skill has a single fixed input. The fresh protocol ID is
// unrelated to the job, worker, call, approval and operation identifiers.
func (a *a2aReader) send(ctx context.Context, target a2a.CatalogTarget, record func(remoteTask, uint32) error, report func(string)) (catalogResult, error) {
	id := rand.Text()
	body := fmt.Sprintf(`{"message":{"messageId":%q,"role":"ROLE_USER","parts":[{"mediaType":"application/json","data":{"id":"dependency-01"}}]},"configuration":{"acceptedOutputModes":["application/json"]}}`, id)
	method, suffix, accept := "SendMessage", "/message:send", "application/json"
	if a.stream {
		method, suffix, accept = "SendStreamingMessage", "/message:stream", "text/event-stream"
	}
	endpoint := target.Endpoint
	switch target.Binding {
	case "HTTP+JSON":
		endpoint = strings.TrimSuffix(endpoint, "/") + suffix
	case "JSONRPC":
		body = fmt.Sprintf(`{"jsonrpc":"2.0","method":%q,"id":%q,"params":%s}`, method, id, body)
	default:
		return catalogResult{}, ErrA2ANotSent
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil || ctx.Err() != nil {
		return catalogResult{}, ErrA2ANotSent
	}
	// NewRequest installs a replay function for strings.Reader. A grant covers only one send.
	req.GetBody = nil
	req.Header.Set("A2A-Version", "1.0")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)
	// RoundTrip performs no redirects. Once attempted, even an HTTP error
	// cannot establish whether the remote operation ran.
	var written atomic.Bool
	trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		if info.Err == nil {
			written.Store(true)
		}
	}}
	// The operator can withdraw the policy while the watch persists its intent.
	if !a.policyCurrent(ctx) {
		return catalogResult{}, ErrA2ANotSent
	}
	resp, err := a.transport.RoundTrip(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	if err != nil {
		observation := session.A2AWriteUnknown
		if written.Load() {
			observation = session.A2ARequestWritten
		}
		report(observation)
		return catalogResult{}, ErrA2AUnknown
	}
	defer func() { _ = resp.Body.Close() }()
	report(session.A2AHTTPResponse)
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != 200 || err != nil || media != accept || len(resp.Header.Values("Content-Type")) != 1 || len(resp.Header.Values("Content-Encoding")) != 0 {
		return catalogResult{}, ErrA2AUnknown
	}
	if a.stream {
		return catalogStream(ctx, resp.Body, target.Binding, id, record)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, toolauth.MaxBody+1))
	if err != nil || len(data) > toolauth.MaxBody {
		return catalogResult{}, ErrA2AUnknown
	}
	return catalogReply(data, target.Binding, id)
}

type catalogResult struct {
	status string
	task   *remoteTask
}

type responseEnvelope struct {
	Message  jsontext.Value `json:"message"`
	Task     jsontext.Value `json:"task"`
	Status   jsontext.Value `json:"statusUpdate"`
	Artifact jsontext.Value `json:"artifactUpdate"`
}

func decodeEnvelope(data []byte, binding, id string) (responseEnvelope, error) {
	var result responseEnvelope
	if binding == "JSONRPC" {
		var rpc struct {
			Version string           `json:"jsonrpc"`
			ID      string           `json:"id"`
			Result  responseEnvelope `json:"result"`
		}
		if json.Unmarshal(data, &rpc, json.RejectUnknownMembers(true)) != nil || rpc.Version != "2.0" || rpc.ID != id {
			return responseEnvelope{}, ErrA2AUnknown
		}
		result = rpc.Result
	} else if json.Unmarshal(data, &result, json.RejectUnknownMembers(true)) != nil {
		return responseEnvelope{}, ErrA2AUnknown
	}
	fields := 0
	for _, raw := range []jsontext.Value{result.Message, result.Task, result.Status, result.Artifact} {
		if raw != nil {
			fields++
		}
	}
	if fields != 1 {
		return responseEnvelope{}, ErrA2AUnknown
	}
	return result, nil
}

func catalogReply(data []byte, binding, id string) (catalogResult, error) {
	result, err := decodeEnvelope(data, binding, id)
	if err != nil {
		return catalogResult{}, err
	}
	return result.initial()
}

// Only a direct, single-part reply can deliver a result to the worker.
func (result responseEnvelope) initial() (catalogResult, error) {
	if result.Task != nil {
		task, err := parseTask(result.Task)
		return catalogResult{task: task}, err
	}
	var msg struct {
		ID    string `json:"messageId"`
		Role  string `json:"role"`
		Parts []struct {
			Media string `json:"mediaType"`
			Data  struct {
				Status string `json:"status"`
			} `json:"data"`
		} `json:"parts"`
	}
	if json.Unmarshal(result.Message, &msg, json.RejectUnknownMembers(true)) != nil {
		return catalogResult{}, ErrA2AUnknown
	}
	if msg.Role != "ROLE_AGENT" || strings.TrimSpace(msg.ID) == "" || len(msg.ID) > 128 || len(msg.Parts) != 1 || msg.Parts[0].Media != "application/json" {
		return catalogResult{}, ErrA2AUnknown
	}
	status := msg.Parts[0].Data.Status
	if status != "available" && status != "unavailable" {
		return catalogResult{}, ErrA2AUnknown
	}
	return catalogResult{status: status}, nil
}
