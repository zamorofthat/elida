# Agent run registration

**Experimental, off by default.** A trusted local runner can register a tree of live HTTP sessions for one operator job. ELIDA checks delegation and reports scope. This feature cannot authorize or execute tools. The initial model call still follows ordinary inference policy and may incur charges.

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

Supply the token through the named environment variable. Keep the socket, named proxy key and runner token inaccessible to workers. Each listed operator may start any listed profile for that runner. The configured profiles select which roots an operator can start. Custom labels remain observation-only. The default mode is `off`. Selecting `enforce` fails startup. Restart to apply changes. A restart invalidates all tickets and trees.

The optional `agent_controls.max_event_bytes` setting limits each server-sent event during registration. The default is 10 MiB when omitted or set to zero. The count includes all wire bytes through the terminating blank line and resets for every event. ELIDA checks provider and translated events separately. If either exceeds the limit, ELIDA continues forwarding the reply but refuses registration. Raise this limit for providers that send large tool arguments in one event. Higher values allow more memory use per concurrent bootstrap.

## Register a root

1. The operator sends `POST /control/agent-runs` with a verified OIDC bearer token and exactly `{"runner":"local","profile":"supervisor"}`. A successful response returns HTTP 201 with `job_id`, `ticket`, `deadline` and `expires_at`. Pass the ticket to the assigned runner by private local IPC. Exclude request and response bodies from debug and access logs. Keep the ticket out of model requests, URLs and shell history.
2. The runner constructs a fresh explicit session ID from `<job_id>.<random-suffix>`. Use 16 random bytes encoded as 32 lowercase hex characters for the suffix. Keep the full ID within 64 characters. Use the named proxy key and this ID in the configured session header for one successful `POST /v1/messages` or `POST /v1/chat/completions`. Wait for a complete response and register before sending another turn. A blocked or interrupted response cannot start a run. Use a new job if bootstrap fails. ELIDA reserves the `ar_` session prefix for this flow in observe mode and removes these session headers on provider requests. ELIDA uses a configured `X-Elida-Agent-*` session header for local identity and strips all `X-Elida-Agent-*` headers before forwarding in every mode.
3. On the Unix socket only, the runner sends `POST /v1/nodes` with its own bearer token and `{"job_id":"…","ticket":"…","session_id":"…"}`. An optional `profile` must match the job. Supply the original explicit ID without the client prefix. HTTP 201 returns only `job_id` and `node_id`. No parent or identity claims are accepted.
4. If the reply is lost, use `GET /v1/jobs/{job_id}/root` on the same socket with the same runner credential. A bound, live root returns HTTP 200. Unknown jobs, other runners and consumed tickets return 404. A kill, resume, replacement or expiration invalidates recovery.

For server-sent events, the runner must receive the final `[DONE]` event for OpenAI or `message_stop` for Anthropic. A translated reply also requires the original provider’s final event. An HTTP connection closing by itself does not confirm delivery. If registration arrives during the final write, ELIDA waits up to five seconds and checks the ticket and session again. A timeout leaves the ticket unused and does not extend its lifetime.

A ticket lasts up to 60 seconds and a job lasts up to one hour from issuance. Both end by the operator token's expiry. Each process accepts up to 256 outstanding tickets and reserves at most 4,096 slots for tickets and active nodes combined. A full registry returns 429. Each JSON request is limited to 4 KiB.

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

## Inspect a run

Use `GET /control/agent-runs/{job_id}` with the initiating operator's OIDC identity or a site OIDC administrator. The static control key cannot read trees. Another operator receives the same 404 as for an unknown job.

The response includes the job expiry and an array of nodes in registration order, parents first. Each node shows opaque node, root and parent references, profile, depth, lifecycle, permissions and counts. `children_allowed` counts distinct child attachments. `children_denied` counts refused registrations attributed to that parent. Neither count measures tool calls. Closed nodes lose their permissions. Session IDs, tickets, arguments and agreement hashes stay out of this view. An unredeemed job has an empty tree. Expired jobs disappear, and a fully closed tree can be reclaimed at capacity.

## Revocation and recovery

ELIDA rechecks the worker and every ancestor before accepting a delegation. If a parent loses eligibility while a child waits for its first response, ELIDA cancels that registration. Killing, terminating, completing, timing out, removing or replacing a session closes its branch. Changing the named client, switching to WebSocket or losing an enforced agreement also retires the binding. Job expiry closes the entire tree. Eligibility ends at the deadline even if the periodic cleanup has yet to run.

A parent kill leaves sibling branches and other jobs alone. It revokes descendants' delegated permissions without killing their separate inference streams or stopping external processes. An ordinary session resume can continue inference. To delegate again, start a fresh session with a new runner-generated ID under a live parent. A closed root needs a new job.

A policy reload invalidates registrations waiting for delivery. If enforcement stays on, the runner can retry registration after delivery. Switching through audit permanently invalidates earlier enforced bindings. No external tool runs in observe mode.

## Lineage history

With SQLite storage enabled, `agent_events` records each registration and closure once per node, up to 128 rows per job. Query by `job_id` and order by `sequence` to reconstruct the transitions. Concurrent writes can complete out of order. The rows contain opaque job, root, node and parent IDs, a bounded profile label, time, policy revision, event kind and closure reason. Custom profiles appear as `custom`. This table omits session IDs, operator identities, tokens, prompts, arguments and tool outputs. Ordinary proxy history and logs have their own capture settings.

The history sweep uses `storage.retention_days` and deletes a job only when its newest event has aged out. A value of zero or less keeps history indefinitely. Disabling SQLite leaves only the in-memory tree. If a write fails, ELIDA logs the failure and the history may be incomplete. Revocation still applies. A restart discards every live binding and never restores permissions from stored evidence.
