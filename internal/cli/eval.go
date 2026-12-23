package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"elida/internal/config"
	"elida/internal/session"
	"elida/internal/storage"
)

type evalOptions struct {
	start              time.Time
	outcome            storage.TaskOutcome
	execution, against string
	port               int
	wait, timeout      time.Duration
	args, check        []string
}

func runEval(args []string, _ string, stdout, stderr io.Writer) int {
	var o evalOptions
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // flag errors can include private arguments
	fs.StringVar(&o.outcome.TaskID, "task", "", "stable task label (required)")
	fs.StringVar(&o.outcome.Model, "model", "", "model label for the run (required)")
	fs.StringVar(&o.outcome.AgentVersion, "agent-version", "", "agent version (required)")
	fs.StringVar(&o.outcome.ConfigVersion, "revision", "", "configuration revision (required)")
	fs.StringVar(&o.outcome.EvaluatorVersion, "evaluator-version", "exit-v1", "version of the independent check")
	fs.StringVar(&o.execution, "execution", "", "evaluate an existing execution instead of launching an agent")
	fs.TextVar(&o.start, "start-time", time.Time{}, "expected RFC3339 start time for --execution")
	fs.StringVar(&o.against, "against", "", "compare against an earlier execution of this task")
	fs.IntVar(&o.port, "port", 0, "CI loopback control port, requires --execution and ELIDA_CI_REPORTER_KEY")
	fs.DurationVar(&o.wait, "wait", 6*time.Minute, "maximum wait for ended session history")
	fs.DurationVar(&o.timeout, "timeout", 30*time.Minute, "time limit for the agent and check combined")
	usage := func(w io.Writer) {
		outln(w, "Usage: elida eval [flags] claude|codex [agent arguments] -- CHECK [arguments]")
		outln(w, "       elida eval [flags] --execution ID AGENT -- CHECK [arguments]")
		outln(w, "Use {{ELIDA_PRIOR}} in an agent argument to include the --against verdict.")
		fs.SetOutput(w)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			usage(stdout)
			return 0
		}
		usage(stderr)
		return 2
	}
	o.outcome.Agent = fs.Arg(0)
	sep := slices.Index(fs.Args(), "--")
	if !o.valid() || sep < 1 || sep+1 >= fs.NArg() || o.execution != "" && sep != 1 {
		usage(stderr)
		return 2
	}
	o.args, o.check = fs.Args()[1:sep], fs.Args()[sep+1:]
	result, err := o.evaluate(stderr)
	if err != nil {
		outf(stderr, "elida eval: %v\n", err)
		return 2
	}
	if err = json.NewEncoder(stdout).Encode(result); err != nil {
		return 2
	}
	if result.Status == "failed" {
		return 1
	}
	return 0
}

func (o evalOptions) valid() bool {
	v := o.outcome
	for _, label := range []string{v.TaskID, v.Agent, v.AgentVersion, v.ConfigVersion, v.Model, v.EvaluatorVersion} {
		if !storage.ValidOutcomeLabel(label) {
			return false
		}
	}
	if o.execution == "" && (!o.start.IsZero() || o.port != 0 || v.Agent != "claude" && v.Agent != "codex") {
		return false
	}
	return o.port >= 0 && o.port <= 65535 && o.wait >= 0 && o.timeout > 0 &&
		(o.execution == "" || session.SafeID(o.execution)) &&
		(o.against == "" || session.SafeID(o.against) && o.against != o.execution)
}

type evalPrevious struct {
	StartTime   time.Time `json:"start_time"`
	ExecutionID string    `json:"execution_id"`
	Revision    string    `json:"revision"`
	Status      string    `json:"status"`
	FailureCode string    `json:"failure_code,omitempty"`
}

type evalResult struct {
	evalSubmission
	RecallUsed   bool          `json:"recall_used"`
	Previous     *evalPrevious `json:"previous,omitempty"`
	RequestCount int64         `json:"request_count"`
	TokensIn     int64         `json:"tokens_in"`
	TokensOut    int64         `json:"tokens_out"`
	TokensCached int64         `json:"tokens_cached"`
}

// Prior data is untrusted. Interpolate only the fixed result vocabulary,
// never revision names, evaluator annotations or content from history.
func recallArgs(args []string, previous *evalPrevious) ([]string, error) {
	const marker = "{{ELIDA_PRIOR}}"
	var text string
	if previous != nil {
		switch previous.Status {
		case "passed", "inconclusive":
			if previous.FailureCode == "" {
				text = previous.Status
			}
		case "failed":
			switch previous.FailureCode {
			case "test_failure", "timeout", "policy_denied", "tool_error", "invalid_output", "other":
				text = "failed (" + previous.FailureCode + ")"
			}
		}
		if text == "" {
			return nil, errors.New("invalid prior verdict")
		}
	}
	result := slices.Clone(args)
	for i, arg := range result {
		if strings.Contains(arg, marker) {
			if previous == nil {
				return nil, errors.New("use --against to supply a previous verdict")
			}
			result[i] = strings.ReplaceAll(arg, marker, text)
		}
	}
	return result, nil
}

func (o evalOptions) previous(ctx context.Context, r *evalReporter) (*evalPrevious, error) {
	if o.against == "" {
		return nil, nil
	}
	view, err := r.request(ctx, o.against, nil)
	if err != nil {
		return nil, err
	}
	if view == nil || view.Outcome == nil {
		return nil, errors.New("previous evaluated execution unavailable")
	}
	a, b := view.Outcome, o.outcome
	if a.TaskID != b.TaskID || a.Agent != b.Agent || a.AgentVersion != b.AgentVersion || a.Model != b.Model || a.EvaluatorVersion != b.EvaluatorVersion || !storage.ValidOutcomeLabel(a.ConfigVersion) {
		return nil, errors.New("previous task, agent, model or evaluator version does not match")
	}
	return &evalPrevious{StartTime: view.StartTime, ExecutionID: view.ExecutionID, Revision: a.ConfigVersion, Status: a.Status, FailureCode: a.FailureCode}, nil
}

func (o evalOptions) evaluate(stderr io.Writer) (*evalResult, error) {
	ctx := context.Background()
	r, cfg, err := evalConnection(o.outcome.Agent, o.port)
	if err != nil {
		return nil, err
	}
	defer r.http.CloseIdleConnections()
	prev, err := o.previous(ctx, r)
	if err != nil {
		return nil, err
	}
	agentArgs, err := recallArgs(o.args, prev)
	if err != nil {
		return nil, err
	}
	launch := o.execution == ""
	var view *storage.OutcomeView
	if launch {
		o.execution = uuid.NewString()
		// Check reporter access before spending any model calls.
		found, readErr := r.request(ctx, o.execution, nil)
		if readErr != nil {
			return nil, readErr
		}
		if found != nil {
			return nil, errors.New("generated execution ID already exists")
		}
	} else {
		// Bind existing work to one saved instance before running the checker.
		view, err = r.wait(ctx, o.execution, o.wait)
		if err != nil {
			return nil, err
		}
		if !o.start.IsZero() && !view.StartTime.Equal(o.start) {
			return nil, errors.New("execution start time has changed")
		}
	}
	outf(stderr, "elida eval: execution %s\n", o.execution)
	reason, err := o.runCommands(cfg, launch, agentArgs, stderr)
	if err != nil {
		return nil, err
	}
	if launch {
		outln(stderr, "elida eval: waiting for the session to end and history to be saved")
		view, err = r.wait(ctx, o.execution, o.wait)
		if err != nil {
			return nil, err
		}
	}
	o.outcome.Status = "passed"
	if reason != "" {
		o.outcome.Status = "failed"
		o.outcome.FailureCode = reason
	}
	submission := evalSubmission{ExecutionID: o.execution, StartTime: view.StartTime, TaskOutcome: o.outcome}
	saved, err := r.request(ctx, o.execution, &submission)
	if err != nil {
		return nil, err
	}
	if !saved.StartTime.Equal(view.StartTime) || saved.Client != view.Client || saved.Evaluator != view.Evaluator || !reflect.DeepEqual(saved.Outcome, &o.outcome) {
		return nil, errors.New("could not confirm the recorded verdict")
	}
	return &evalResult{
		evalSubmission: submission, Previous: prev, RecallUsed: !slices.Equal(agentArgs, o.args),
		RequestCount: saved.RequestCount, TokensIn: saved.TokensIn, TokensOut: saved.TokensOut, TokensCached: saved.TokensCached,
	}, nil
}

func (o evalOptions) runCommands(cfg *config.Config, launch bool, agentArgs []string, stderr io.Writer) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), o.timeout)
	defer cancel()
	// Resolve the verifier before launching. Never take an executable or its
	// arguments from an API response, model output or historical record.
	path, err := exec.LookPath(o.check[0])
	if err != nil {
		return "", errors.New("check executable unavailable")
	}
	check := exec.CommandContext(ctx, path, o.check[1:]...) // #nosec G204 -- explicit local command supplied by the operator
	check.Env = evalEnv(cfg, true)
	if launch {
		agent, launchErr := evalClientCommand(ctx, cfg, o.outcome.Agent, agentArgs, o.execution)
		if launchErr != nil {
			return "", launchErr
		}
		agent.Stdin = os.Stdin
		if reason, runErr := runEvalProcess(ctx, agent, stderr, "tool_error"); reason != "" || runErr != nil {
			return reason, runErr
		}
	}
	return runEvalProcess(ctx, check, stderr, "test_failure")
}

func runEvalProcess(ctx context.Context, cmd *exec.Cmd, stderr io.Writer, failed string) (string, error) {
	cmd.Stdout, cmd.Stderr = stderr, stderr
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", errors.New("time limit reached, no verdict submitted")
	}
	if err == nil {
		return "", nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 {
		return failed, nil
	}
	return "", errors.New("process did not finish normally, no verdict submitted")
}
