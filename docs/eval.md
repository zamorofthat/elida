# Task verification with `elida eval`

A model can return a patch successfully while the build still fails. This experimental command runs a separate build or test program and records its result for one ended proxy session.

## Local setup

After [installing the CLI and your coding tool](install.md#connect-claude-code-or-codex), you can enable evaluation on a development machine with the following command.

```sh
elida setup --eval
```

This option enables proxy and control authentication. It adds named proxy keys for Claude Code and Codex, an administrator key if needed, and a separate `eval` reporter for each client in the private configuration. Existing keys are preserved. The dashboard needs the control key to read protected data.

The service restarts when the configuration changes. With `--no-start`, the changes take effect after a manual restart. Plain `elida setup` leaves the reporting settings alone.

Local evaluation requires a loopback HTTP proxy, a loopback control listener, SQLite history and the default `X-Session-ID` header. Processes running under the same account can read the same files. A trusted verifier and its fixtures belong outside the workspace the coding tool can edit. CI can isolate verification in a separate worker.

## Example for a Go package

In this example, `CODEX_VERSION` identifies the installed version and `MODEL` identifies the actual model. The flags before `codex` describe the attempt. The flags after it control the tool itself, including model selection.

```sh
umask 077
elida eval --task parser --agent-version "$CODEX_VERSION" --model "$MODEL" \
  --revision r1 --evaluator-version parser-tests-v1 \
  codex exec --model "$MODEL" 'Fix the parser tests' \
  -- go test -count=1 ./parser > first.json
```

The first standalone `--` after the tool name separates the tool's arguments from the verifier and its arguments. ELIDA passes both lists directly. For comparable results, the task ID, initial workspace and acceptance test stay the same. A changed test calls for a new evaluator version.

### Output and exit codes

Stdout contains one JSON result with the execution ID, start time, labels, verdict, request count and token totals. By default both child processes write to local stderr. Their output can be sensitive. The submission contains the execution reference, verdict, labels and any explicit diagnostic or correction. Normal proxy capture settings still apply.

| Exit | Meaning |
|---|---|
| 0 | The tool and the check succeeded. The reporter confirmed the passing outcome. |
| 1 | The reporter confirmed a failure. A nonzero tool exit records `tool_error` and skips the check. A nonzero check exit records `test_failure`. |
| 2 | No confirmed verdict. A transport failure after submission may leave a saved verdict. The diagnostic goes to stderr. |

The default `--timeout` is 30 minutes for both processes combined. The reporter waits up to six more minutes for session expiry and history storage. The `--wait` option adjusts that window for the configured idle timeout and cleanup sweep. Reporters cannot close active sessions. A missing executable, interrupted process, timeout, unavailable history or detected failover prevents a normal verdict.

## Comparison with an earlier attempt

The first run's private JSON file contains the execution ID even after exit 1. The following example starts from the same clean workspace and uses the same acceptance test.

```sh
previous=$(jq -er .execution_id first.json) || exit 2
elida eval --task parser --agent-version "$CODEX_VERSION" --model "$MODEL" \
  --revision r2 --evaluator-version parser-tests-v1 --against "$previous" \
  codex exec --model "$MODEL" 'Fix the parser tests. Earlier check result was {{ELIDA_PRIOR}}.' \
  -- go test -count=1 ./parser > second.json
```

ELIDA checks that the reporter, task, tool, tool version, model and evaluator version match. With `--against` alone, only the operator sees the previous result. The optional `{{ELIDA_PRIOR}}` placeholder in a tool argument shares a fixed verdict such as `failed (test_failure)`. The substitution excludes prior text, model replies, IDs and commands. The verifier receives its original arguments.

The JSON includes `previous` and `recall_used`. The latter records whether ELIDA filled a placeholder. It cannot establish that a model acted on the information. The comparison link stays in the private JSON unless the verifier explicitly records a correction.

**Feedback remains experimental.** In a small local pilot, including the verdict lost one of three cases and improved none. In a separate study, [neither diagnostics nor prior actions changed which Go edits the model selected](../benchmarks/agent-outcomes/local-evaluation.md#balanced-confirmation). A single pair is insufficient for a recommendation or canary. The [paired comparison API](api.md#paired-comparisons) supports independent tasks and multiple repeats.

## Verifier diagnostics and corrections

With `--diagnostics`, a trusted wrapper around the tests can report why a check failed or what change it verified on a passing retry. The wrapper owns stdout. It emits a single code of at most 64 bytes including an optional line ending. Test logs belong on local stderr. ELIDA discards invalid output and exits 2 without submitting it.

| Verifier exit | Stdout | Result |
|---|---|---|
| 1 | One diagnostic from the table below | A failed check with `failure_code=test_failure` and a diagnostic |
| 0 | `passed` | A pass without a claim about the fix |
| 0 | One matching action from the table below | A pass linked to the failed execution supplied by `--against` |

| Diagnostic | Allowed actions |
|---|---|
| `boundary_error` | `adjust_bounds`, `handle_empty` |
| `invalid_input` | `validate_input`, `reject_malformed` |
| `order_error` | `preserve_order`, `sort_values` |
| `duplicate_error` | `deduplicate`, `retain_duplicates` |
| `case_error` | `normalize_case`, `preserve_case` |
| `unit_error` | `convert_units`, `correct_rounding` |
| `state_error` | `reset_state`, `copy_before_mutation` |

For example, a verifier can isolate an empty-input failure with a specific test, then check that a later edit handles empty input and passes the full suite. A passing suite alone warrants only `passed`. The verifier must derive the code independently. Forwarding agent output or the contents of a file under agent control can mislabel the evidence. An infrastructure failure calls for a different exit code such as 2.

The following example assumes the initial evaluation used `--diagnostics` and a trusted `check-parser` wrapper that returned `boundary_error`. A new attempt can receive the diagnosis.

```sh
failed=$(jq -er 'select(.diagnostic == "boundary_error") | .execution_id' first.json) || exit 2
elida eval --diagnostics --against "$failed" --task parser \
  --agent-version "$CODEX_VERSION" --model "$MODEL" --revision r2 \
  --evaluator-version parser-tests-v1 \
  codex exec --model "$MODEL" 'Fix the parser. Prior issue was {{ELIDA_DIAGNOSTIC}}.' \
  -- /opt/checks/check-parser > retry.json
```

If the wrapper confirms `handle_empty` and exits 0, the recorded correction refers to the original failure by ID and start time. A later attempt can reference the **passing** execution to receive the action.

```sh
fixed=$(jq -er 'select(.correction != null) | .execution_id' retry.json) || exit 2
elida eval --against "$fixed" --task parser \
  --agent-version "$CODEX_VERSION" --model "$MODEL" --revision r3 \
  --evaluator-version parser-tests-v1 \
  codex exec --model "$MODEL" 'Fix the parser. Previous fix was {{ELIDA_CORRECTION}}.' \
  -- /opt/checks/check-parser > replay.json
```

Recall checks the original failure again before launch. Missing history, a changed timestamp, an incompatible action or mismatched scope stops the run. Only the selected fixed code reaches the tool. The operator selects the previous execution explicitly. There is no automatic search, prompt change or execution of earlier commands. A correction is a verifier observation about one run. It gives no guarantee that repeating the change will help.

## CI with an existing execution

A verification worker needs the work product, its unique unprefixed session ID and a [scoped reporter key](api.md#task-outcomes-experimental-opt-in) in `ELIDA_CI_REPORTER_KEY`. With `--port`, the CLI connects to the loopback control port without reading the ELIDA home or administrator configuration.

```sh
elida eval --port 9421 --execution "$EXECUTION_ID" \
  --task parser --model "$MODEL" --agent-version "$AGENT_VERSION" \
  --revision "$GITHUB_SHA" --evaluator-version parser-tests-v1 \
  codex -- go test -count=1 ./parser
```

This mode runs only the verifier. The optional `--start-time` flag pins the original RFC3339 timestamp for delayed jobs. ELIDA reads the saved session before starting the verifier and submits with that exact timestamp. It refuses an existing verdict. Each attempt needs a unique execution ID. The worker is responsible for the run labels and actual model identity. The CLI filters known credentials from child environments but provides no process sandbox.
