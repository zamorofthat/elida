# Enterprise controls and data residency

**Experimental and opt-in.** These controls apply to ELIDA's HTTP APIs. Each installation chooses its own identity provider, policy endpoint, storage and model backends. ELIDA provides no hosted service as part of this configuration.

Use a central ELIDA process to manage model access at customer sites. Each site runs its own ELIDA proxy and connects outbound to the manager. Model traffic and human review of local requests stay on the site path. You can use OIDC, approvals and external policy without joining a fleet.

## Deploy a manager and a site

1. Start with the [manager example](https://github.com/zamorofthat/elida/blob/staging/configs/enterprise-manager.yaml) and the [customer proxy example](https://github.com/zamorofthat/elida/blob/staging/configs/enterprise-proxy.yaml) on separate hosts. Replace every example origin and configure a dedicated OIDC client for each control API. Create a private, writable parent directory for the manager's state file. Keep its unused proxy listener private.
2. Give the manager and the east proxy the same unique `EAST_FLEET_TOKEN` through their secret stores. Use a fresh random 32-byte value encoded as hex per agent. The proxy also needs a separate `DEV_PROXY_KEY` for the caller and `EAST_POLICY_TOKEN` for the decision service. The `token_env` fields hold variable **names**. Remove unused optional blocks. Check for inherited `ELIDA_*` environment overrides.
3. Keep both control listeners on loopback behind authenticated private infrastructure. **Terminate HTTPS separately for the control API.** ELIDA's `tls.enabled` applies to the inference listener. Restrict the manager's customer-facing ingress to `POST /control/fleet/sync`. Expose admin routes only to operators. Protect the inference hop with TLS and restrict direct model access.
4. Validate each file on its intended host, then run ELIDA with that file. Validation checks configuration and secret resolution. Startup also performs OIDC discovery and opens the manager state file.

```sh
elida -config configs/enterprise-manager.yaml -validate
elida -config configs/enterprise-proxy.yaml -validate
```

Keep agents suspended until a trial request confirms the expected denials. Validate the [residency boundaries](#data-residency) before admitting production data.

## Identity and permissions

Set `control.enabled`, `control.auth.enabled` and `control.auth.oidc.enabled`. Use an existing OIDC client to obtain a short-lived signed ID token for the configured `client_id`. Send it in `Authorization: Bearer <id-token>`. ELIDA verifies tokens at the API. There is no interactive browser sign-in flow in this release.

The issuer must support HTTPS discovery and HTTPS signing keys. ELIDA validates signature, exact issuer, single audience, authorized party when present, subject and token times. Keep clocks synchronized. See [OpenID Connect ID token validation](https://openid.net/specs/openid-connect-core-1_0.html#IDTokenValidation). ELIDA closes live streams at token expiry. Use short lifetimes because group changes take effect with new tokens.

Map exact `sub` values with `subject_roles` or exact entries in the `groups` array with `group_roles`. Missing mappings and conflicting roles are denied. Each role spans one control instance. Use separate instances for separate operator trust boundaries.

| Role | Access |
|---|---|
| `viewer` | GET stats, decision status, history stats, event stats and flagged stats |
| `operator` | Viewer access, session list and live feed, kill, terminate, unpin and resume, plus [agent registration](agent-controls.md) for assigned runners when enabled |
| `approver` | List and decide approval requests only |
| `admin` | General administration including settings and fleet membership policy, excluding approval decisions and agent registration |

Public health and readiness probes and separately authenticated outcome reporters keep their existing access. The optional control API key, including one loaded from `ELIDA_CONTROL_API_KEY`, grants admin access. Omit it for OIDC-only access. Agent tokens only authenticate fleet sync. Keep client, reviewer, admin, fleet and external policy credentials separate.

## Human review

`approvals.actions` accepts `session.resume`, `settings.write`, `fleet.write`, `inference` and [`tool.execute`](agent-controls.md#review-a-tool-operation). Settings writes include reset and the local settings route. Emergency kill and terminate stay available. Use `inference` to require review on every supported model call, or let an external decision request review selectively. This gate controls ELIDA operations. A tool that an agent runs outside ELIDA needs enforcement at its execution boundary.

For ordinary reviews, match the log’s `approval_id` to the original request. For `tool.execute`, match the log’s `approval_id` to the queue entry’s `audit_id`. Each review gets its own audit reference, which cannot authorize a retry. Use `operation_id` to find any [recorded tool events](agent-controls.md#lineage-history). The private retry handle stays out of the logs. A review alone does not prove the tool ran.

For example, a fleet administrator can admit one model on the east proxy. Read `GET /control/fleet` first to obtain the current revision. With `fleet.write` enabled, the first PUT returns HTTP 403 with `error: approval_required` and an `approval_id`.

```sh
manager=https://manager.example.org
curl -sS -H "Authorization: Bearer $ADMIN_ID_TOKEN" "$manager/control/fleet"
printf '%s' '{"id":"east","revision":1,"suspended":false,"allowed_models":["local"]}' > change.json
curl -sS -X PUT -H "Authorization: Bearer $ADMIN_ID_TOKEN" \
  -H 'Content-Type: application/json' --data-binary @change.json "$manager/control/fleet"
```

A different person with the approver role reviews the subject, action, target, expiry and digest. Verify the exact proposed file through a trusted change ticket and compare its SHA-256 with `body_sha256`. The queue omits the body. Deny if the change cannot be verified. Use the supplied ID as `APPROVAL_ID` and substitute `deny` to reject.

```sh
curl -sS -H "Authorization: Bearer $REVIEWER_ID_TOKEN" "$manager/control/approvals"
shasum -a 256 change.json
curl -sS -X POST -H "Authorization: Bearer $REVIEWER_ID_TOKEN" \
  "$manager/control/approvals/$APPROVAL_ID/approve"
```

Approval grants one retry. The original requester resubmits the exact operation.

```sh
curl -sS -X PUT -H "Authorization: Bearer $ADMIN_ID_TOKEN" \
  -H "X-Elida-Approval-ID: $APPROVAL_ID" -H 'Content-Type: application/json' \
  --data-binary @change.json "$manager/control/fleet"
```

Retries recheck identity and policy. Keep the same path, query, payload and, for inference, request headers and session. Inference approval applies only to the selected replica. If routing picks another replica, the retry returns 403 and leaves the grant unused. Request a new review for the new destination or retry the original destination before expiry. A denied or pending turn cannot establish a session agreement. A resume approval applies only to the reviewed kill, even if another operator resumes and kills the same session again.

A grant is consumed before execution, even if execution fails. A decision never replays the request automatically. The queue holds up to 1,024 entries per process. The default TTL is five minutes, configurable from one second to one hour. Expiry and restart invalidate grants. Use the **same process** for creation, review and retry, including when sessions use Redis. Separate credential holders operationally. ELIDA cannot tell whether one person holds two distinct credentials.

## Fleet behavior

- The configured roster enrolls agents. New and returning agents start suspended. The starting revision is 1 until an agent is removed. Later enrollments start above the highest revision retired by that manager. Always read the current revision before editing. A PUT replaces one policy and advances its revision. Concurrent edits using a stale revision return 409. To roll back, submit the previous settings with the current revision.
- `allowed_models` uses exact case-sensitive names. An empty list removes the fleet model restriction. Use `suspended: true` to stop new admissions. Running streams continue. Local denials always apply.
- Proxies pull immediately and every 15 seconds by default. GET shows the desired revision, the last applied revision reported by the proxy and the manager's last contact time. Allow another poll for acknowledgement.
- Before the first valid sync, after explicit rejection, invalid policy, rollback or expiry, admission stops. Transport errors and 5xx responses preserve the last valid policy only until `max_stale`, default four poll intervals. One manager owns the state file. Use a single writer and retain protected backups.

**Manager upgrades.** Back up the state file before upgrading. The manager automatically converts legacy policy arrays to an object containing `policies` and `retired_revision`. Older managers cannot read that format. Retain the backup for rollback and reconcile later changes before restoring traffic. The manager cannot recover revisions for agents removed before migration. If one of those proxies rejects its new enrollment, confirm the manager's suspended policy and restart that proxy to clear its old in-memory revision.

## Bring your own policy engine

Point `external_policy.endpoint` at an [OPA data decision](https://www.openpolicyagent.org/docs/integration) or an HTTPS adapter implementing the same JSON contract. A typical POST body is

```json
{"input":{"action":"inference","subject":"client:dev","session_id":"dev:run-1","model":"local","method":"POST","path":"/v1/chat/completions"}}
```

An example Rego policy for the configured `/v1/data/elida/decision` path is

```rego
package elida
import rego.v1

default decision := "deny"
decision := "require_approval" if {
    input.subject == "client:dev"
    input.model == "local"
}
```

Return HTTP 200 with `{"result":"allow"}`, `{"result":"deny"}` or `{"result":"require_approval"}`. Boolean results and an optional `decision_id` are accepted. A denial returns 403. A missing reviewer queue blocks a required approval. Invalid or missing decisions, redirects, timeouts and service errors produce 503. The default timeout is two seconds. The service cannot override native or fleet denials or waive locally required review. The external decision applies to inference independently of the native policy audit setting.

Fleet agents, external policy and mandatory inference review enable a restricted proxy profile. Configure only named proxy keys. Shared keys, trusted-network bypass, WebSocket and model failover are incompatible. Supported calls are JSON POST to `/v1/chat/completions`, `/v1/messages` or `/v1/responses` with an explicit model. Query strings, compressed bodies, ambiguous JSON and other passthrough routes are rejected. Use the control listener for probes.

Authenticated `GET /v1/models` lists concrete model IDs after applying the routing blocklist and fleet policy. A closed fleet returns an empty list. Inference still requires its own policy decision.

- For local discovery, configure `backends` with explicit `models`. This also works for one named backend and for providers that require credentials to list models.
- With the `backend` shorthand in the site example, ELIDA sends a separate GET to the configured backend's `/v1/models`. It sends no client credentials, headers or request body and follows no redirects. Only model IDs from the OpenAI-compatible list are used. If discovery fails, takes over three seconds or exceeds 1 MiB, ELIDA returns 502.

## Validate with Dex and Open Policy Agent

[The opt-in integration test](https://github.com/zamorofthat/elida/blob/staging/cmd/elida/enterprise_interop_test.go) starts ELIDA, [Dex](https://dexidp.io/docs/getting-started/) and [OPA](https://www.openpolicyagent.org/docs/rest-api) on temporary loopback ports. Only the recording model endpoint is simulated. Use trusted native executables for Dex v2.46.1 and OPA v1.23.3. From the checkout that launched your HAR slot, replace the paths and slot number below.

```sh
ELIDA_TEST_DEX=/absolute/path/to/dex \
ELIDA_TEST_OPA=/absolute/path/to/opa \
GOFLAGS='-v -run=^TestEnterpriseDexOPA$' \
har env run-stage 3 unit-tests

grep -F -- '--- PASS: TestEnterpriseDexOPA ' .har/artifacts/unit-tests/agent-3.log
```

Check for the explicit pass line. The test skips when both paths are unset. Leave `GOFLAGS` unset for full HAR verification and supply the same executable paths to include this test.

The fixture uses Dex's [password grant](https://dexidp.io/docs/configuration/oauth2/) solely to issue short-lived tokens for disposable accounts. It creates its own certificate and trusts it only in the test processes. It checks role boundaries, stream expiry, the separate tool decision contract, review and replay, session kill and resume, and OPA denial, outage and recovery. Validate your own issuer's claims and browser login flow separately.

## Data residency

Residency depends on where you place each component and which exports you enable. A private proxy alone cannot guarantee regional processing. Treat identifiers and digests as sensitive metadata.

| Boundary | Data and lifetime | Operator responsibility |
|---|---|---|
| Client → customer proxy → model | Requests, prompts, tool context, replies and provider credentials travel on the inference path. The backend can retain inputs, logs and KV blocks. | Choose approved endpoints and regions. Apply provider retention, cache isolation and egress rules there. |
| Local live state and optional Redis | Session IDs, routing, risk and request state, including any enabled capture. Live state follows session lifecycle and kill retention. | Place Redis, replicas, persistence and snapshots in the approved region. Test expiry and recovery. |
| SQLite and local files | Optional history, captured content, events, settings and enabled feature artifacts. History follows `storage.retention_days`, with nonpositive values retaining indefinitely. Events inherit it at zero and retain indefinitely when negative. | Minimize capture, configure redaction and verify deletion separately for snapshots, exported records and backups. See [session records](session-records.md). |
| Control API and identity provider | The IdP handles login. ELIDA fetches discovery metadata and signing keys, verifies bearer tokens locally and may log verified subjects. Authorized operators can read records remotely. | Restrict clients, ingress and operator locations. Exclude authorization headers and bodies from gateway logs. |
| Human review | The local queue holds IDs, subject, operation, target, digest, decision, reviewer and expiry. It removes consumed grants and checks expiry on access, with an idle sweep each minute. Review events can outlive it in logs. | Keep review and ticket systems in scope. Set independent log retention. |
| Fleet sync | The authenticated outbound heartbeat carries agent ID and applied revision. The manager sees connection metadata and stores desired model names, suspension and revision on disk. Contact time and reported revision are in memory. | Permit only the approved manager origin. The sync protocol carries no model payload, client token or provider key. Protect the separate agent bearer token. |
| External policy | The six fields above leave the proxy, plus an optional service credential. Session and model identifiers may be client supplied. | Use opaque IDs. Place the decision service and its decision logs in an approved location. |
| Logs, OTLP, OCSF and exports | Configuration can export metadata, policy evidence or captured content independently of fleet sync. | Inspect emitted records, restrict destinations and set retention for every sink. |

For a site that prohibits cross-region transfers, keep the backend, IdP, policy service, manager, stores and log sinks inside the boundary or disable the optional connections. Verify network destinations with synthetic identifiers and inspect the manager state, review queue, logs and exports before enabling real traffic. ELIDA has no global erase operation across these systems.
