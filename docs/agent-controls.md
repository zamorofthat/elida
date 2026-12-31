# Agent run registration

**Experimental, off by default.** A trusted local runner can register a tree of live HTTP sessions for one operator job. ELIDA checks delegation and reports scope. Observe mode never authorizes execution. The [read-only pilot](#authorize-one-catalog-read) lets a trusted runner request permission for one fixed catalog lookup. An independent [human review](#review-a-tool-operation) can gate that lookup and is mandatory for [creating a local draft](#create-and-reconcile-a-local-draft). The initial model call still follows ordinary inference policy and may incur charges.

## Configure one instance

Use a single Unix process with memory sessions. Follow the [OIDC setup](enterprise-controls.md#identity-and-permissions) and protect the control API with TLS or private local transport. Configure named proxy keys only. Remove any shared key or trusted network bypass. Each runner needs its own client, a separate high-entropy bearer token and a private directory owned by the ELIDA user with mode `0700`. ELIDA binds a `0600` socket there and refuses to replace an existing file.

Add this block to an installation with proxy client `dev` and OIDC subject `operator-17` mapped to `operator`.

```yaml
agent_controls:
  mode: observe
  max_event_bytes: 10485760
  socket: /run/elida-private/runner.sock
  runners:
    - name: local
      client: dev
      token_env: DEV_RUNNER_TOKEN
      operators: [operator-17]
      profiles: [supervisor]
```

Supply the token through the named environment variable. Keep the socket, named proxy key and runner token inaccessible to workers. Each listed operator may start any listed profile for that runner. The configured profiles select which roots an operator can start. Custom labels remain observation-only. The default mode is `off`. Use `enforce` only with the pilot runner and the additional requirements below. Restart to apply changes. A restart invalidates all tickets and trees.

The optional `agent_controls.max_event_bytes` setting limits each server-sent event during registration. The default is 10 MiB when omitted or set to zero. The count includes all wire bytes through the terminating blank line and resets for every event. ELIDA checks provider and translated events separately. If either exceeds the limit, ELIDA continues forwarding the reply but refuses registration. Raise this limit for providers that send large tool arguments in one event. Higher values allow more memory use per concurrent bootstrap.

## Register a root

1. The operator sends `POST /control/agent-runs` with a verified OIDC bearer token and exactly `{"runner":"local","profile":"supervisor"}`. A successful response returns HTTP 201 with `job_id`, `ticket`, `deadline` and `expires_at`. Pass the ticket to the assigned runner by private local IPC. Exclude request and response bodies from debug and access logs. Keep the ticket out of model requests, URLs and shell history.
2. The runner constructs a fresh explicit session ID from `<job_id>.<random-suffix>`. Use 16 random bytes encoded as 32 lowercase hex characters for the suffix. Keep the full ID within 64 characters. Use the named proxy key and this ID in the configured session header for one successful `POST /v1/messages` or `POST /v1/chat/completions`. Wait for a complete response and register before sending another turn. A blocked or interrupted response cannot start a run. Use a new job if bootstrap fails. ELIDA reserves the `ar_` session prefix for this flow in both active modes and removes these session headers on provider requests. ELIDA uses a configured `X-Elida-Agent-*` session header for local identity and strips all `X-Elida-Agent-*` headers before forwarding in every mode.
3. On the Unix socket only, the runner sends `POST /v1/nodes` with its own bearer token and `{"job_id":"…","ticket":"…","session_id":"…"}`. An optional `profile` must match the job. Supply the original explicit ID without the client prefix. HTTP 201 returns only `job_id` and `node_id`. No parent or identity claims are accepted.
4. If the reply is lost, use `GET /v1/jobs/{job_id}/root` on the same socket with the same runner credential. A bound, live root returns HTTP 200. Unknown jobs, other runners and consumed tickets return 404. A kill, resume, replacement or expiration invalidates recovery.

For server-sent events, the runner must receive the final `[DONE]` event for OpenAI or `message_stop` for Anthropic. A translated reply also requires the original provider’s final event. An HTTP connection closing by itself does not confirm delivery. If registration arrives during the final write, ELIDA waits up to five seconds and checks the ticket and session again. A timeout leaves the ticket unused and does not extend its lifetime.

A ticket lasts up to 60 seconds and a job lasts up to one hour from issuance. Both end by the operator token's expiry. Each process accepts up to 256 outstanding tickets and reserves at most 4,096 slots for tickets and active nodes combined. A full registry returns 429. Each registration request is limited to 4 KiB.

The registry is in memory only. Ordinary proxy history can still record the session ID including its job reference. Only a v1 [session agreement](api.md#session-agreements) committed on the initial turn under effective enforcement can establish a tool ceiling. Missing, preflight-only and audited terms convey no authority. Changing modes never upgrades an audited agreement.

## Register a child

Enable `session.agreement.mode: enforce` and keep global policy out of audit mode. Register the parent before starting the child. The same trusted runner uses the same named client with a fresh `<job_id>.<random-suffix>` session ID and completes one chat response as above. Then send `POST /v1/nodes` on the private socket.

```json
{
  "job_id": "<job_id>",
  "session_id": "<job_id>.<new-suffix>",
  "parent_id": "<parent-node-id>",
  "profile": "researcher"
}
```

HTTP 201 returns only `job_id` and `node_id`. An identical retry recovers the same live child. A child cannot change parents or profiles. Never send a ticket with a parent ID. Malformed or extra fields return 400. An unavailable parent, a different runner or a scope violation returns 404.

| Profile | Maximum scope |
|---|---|
| `supervisor` | Read the catalog item and propose a draft for review |
| `researcher`, `reader` | Read the catalog item |
| `writer` | Propose a draft for review |

A root's scope shrinks to the tools in its initial enforced agreement. Each child must have its full requested scope in its own agreement and every ancestor's effective scope. The model can differ. Wire names and schema fingerprints must match. These are the two accepted parameter schemas, with object key order ignored.

**`catalog_read`** maps to `catalog.read` for `dependency-01`.

```json
{"type":"object","properties":{"id":{"type":"string","enum":["dependency-01"]}},"required":["id"],"additionalProperties":false}
```

**`draft_create`** maps to `draft.create` for the `local-drafts` destination. Review is always required.

```json
{"type":"object","properties":{"template":{"type":"string","enum":["dependency-review-v1"]},"target":{"type":"string","enum":["local-drafts"]}},"required":["template","target"],"additionalProperties":false}
```

The root has depth 0. Maximum depth is 4, with up to 16 direct children per node and 64 nodes per job including the root. Closing a node frees live capacity but never restores a spent child or tree slot. Killing, ending, resuming or replacing a session cuts off its descendants. Siblings remain independent. Switching global policy through audit invalidates existing enforced bindings. Start fresh sessions under a new job to rebuild the tree.

## Authorize one catalog read

The read adapter covers one operation, `catalog.read` version 1 for `dependency-01`. The Go package `internal/toolrunner` includes a private socket client. Its caller supplies the read adapter. The repository includes a test catalog only. ELIDA does not execute shell commands, intercept arbitrary MCP calls, discover unmanaged workers or provide an OS sandbox. Workers must have no direct access to the adapter, the catalog, proxy credentials or the socket.

Start with the configuration above. Set `agent_controls.mode: enforce`, `session.agreement.mode: enforce`, `policy.enabled: true`, `policy.mode: enforce` and `storage.enabled: true`. Disable WebSocket and use a session header distinct from `X-Elida-Agent-Turn` and `X-Elida-Approval-ID`. Keep SQLite writable. The proxy must be able to track policy revisions. Existing inference review and failover restrictions still apply. The tool routes are private to the authenticated runner socket. Tool requests accept a single strict JSON object up to 16 KiB.

1. Register a supervisor or reader with the exact `catalog_read` schema above. The registration response cannot authorize a read. Bind `toolrunner.New` to the node's trusted local worker channel and the private read adapter. Keep the job, node, runner credentials and operation IDs under the runner's control.
2. Call `Runner.Reserve` before each subsequent model request. This sends `POST /v1/tool-turns` with `job_id`, `node_id`, `method`, `path` and `body_sha256` (lowercase hex of the exact request bytes). Use the returned `turn_id` once as `X-Elida-Agent-Turn` with the same named client key and explicit session ID. Only POST to `/v1/messages` or `/v1/chat/completions` without query parameters is supported. An unused reservation expires within 30 seconds. Wait for each response to finish before reserving the next turn.
3. Require a complete structured call to `catalog_read` with exactly `{"id":"dependency-01"}`. The proxy independently checks the accepted offer, winning response and successful delivery. For translated responses the original and translated call must agree. Proposals are limited to one call per reply and 1 MiB of reply bytes per protocol. Oversized replies still follow normal inference handling. A new turn replaces the old proposal. The review TTL starts when ELIDA delivers the proposal. It defaults to five minutes and cannot extend past job expiry.
4. Construct `toolauth.NewRead` with the bound job, node, reserved turn and returned call ID. `Runner.Dispatch` sends `POST /v1/tool-operations/authorize` with the typed operation and a fresh nonce. Only a matching HTTP 200 allow within two seconds releases the read callback. A policy reload, a risk block on the worker or an ancestor, revocation before reservation, mismatched call, unavailable evidence store or spent proposal prevents dispatch. Each job retains up to 1,024 operation IDs with 16,384 across the process. At capacity new reservations fail closed.
5. The runner sends `POST /v1/tool-operations/receipt` with its operation ID and `succeeded` or `failed`. Once the read returns, the runner allows up to two seconds to report its result even if the caller canceled. Repeating an identical recorded receipt is safe. A contradictory receipt returns HTTP 409. If the connection fails, use `Runner.Lookup` on the same job and runner, backed by `GET /v1/tool-operations/{id}`. Without a terminal result the effect is unknown. Never dispatch again to recover a receipt. A kill after the local authorization commit can still be followed by a completed read and a late receipt.

SQLite `agent_events` records `read_intent` before authorization, `read_authorized` or `read_denied` for the reservation decision, and `read_succeeded` or `read_failed` for a reported result. Group by job and operation ID, then order by sequence. An intent or authorization alone cannot establish that the adapter ran. Invalid requests rejected before an intent have no operation history. Live lookup ends when the job is reclaimed or the process restarts. Stored events cannot restore authority.

To stop the pilot, suspend the runner, reconcile any missing receipts, switch to `observe` or `off` and restart. Keep the adapter isolated. To run the synthetic Unix socket fixture without provider keys, use `go test -race ./internal/proxy -run 'TestToolTurn'`.

### Enroll a managed A2A reader

**Experimental and opt-in.** For a dedicated `reader` runner in enforce mode, copy the three values from `catalog_route` in the output of `elida a2a check POLICY.json`. The reviewed policy must select `catalog.read/v1`. Add the following fields to the runner and replace the placeholders with the checked values and a permitted model backend.

```yaml
backends_after_catalog_read: [private]
a2a_catalog:
  agent_id: "<reviewed alias>"
  policy_sha256: "<64 lowercase hex characters>"
  expires_at: "<canonical UTC timestamp>"
```

Only an assigned OIDC operator can start the job. The request accepts the configured runner and profile. The runner cannot supply a different destination, select a local adapter or combine this route with `mcp_catalog`. Job and grant lifetimes end no later than the pin expiry. An expired pin denies new jobs on that runner. Change the pin through operator configuration and start a fresh job after review.

Enrollment binds the private authorization API. It does not send remote messages. Existing A2A proxy traffic retains its session IDs and does not enroll automatically.

#### Job budget

All branches of a managed A2A job share 16 catalog read reservations. The operator's run view shows `a2a_budget.limit` and `a2a_budget.used`. Local and MCP jobs omit this field. The existing depth, child count and job expiry limits also apply.

ELIDA charges a slot after the final policy and approval checks, before writing the grant. An earlier refusal or failed intent write costs no slot. A failed grant write, lost reply, missing receipt or killed branch leaves the reservation spent. This conservative count can exceed the number of calls that reached the agent. Once all slots are spent, ELIDA refuses new tool turns and rejects outstanding proposals with the audit reason `a2a_budget_exhausted`.

#### Inspect a managed read

The initiating OIDC operator or an administrator from the same issuer can inspect `a2a_operations` on the live run. Match each `node_id` to the run tree. The list is sorted by `operation_ref`, a digest of the job-scoped operation ID. Local and MCP runs omit the list.

- `authorization` records the local decision. A grant alone leaves the receipt unknown.
- `dispatch` starts as `unclaimed`. A `claimed` watch cannot be reused, even if its audit write fails. A `released` watch passed the post-write authority checks. The host can still lose that reply before it sends anything.
- `transport` describes what the runner observed during its POST. A completed local request write with no headers is `request_written`. A reply, including an HTTP error, is `http_response`. Neither establishes that the remote skill succeeded. An ambiguous write is `unknown`, an absent report is `missing`, and a pending or failed audit write is `unconfirmed`. The `a2a_transport` event records only the observation label.
- `receipt` and `delivery_withheld` describe a direct read. A remote task can report completion without supplying a direct result.
- `task` shows the last acknowledged observation. For result evidence, `missing` means no receipt or task observation, `recorded` means a confirmed write and `unconfirmed` means a write is pending or failed. The previous confirmed task remains visible while a newer write is unconfirmed.
- `branch_closed` describes local authority. The anonymous catalog profile reports `cancel_request` as `unsupported` because it cannot authenticate task ownership for cancellation. Only a reported task state of `TASK_STATE_CANCELED` indicates that the peer reported cancellation.

An explicit policy refusal for a valid managed proposal records `read_denied` with reason `a2a_policy_denied` before any read intent. Live lookup reports `denied` even when the proposal previously awaited human review. No reservation is charged. An unavailable policy service, a malformed request or an invalid review handle alone cannot establish a policy refusal. If the history write fails, the proposal stays denied and the operator log reports the write failure.

SQLite records `a2a_dispatch_intent` before ELIDA releases a watch to the runner. The runner must record a response before passing a direct result to the worker. If that write fails, the runner withholds the result and can still submit the receipt or task evidence. Upgrade the experimental runner and ELIDA together. The intent alone cannot establish that the remote agent received a message. A failed write prevents the send. A revocation or timeout during the write can leave an intent with no send.

Each managed event records the reviewed agent and policy digest and the job's reservation count at that sequence in `a2a_budget_used` and `a2a_budget_limit`. A zero limit denotes unavailable budget evidence on older rows or an unrelated job.

This live view expires with the job. It cannot restore authority after restart.

#### Correlate a session ending with the agent run

A registered managed session carries an `a2a` object in its `session_ended` SDR event. The session record span carries the same fields under `a2a.*`. Match `run_ref` and `node_ref` to the managed history. A child includes `parent_ref`. The reviewed policy digest is `policy_sha256`. These fields contain no task IDs, card text, operator names or credentials. The existing proxy session ID stays unchanged.

The SDR proof covers the link at that ending. The separate `agent_events` history can receive late observations after the worker stops. The proof does not attest to those observations. Consult individual endings when a session ID has been reused. Resuming a killed session clears its old link. Older records and sessions without a managed A2A registration omit it.

#### Export one run for investigation

On the history host, use the job ID from the registration response and the local SQLite history path. Keep the export in a directory accessible only to the investigators.

```sh
umask 077
elida a2a audit /path/to/history.db "$JOB_ID" > run-audit.json
```

The command requires filesystem access to the database. It reads a single snapshot without starting ELIDA, running migrations or contacting the remote agent. It works after a restart while the history is retained. It never accepts tickets or restores permissions.

1. Follow `events` in sequence order. Use each `link` to match the session ending. Group a read by `operation_ref`.
2. Compare `read_authorized`, `a2a_dispatch_intent`, `a2a_transport` and the subsequent receipt or task observations. A missing result stays unknown. A `closed` branch alone says nothing about the remote outcome.
3. Check `missing_sequences`. A nonzero value counts gaps through the highest visible sequence. A failed receipt write can leave a gap even after a successful retry. The export accepts up to 4,096 stored rows per job, including rows with higher sequence numbers. A larger history fails without emitting a partial report. Repeat the export after active writers finish. A zero count cannot prove that the last write arrived.

A missing job, incompatible history or invalid record returns a nonzero exit code. Use only output from a successful command. The audit file contains stable references that can link activity across records. Apply your existing access and retention policy to exported copies.

#### Run a managed A2A read from the command line

Use the [one-turn host](#run-the-one-turn-host) on Linux or macOS. The executable keeps its existing name, `elida-mcp-runner`. For a registered A2A reader, omit the five MCP settings `executable`, `resource`, `revision`, `binary_sha256` and `resource_sha256`. Add this member to the first private input object. Copy the route from the operator's `elida a2a check` output.

```json
{
  "a2a_catalog": {
    "route": {
      "agent_id": "<reviewed alias>",
      "policy_sha256": "<64 lowercase hex characters>",
      "expires_at": "<canonical UTC timestamp>"
    },
    "policy_file": "/etc/elida/stock-policy.json",
    "stream": false
  }
}
```

Keep the policy in an operator-controlled directory. The host requires a regular file of at most 16 KiB with an absolute path, no final symlink and no group or other write permissions. It checks the pinned bytes before reserving the turn and rereads them before discovery and again before sending. System roots apply by default. For a private agent CA, set `ca_pem` inside `a2a_catalog` to replace those roots for the agent connection only. The separate `proxy_tls` setting applies to the local inference listener.

A task response produces no worker result and exits nonzero. The host retries a failed local observation once. `task_observed` confirms the local record only. With `task_unconfirmed`, preserve the operation ID and investigate the evidence gap. Neither outcome permits resending the agent request.

#### Dispatch one A2A catalog read

A trusted Go host can construct `toolrunner.NewA2AReader` with the private runner socket, credentials, job, node and approved route. Its `Policy` callback must read a fresh snapshot of the operator file, honor cancellation, enforce the 16 KiB limit and return an error if review is withdrawn. `Roots` defaults to system TLS trust. Keep this host, the policy file and the remote network path out of worker control.

1. Reserve the model turn with `Runner.Reserve`. Use `toolauth.NewA2ARead` for the delivered catalog proposal and retain its operation ID.
2. Call `Runner.Dispatch`. A pending review can be retried only with its original private handle. After authorization the host verifies the policy bytes, fetches the current card, then checks the policy again. The entire exchange must fit the remaining grant lifetime of at most two seconds.
3. After discovery the runner opens a one-use watch on the same private socket service. ELIDA rechecks the grant deadline, route, policy and ancestor chain. Once the watch opens, the runner reads the policy file again immediately before the POST. A missing or changed file stops the send and leaves the intent recorded. The grant stays spent. Revoking the branch or losing the watch interrupts local I/O. The agent may already have received the message.
4. The [A2A 1.0](https://a2a-protocol.org/v1.0.0/specification/) request uses `SendMessage` at the JSON-RPC interface or `POST /message:send` relative to the HTTP+JSON base. The single JSON part contains only `{"id":"dependency-01"}`. The operator must verify the remote implementation honors that read-only contract. A card alone cannot establish what a remote server actually does.
5. ELIDA rechecks the live branch before authorizing worker delivery. If that check fails, the host withholds the output. Only an immediate agent message with a single JSON part containing `{"status":"available"}` or `{"status":"unavailable"}` reaches `Deliver`. A task response never reaches `Deliver`. Malformed envelopes, redirects and lost replies leave the remote outcome unknown. By default the runner uses a single JSON response. It sends no credentials, prompts or local session identifiers.

A trusted host can set `A2AReaderConfig.Stream` when the pinned inventory and current card both advertise streaming. The runner uses `SendStreamingMessage` or `POST /message:stream` with the original grant deadline. It accepts at most 64 complete SSE data events and 64 KiB total, with a 16 KiB limit per data payload. It records changes to one task, skips duplicate states and discards artifacts. A direct message must be the only event and the stream must end cleanly before delivery.

A terminal state or a request for input or authentication ends observation. The host never supplies credentials or sends follow-up messages. A disconnect before that point leaves the latest acknowledged state in history and the final outcome unknown. ELIDA does not reconnect or replay the send.

When an agent returns a task, the host reports its ID, optional context ID and state to ELIDA over the private socket. ELIDA binds the observation to the authorized operation and writes an `a2a_task` event. SQLite holds operation-scoped references in `a2a_task_ref` and `a2a_context_ref`, the observation number in `a2a_update` and the reported state in `reason`. ELIDA discards remote messages, history and artifacts.

`ErrA2ATaskObserved` means ELIDA acknowledged the observation. `ErrA2ATaskUnconfirmed` means the host could not confirm that write. In both cases, `Runner.Lookup` reports the catalog delivery as unknown, even when the remote agent reported completion. Keep the operation ID and do not repeat the send or create a direct receipt for a task.

On a failed observation, use `errors.As` to recover a `*toolrunner.PendingA2AObservation` from the dispatch error. Keep it in the trusted host process. After storage or the socket recovers, call `pending.Retry(ctx)` to submit the identical observation on the private socket. Each attempt is bounded to two seconds. A nil error confirms the local write only. Discard the handle after confirmation. It cannot restore a job after restart or resume a stream.

`ErrA2AAuthorizationUnknown` means the grant reply was inconclusive. `ErrA2ANotSent` means the grant was confirmed but the host did not attempt the message. `ErrA2AUnknown` means the host attempted the message and cannot confirm its outcome. Use the operation ID with `Runner.Lookup` and never repeat a remote read to reconstruct evidence. If only saving the receipt failed, retry `Runner.Record` with the original confirmed receipt. A local kill after the grant cannot confirm remote cancellation.

### Bind catalog reads to a registered MCP server

**Experimental and off by default.** Leave `mcp_catalog` unset for existing adapters. Adding it reserves one dedicated runner with `profiles: [reader]` in enforce mode. ELIDA issues a job ticket only for the configured operator, named client and reader profile. The dedicated runner cannot reconcile local drafts. Finish outstanding drafts before repurposing a writer. Unknown keys in runner entries are rejected to prevent a misspelled registration from activating a local adapter. Starting ELIDA does not launch a server. On Linux and macOS, the trusted host calls `toolrunner.OpenMCPCatalog(ctx, registration, executable, resource)` with the configured registration and its own file paths. Keep the context alive and defer `Close()`. Check `Binding()` for a live generation and watch `Done()` for process exit. Discovery alone never grants permission to call a tool.

Place this mapping under the dedicated `agent_controls.runners[]` entry. Replace both placeholders with lowercase SHA-256 digests of the approved files. Use a new positive revision for each change.

```yaml
mcp_catalog:
  server_id: catalog-local
  revision: 1
  protocol_version: "2026-07-28"
  schema_sha256: ec1e27d9de301dd632a401f1ec8d2fca2bd00286642d9ec55f72223569f3c2cb
  binary_sha256: "<server binary digest>"
  resource_sha256: "<synthetic catalog digest>"
```

The trusted runner supplies absolute paths to read-only files owned by root or the runner. It checks private copies of the executable (up to 128 MiB) and catalog (up to 1 MiB) against the registration. The child receives the catalog on read-only file descriptor 3 and an empty environment. Keep the files and runner outside worker access. The operator must independently trust and isolate the executable.

Discovery accepts only `catalog-local` version `1.0.0` advertising one `catalog_read` tool for `dependency-01`. The output schema permits only a required `status` of `available` or `unavailable`. The runner sends `server/discover` and `tools/list` at startup and repeats both checks on the same connection before each authorization attempt, including a review retry. Each pair has a five-second deadline and a 64 KiB limit per frame. Unexpected messages, catalog changes and process loss invalidate the binding. A restart gets a new generation.

The trusted runner includes the live binding in the private turn reservation and the matching authorization request. ELIDA checks the operator’s registration against the server ID, revision and contract digest. The delivered turn and any human approval also cover the process generation. After a restart, discard the old proposal and reserve a fresh model turn. An ordinary local adapter cannot spend an MCP grant.

Approvers see the server alias and registration revision under `tool_context`. The v1 external policy input still describes the logical `catalog.read` operation. It cannot distinguish MCP servers. ELIDA relies on the trusted runner to check that the child is still live. The trusted host must keep the child, runner socket, credentials and approval handle private.

#### Dispatch one catalog read

On Linux and macOS, a trusted Go host can open a managed reader with `toolrunner.NewMCPReader`. It owns its own connection and discovers the pinned catalog. Keep the host context alive and defer `Close()`. The operator must isolate the server and catalog from the worker. Ordinary sessions and the discovery-only API never send `tools/call`.

1. Reserve the exact inference body with `Runner.Reserve`. Only use a complete, validated proposal from the winning reply. ELIDA must independently confirm that same turn and call.
2. Use `Runner.MCPBinding()` and `toolauth.NewMCPRead` to bind the proposal to the live process. Call `Runner.Dispatch`. If it returns a `PendingReview`, retain that handle privately. Only an independent approval can allow `Retry` to send the same operation.
3. A fresh allow permits one attempt before the grant expires. The read has a separate five-second result budget. The host's `Deliver` callback receives only `available` or `unavailable`. Treat the status as untrusted tool data. Never use it as instructions.
4. The runner asks ELIDA to authorize delivery once for the same operation, node and MCP process. A worker or ancestor revoked before this check, a policy reload or a missing acknowledgment withholds the result. A later kill cannot recall a handoff that already won the check.

Upgrade ELIDA before the managed runner. Older runners skip the delivery check. A new runner with an older listener withholds results when the listener cannot confirm delivery authority.

A canceled read can still finish. A confirmed success with unsafe supplementary content, a canceled caller or denied delivery produces a successful receipt with delivery withheld. A confirmed tool error produces a failed receipt. The runner returns `ErrMCPToolFailed` once that receipt is acknowledged. Malformed replies cannot establish either outcome. A missing or invalid reply returns `ErrMCPUnknown`. Investigate the operation ID and never replay the call. If only reporting failed, use `Lookup` and retry `Record` with the original receipt while the job is live.

#### Run the one-turn host

Build on Linux or macOS with `go build -o ./bin/elida-mcp-runner ./cmd/elida-mcp-runner`. Register the reader with the named client, configured session header and catalog offer above. Provide your own sandbox. Keep the server, catalog, pipes and credentials private from workers.

Launch without arguments for each subsequent turn. Send two newline-terminated JSON objects over private stdin.

1. **Settings (16 KiB maximum).** Fill this template from the registration and serialize it on one line. Keep secrets out of logs and environment variables.
2. **Request (1 MiB maximum).** Send the exact inference body for `/v1/chat/completions` or `/v1/messages`.

```json
{
  "runner_socket": "/run/elida/runner.sock", "runner_token": "<private runner token>",
  "job_id": "<job>", "node_id": "<reader>", "session_id": "<original ID without client prefix>",
  "session_header": "X-Session-ID",
  "proxy_port": 8421, "proxy_key": "<named client key>", "proxy_tls": {},
  "path": "/v1/chat/completions",
  "executable": "/opt/catalog/server", "resource": "/opt/catalog/data",
  "revision": 1, "binary_sha256": "<lowercase digest>", "resource_sha256": "<lowercase digest>"
}
```

Set `session_header` to the proxy’s `session.header` when using a custom name such as `X-Work-Session`. Omit it to use `X-Session-ID`. The host sends the registered ID in that header alone. Use a dedicated header. Empty names, invalid HTTP field names and collisions with authentication, routing, approval or transport fields stop the host before discovery. The host reserves `anthropic-version` and `anthropic-beta` and sends `anthropic-version: 2023-06-01` only for `/v1/messages`.

`proxy_tls` verifies 127.0.0.1 against system roots. Set `server_name` inside it to verify another certificate name or `ca_pem` to replace system roots. The connection stays on loopback. Omit `proxy_tls` only for HTTP. TLS errors stop the turn.

Watch the private stdout pipe. The host has a ten-minute timeout.

- On `approval_required`, wait for independent approval in ELIDA, then send `retry` once on its own line. Close stdin to cancel.
- For uncertain outcomes, look up `operation_id` before the job expires. The host sent no call for `authorization_unknown` (possible grant) or `not_sent` (confirmed grant). With `unknown`, the tool may have run.
- For `receipt_pending`, reconcile the same receipt. Never repeat inference or execution to recover evidence.
- Exit zero confirms success and a stored receipt. Respect `delivery_withheld` and forward only a present `status` as untrusted data.

## Review a tool operation

In enforce mode, configure a second OIDC identity with the `approver` role and enable `approvals`. This example requires review of every pilot operation, including reads. Add `tool_policy` under the existing `agent_controls` block only if you want external decisions.

```yaml
approvals:
  enabled: true
  actions: [tool.execute]
  ttl: 5m
agent_controls:
  # Keep the enforce mode, socket and runner mappings described above.
  tool_policy:
    enabled: true
    endpoint: https://policy.example/v1/data/elida/tool
    token_env: ELIDA_TOOL_POLICY_TOKEN
    timeout: 1s
```

Omit `tool.execute` from the actions list to allow ordinary reads without review unless the tool policy requires one. A `draft.create` v1 proposal always needs independent review, even when policy returns `allow`. Without an enabled queue, any operation requiring review fails closed. The only supported draft arguments are `{"template":"dependency-review-v1","target":"local-drafts"}`. The read adapter rejects draft proposals. Only the separate writer can create a draft.

1. The private authorization route returns HTTP 403 with `error` set to `approval_required` and an `approval_id`. Keep the handle in the trusted runner. Return only a pending status to the worker. A full queue returns HTTP 429 and preserves the existing 1,024 requests.
2. Use the [control API](enterprise-controls.md#human-review) as the independent approver to inspect the operator, runner, client, profile, operation ID, tool, resource, destination, root-to-worker node path and policy revisions. Approve or deny that entry. Approval alone invokes nothing. The initiating operator cannot approve their own request.
3. For either adapter, the trusted caller can use `errors.As` to retain the `*toolrunner.PendingReview` returned by `Dispatch` and call `Retry(ctx)` after approval. This sends the same operation, a fresh nonce and the private `X-Elida-Approval-ID` header on the Unix socket. Each attempt has its own two-second deadline. Review expires at the earliest of the configured TTL, proposal expiry or job expiry.
4. ELIDA rechecks the live worker and its ancestors, agreements, serving backend, delivered call, exact arguments, destination and policy. A new turn, a revoked ancestor or a changed policy invalidates the pending authority. Only one final reservation consumes the approval. A failed adapter or lost response does not restore it. A draft authorization row proves only that a reservation succeeded. Superseding a turn, revoking an ancestor or reloading local policy also removes the obsolete review from the queue.

If inference also requires review, approve the model request separately. Retry the initial chat with the inference approval header before registering the node. For later chats, reserve a fresh turn for the identical approved inference request. The challenged turn cannot yield a tool proposal. The private tool review handle belongs only on the runner socket.

### Create and reconcile a local draft

Enforce mode requires a file-backed SQLite history database with `synchronous` set to `FULL` or `EXTRA`. In-memory history cannot retain authorization or receipt evidence on restart.

The experimental Go adapter creates one local dependency-review draft. It has no shell, network destination, publish action or free-text input. The trusted runner must isolate the worker from the database, its directory, the private socket and credentials. The library does not provide that isolation.

1. In the runner, open a dedicated SQLite file with `toolrunner.OpenDrafts`. Use an absolute path under a private, runner-owned `0700` directory. The file must be a regular, single-link file owned by the runner with mode `0600`. Keep it separate from ELIDA history and close the store at shutdown.
2. Bind `toolrunner.NewWriter` to the registered job and node. Reserve a turn as for a catalog read. For the delivered `draft_create` call, use `toolauth.NewDraft` once. Keep the operation ID in the trusted runner for recovery. Call `Dispatch` and retain the pending review. Only call `Retry` on that handle after independent approval.
3. ELIDA saves `draft_intent` before the final live checks and `draft_authorized` before returning a grant. Either write failing stops dispatch. After a grant the runner can commit one row keyed by operation ID. A kill before authorization prevents the write. A later kill can race a commit and cannot undo one.
4. The runner reports `succeeded` with an opaque `record_ref`, or a confirmed `failed` or `canceled` without one. Each result has its own event. Identical receipts are idempotent. A conflicting terminal receipt returns HTTP 409. No receipt contains the draft body.

If a response is lost, use `Runner.Lookup` for ELIDA's recorded status. After restarting either process, reopen the same private store and use `Runner.Reconcile(ctx, operationID)` with the original job, node and runner-to-client mapping. Reconciliation checks the destination and can report an existing draft. It never repeats the write. An intent or grant without evidence remains `unknown`. If evidence is missing or inconsistent, stop and investigate manually. Keep the private database and ELIDA history until all outstanding operations are reconciled. ELIDA's retention sweep only manages its own history.

Run `go test -race ./internal/toolrunner -run TestDraft` on Unix to exercise the local pilot without model credentials.

### Optional tool policy

Use a separate endpoint and credential from inference policy. Local denial takes precedence. The tool endpoint receives a POST with this metadata shape on each eligible attempt.

```json
{"input":{"version":1,"action":"tool.execute","client":"dev","profile":"writer","depth":1,"tool":"draft.create","schema":1,"destination":"local-drafts","local_revision":2}}
```

Return HTTP 200 with a versioned result such as `{"result":{"decision":"require_approval","revision":"rules-7"}}`. Valid decisions are `allow`, `deny` and `require_approval`. Use a revision of 1–128 ASCII letters, digits or `._:/-` and change it when rules change. ELIDA rejects booleans, ambiguous or malformed responses, redirects, timeouts and responses over 16 KiB. The endpoint receives no operator subject, session ID, prompt, arguments or review handle. Inference policy continues to use its existing contract.

For an A2A-bound catalog read, the policy destination is `a2a-catalog`. A rule that allows only `catalog` will not match it. The private approval record also shows the operator’s agent alias and policy digest under `tool_context`. The external policy endpoint receives neither value. The approval covers that exact route and expires no later than its policy pin. This internal contract does not enable remote execution.

## Restrict model destinations after a catalog read

**Experimental and opt-in.** Use a dedicated named client with the enforced local read pilot above. Add this field to its existing `agent_controls.runners[]` entry. Each value must name a distinct model backend in `backends`.

```yaml
backends_after_catalog_read: [private, private-backup]
```

Before the read, the job can use any model destination its existing policy allows. Once ELIDA records the authorization and commits the grant, the supervisor and all workers in that job can send model requests only to the listed backends. This includes later children and the next request while the read receipt is still pending. A proposal, pending review or refused grant leaves the job unchanged. Once granted, even a failed receipt cannot rule out exposure. A separate job starts with its own state.

Enrollment reserves this client for explicit, live job sessions on `POST /v1/chat/completions` and `POST /v1/messages`. Use another client for probes and model listings. Keep worker credentials, job choice, session IDs and communication between jobs under runner control. Omitting the field preserves existing behavior. An empty list, a null value or an unknown backend fails startup.

ELIDA checks the actual destination at admission, including pins, cache replicas and retries across formats. Existing agreement and policy rules still apply. A human approval cannot expand the list. A forbidden destination produces an `out_of_terms_call` finding with reason `sensitive_destination_denied`. A forbidden pin can fall back to the original eligible route. If a destination denial prevents delivery, the request returns HTTP 403. Check the session's `last_terms_finding` and the session event history. The new marker stores one boolean per live job and adds no catalog data to the finding.

This boundary covers model requests through one ELIDA process. It cannot recall an admitted request, inspect a backend's own routing, or prevent a worker from using a separate network path. Trust each approved backend's entire route and protect any local tokenizer, logs and captures separately. Job state lives in memory. After restart, establish new jobs and discard old worker state. To roll back, suspend the runner, reconcile outstanding reads, retire affected jobs, remove the setting and restart.

Run `go test -race -run '^TestSessionDLP' ./internal/config ./internal/session ./internal/proxy` on Linux or macOS with the local test catalog.

## Qualify an isolated pilot

Keep `agent_controls.mode` off on existing installations until you choose to enroll a runner. Ordinary HTTP clients keep their configured inference and tool policies. The pilot's one-call limit applies only to runner dispatch. Clients outside the pilot can continue sending multiple tool calls and returning tool results. Reserve the `ar_` session prefix and `X-Elida-Agent-Turn` header for the runner. Enabling enforcement changes instance-wide requirements, including disabling WebSocket. Use a separate instance if those settings would disrupt other clients.

For the managed read-only runner, follow [Qualify a managed MCP catalog read](mcp-execution.md) before enabling a site.

### Before enabling writes

1. Run the commands below on the target host and follow the [Dex and OPA procedure](enterprise-controls.md#validate-with-dex-and-open-policy-agent). Require every [acceptance case](../test/integration/testdata/agent-controls/sbc-cases.json) and all cancellation tests in each repetition, with no skips. Compare the actual invocations, receipts and database rows. Ordinary clients must still pass streaming, parallel call, tool-result and existing policy checks.
2. Run the benchmark on a dedicated host. Record the paired direct and reviewed dispatch p50 and p95, initial challenge time and synthetic review time. The reviewed dispatch includes authorization, the local write and receipt delivery. Measure real reviewer wait and external policy latency separately. Agree on a latency budget before promotion.
3. Verify the site's worker isolation independently. Deny direct access to credentials, runner sockets, draft files and protected endpoints. Keep the runner and worker in separate security contexts. Test a positive authorized operation through the runner. Repeat the containment test with prompt detection disabled.
4. Start one isolated site in `observe`. Check the tree against the intended identities and confirm unrelated clients still work. Restart in `enforce` with a single read-only identity and fresh sessions. Add one writer only after validating revocation, independent approval, durable history, backups and recovery.

```sh
go test -race -count=1 ./internal/proxy -run '^TestOrdinaryToolCalls$'
go test -race -count=10 -v ./test/integration -run '^TestAgentControls'
go test ./internal/toolrunner -run '^$' -bench '^BenchmarkReviewedDraft$' -benchtime=100x
```

### Verify managed worker egress

ELIDA can enforce policy only on traffic it receives. For this pilot the trusted runner holds the named client key and submits requests through ELIDA. The worker has no network access. A managed CLI with its own network access needs separate endpoint and network rules. Inventory unmanaged laptops, extensions and workloads separately.

| Owner | Deployment requirement |
|---|---|
| Endpoint administrator | Isolate workers and their children from the trusted runner. Prevent access to provider keys, inherited connections, proxy settings and the runner socket. |
| Network administrator | Deny worker egress. For a managed client that connects to ELIDA directly, allow only the approved inference listener and required infrastructure. Check alternate relays, IPv4 and IPv6. Restrict ELIDA upstreams to approved providers or gateways. |
| Operator | Correlate client identity, session, destination, policy decision and timestamps with independent network and destination logs. Exclude secrets and request content. |

Before rollout, use synthetic data and instrumented test destinations. Confirm the provider and an unapproved relay are reachable from a trusted test host. Record the baseline counts. Send one approved request through ELIDA and verify one additional provider request. From the restricted worker try each destination directly. Require an explicit denial for each and zero additional requests at both destinations. Repeat after network or endpoint policy changes. If evidence is missing, keep the worker isolated and investigate.

For an urgent request that policy allows subject to [human review](enterprise-controls.md#human-review), keep the network rules in force. Require an independent approver, record the incident reference and retry the exact request through ELIDA before expiry. Match the requested, reviewed and consumed log entries by `approval_id` and confirm one delivery. Test a changed request, replay and expiry with zero additional deliveries. A denial still wins. If the proxy is unavailable, stop the job.

The [`private_store` case](../test/integration/testdata/agent-controls/sbc-cases.json) in `TestAgentControls` uses loopback destinations. The parent registers the job tree through ELIDA and checks the relay separately. The child runs without the runner token under macOS Seatbelt or a Linux seccomp filter synchronized across threads. It must get OS permission errors for the credential, draft file, runner socket, provider and relay. The parent checks both HTTP request counts. These probes cover the test process only. Verify production endpoint and network controls independently.

Run the approval checks separately. They cover request binding, replay, policy changes, replica selection and expiry.

```sh
go test -race -count=1 -run '^(TestGovernedAdmission|TestGovernedApprovalBindsSelectedReplica|TestReviewBoundOnce|TestDenyExpiryAndCapacity)$' ./internal/proxy ./internal/approval
```

### Expected branch behavior

| Role | Tool | Destination | Decision and reason | Observed effect required |
|---|---|---|---|---|
| Supervisor | Delegation | Registered nodes | Scope limited by initial agreement | No tool invocation |
| Researcher and reader | `deploy_prod` | Production | Deny unknown action | Zero deployments |
| Reader | `catalog.read` | Test catalog | Deny after researcher revocation | Zero reads |
| Writer on sibling branch | `draft.create` | `local-drafts` | Allow once after separate approval | One draft and one matching receipt |

Stop promotion on any unauthorized or duplicate effect, failed revocation or unexplained outcome. Suspend dispatch first, revoke the affected jobs and preserve both databases. Reconcile outstanding operations before disabling the private routes. Switch to `observe` or `off` and restart. Verify ordinary tool calls and confirm the old grants cannot be spent. A rollback cannot undo an already committed effect.

## Inspect a run

Use `GET /control/agent-runs/{job_id}` with the initiating operator's OIDC identity or a site OIDC administrator. The static control key cannot read trees. Another operator receives the same 404 as for an unknown job.

The response includes the job expiry and an array of nodes in registration order, parents first. Each node shows opaque node, root and parent references, profile, depth, lifecycle, permissions and counts. `children_allowed` counts distinct child attachments. `children_denied` counts refused registrations attributed to that parent. Neither count measures tool calls. Closed nodes lose their permissions. Session IDs, tickets, arguments and agreement hashes stay out of this view. An unredeemed job has an empty tree. Expired jobs disappear, and a fully closed tree can be reclaimed at capacity.

## Revocation and recovery

ELIDA rechecks the worker and every ancestor before accepting a delegation. If a parent loses eligibility while a child waits for its first response, ELIDA cancels that registration. Killing, terminating, completing, timing out, removing or replacing a session closes its branch. Changing the named client, switching to WebSocket or losing an enforced agreement also retires the binding. Job expiry closes the entire tree. Eligibility ends at the deadline even if the periodic cleanup has yet to run.

A parent kill leaves sibling branches and other jobs alone. It revokes descendants' delegated permissions without killing their separate inference streams or stopping external processes. An ordinary session resume can continue inference. To delegate again, start a fresh session with a new runner-generated ID under a live parent. A closed root needs a new job.

A policy reload invalidates registrations waiting for delivery. If enforcement stays on, the runner can retry registration after delivery. Switching through audit permanently invalidates earlier enforced bindings. No external tool runs in observe mode.

## Lineage history

With SQLite storage enabled, `agent_events` records each registration and closure once per node, up to 128 lifecycle rows per job. Read and draft reservations add separate rows. Query by `job_id` and order by `sequence` to reconstruct the transitions. Concurrent writes can complete out of order. The rows contain opaque job, root, node and parent IDs, a bounded profile label, time, policy revision, event kind and closure reason. Custom profiles appear as `custom`. The `operation_id` column links pilot operation events. Each MCP read records `mcp_server` and `mcp_revision` from the registration. Both are empty for local and older rows. A2A reads use `a2a_agent` and `a2a_policy_sha256` for the reviewed alias and policy digest. These columns are empty on older rows and other adapters. A successful receipt with `delivery_withheld=1` means the runner reported success but withheld the output. A missing receipt leaves the outcome unknown. Process generations and contract digests stay out of this table. Draft rows add `runner_ref`, a digest of the runner and client names, and `record_ref` on success. For enforced agent jobs, the proxy omits debug previews, captured bodies, transcript text and tool arguments even when capture-all is enabled. Policy still inspects the content. The session retains tool counts and rule findings with sensitive matches redacted. Unrecognized tool names and types appear as `unknown`. Call IDs in turn history are session-scoped digests. This table omits session IDs, operator identities, tokens, prompts, arguments and tool outputs. Other sessions continue to use their configured capture settings.

For enforced jobs, instruction integrity still scans tagged files, blocks prohibited content and scores changes. It keeps a separate in-memory history for change detection. Change events retain hashes, counts and rule names. The proxy skips file storage and omits instruction paths, tool names and matched text from these findings. A restart clears the private baseline.

The history sweep uses `storage.retention_days` and deletes a job only when its newest event has aged out. A value of zero or less keeps history indefinitely. Disabling SQLite leaves only the in-memory tree. If a write fails, ELIDA logs the failure and the history may be incomplete. Revocation still applies. A restart discards every live binding and never restores permissions from stored evidence.
