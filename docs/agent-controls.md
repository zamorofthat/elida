# Agent run registration

**Experimental, off by default.** A trusted local runner can attach one live HTTP session to an operator job. Observation grants no permission to execute tools. Child delegation and dispatch are outside this release. The initial model call still follows ordinary inference policy and may incur charges.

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

Supply the token through the named environment variable. Keep the socket, named proxy key and runner token inaccessible to workers. Each listed operator may start any listed profile for that runner. Profiles are labels in this phase. The default mode is `off`. Selecting `enforce` fails startup. Restart to apply changes. A restart invalidates all tickets and roots.

The optional `agent_controls.max_event_bytes` setting limits each server-sent event during registration. The default is 10 MiB when omitted or set to zero. The count includes all wire bytes through the terminating blank line and resets for every event. ELIDA checks provider and translated events separately. If either exceeds the limit, ELIDA continues forwarding the reply but refuses registration. Raise this limit for providers that send large tool arguments in one event. Higher values allow more memory use per concurrent bootstrap.

## Register a root

1. The operator sends `POST /control/agent-runs` with a verified OIDC bearer token and exactly `{"runner":"local","profile":"supervisor"}`. A successful response returns HTTP 201 with `job_id`, `ticket`, `deadline` and `expires_at`. Pass the ticket to the assigned runner by private local IPC. Exclude request and response bodies from debug and access logs. Keep the ticket out of model requests, URLs and shell history.
2. The runner constructs a fresh explicit session ID from `<job_id>.<random-suffix>`. Use 16 random bytes encoded as 32 lowercase hex characters for the suffix. Keep the full ID within 64 characters. Use the named proxy key and this ID in the configured session header for one successful `POST /v1/messages` or `POST /v1/chat/completions`. Wait for a complete response and register before sending another turn. A blocked or interrupted response cannot start a run. Use a new job if bootstrap fails. ELIDA reserves the `ar_` session prefix for this flow in observe mode and removes these session headers on provider requests. ELIDA uses a configured `X-Elida-Agent-*` session header for local identity and strips all `X-Elida-Agent-*` headers before forwarding in every mode.
3. On the Unix socket only, the runner sends `POST /v1/nodes` with its own bearer token and exactly `{"job_id":"…","ticket":"…","session_id":"…"}`. Supply the original explicit ID without the client prefix. HTTP 201 returns only `job_id` and `node_id`. No parent or identity claims are accepted.
4. If the reply is lost, use `GET /v1/jobs/{job_id}/root` on the same socket with the same runner credential. A bound, live root returns HTTP 200. Unknown jobs, other runners and consumed tickets return 404. A kill, resume, replacement or expiration invalidates recovery.

For server-sent events, the runner must receive the final `[DONE]` event for OpenAI or `message_stop` for Anthropic. A translated reply also requires the original provider’s final event. An HTTP connection closing by itself does not confirm delivery. If registration arrives during the final write, ELIDA waits up to five seconds and checks the ticket and session again. A timeout leaves the ticket unused and does not extend its lifetime.

A ticket lasts up to 60 seconds and a job lasts up to one hour from issuance. Both end by the operator token's expiry. Each process accepts up to 256 outstanding tickets and reserves at most 4,096 slots for tickets and active roots combined. A full registry returns 429. Each JSON request is limited to 4 KiB.

The registry is in memory only. Ordinary proxy history can still record the session ID including its job reference. Only a v1 [session agreement](api.md#session-agreements) committed on the initial turn under effective enforcement can establish a tool ceiling. Missing, preflight-only and audited terms convey no authority. Changing modes never upgrades an audited agreement.
