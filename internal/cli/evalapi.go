package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"elida/internal/config"
	"elida/internal/storage"
)

// The evaluator needs only its reporter credential. In CI, avoid loading
// the server config or any proxy, review or administration credentials.
type evalReporter struct {
	endpoint, key, client, evaluator string
	http                             *http.Client
}

func evalConnection(tool string, port int) (*evalReporter, *config.Config, error) {
	var cfg *config.Config
	var host, key, client string
	if port != 0 {
		key = os.Getenv("ELIDA_CI_REPORTER_KEY")
		if key == "" {
			return nil, nil, errors.New("set ELIDA_CI_REPORTER_KEY for CI evaluation")
		}
		host = "127.0.0.1"
	} else {
		home, err := ResolveHome()
		if err != nil {
			return nil, nil, err
		}
		cfg, err = config.Load(home.ConfigPath())
		if err != nil {
			return nil, nil, errors.New("check config.yaml with elida doctor")
		}
		client = clientName(tool)
		key = evalKey(cfg, client)
		if key == "" || !cfg.Control.Enabled || !cfg.Control.Auth.Enabled || !cfg.Storage.Enabled {
			return nil, nil, errors.New("run elida setup --eval first")
		}
		addr := cfg.Control.Listen
		h, p, splitErr := net.SplitHostPort(addr)
		number, parseErr := strconv.ParseUint(p, 10, 16)
		if splitErr != nil || parseErr != nil || number == 0 || !config.IsLoopback(addr) {
			return nil, nil, errors.New("expected a loopback control listener")
		}
		host, port = h, int(number)
		if host == "localhost" {
			host = "127.0.0.1"
		}
	}
	u := url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(port)), Path: "/control/outcomes"}
	return &evalReporter{endpoint: u.String(), key: key, client: client, evaluator: "eval", http: &http.Client{
		Timeout:       10 * time.Second,
		Transport:     &http.Transport{},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, cfg, nil
}

type evalSubmission struct {
	ExecutionID string    `json:"execution_id"`
	StartTime   time.Time `json:"start_time"`
	storage.TaskOutcome
}

// Never echo a control API response or follow a redirect with a credential.
// Only an absent GET is eligible for polling. A write is never retargeted.
func (r *evalReporter) request(ctx context.Context, id string, submission *evalSubmission) (*storage.OutcomeView, error) {
	method, endpoint := http.MethodGet, r.endpoint+"?execution_id="+url.QueryEscape(id)
	var body io.Reader
	if submission != nil {
		data, err := json.Marshal(submission)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
		method, endpoint = http.MethodPost, r.endpoint
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, errors.New("invalid reporter endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+r.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.http.Do(req)
	if err != nil {
		return nil, errors.New("cannot reach the outcome reporter, check elida status")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == 404 && submission == nil {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK && (submission == nil || resp.StatusCode != http.StatusCreated) {
		return nil, fmt.Errorf("outcome API returned HTTP %d", resp.StatusCode)
	}
	var view storage.OutcomeView
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16385))
	if err != nil || len(data) > 16384 || json.Unmarshal(data, &view) != nil || view.ExecutionID != id || view.StartTime.IsZero() ||
		view.Client == "" || view.Evaluator == "" || view.RequestCount < 1 ||
		(view.State != "completed" && view.State != "timeout" && view.State != "killed") ||
		r.client != "" && (view.Client != r.client || view.Evaluator != r.evaluator) {
		return nil, errors.New("invalid or mismatched outcome evidence")
	}
	// With a CI-only key the first scoped read establishes the expected
	// client and evaluator for every later read and the submission.
	if r.client == "" {
		r.client, r.evaluator = view.Client, view.Evaluator
	}
	if view.HasFailover {
		return nil, errors.New("cannot attribute this execution to one model after failover")
	}
	return &view, nil
}

func (r *evalReporter) wait(ctx context.Context, id string, wait time.Duration) (*storage.OutcomeView, error) {
	deadline := time.Now().Add(wait)
	for {
		v, err := r.request(ctx, id, nil)
		if err != nil {
			return nil, err
		}
		if v != nil {
			if v.Outcome != nil {
				return nil, errors.New("execution already evaluated")
			}
			return v, nil
		}
		left := time.Until(deadline)
		if left <= 0 {
			return nil, errors.New("ended session unavailable, check the execution ID and session timeout")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(min(left, time.Second)):
		}
	}
}
