# Stability and Compatibility

**Proposed for ELIDA 1.0. Maintainer approval is pending.** Until the first
stable release, ELIDA may introduce breaking changes in a 0.x release.
Look for **Breaking** in the changelog and follow the migration instructions.

Once approved, this contract applies from 1.0.0 through the last 1.x release.
Use the documentation shipped with the version you run. The
[release checklist](releases/1.0-readiness.md) records which exact build,
provider pairs and delivery channels have been qualified.

The proposed distribution scope includes release archives, the shell
installer, Linux packages, the container image and the Helm chart. Check
each against the same candidate. Keep Homebrew outside the 1.0 support
claim until installation, upgrade and rollback have been demonstrated.

## Levels

- **Stable** interfaces keep the behavior below across minor and patch
  updates. Breaking changes follow [deprecation](#deprecation), with one
  narrow [security exception](#security-exceptions).
- **Experimental** features may change or disappear in any release. We
  announce changes in the changelog. The [experimental list](#experimental)
  takes precedence everywhere, including inside a stable response, a Helm
  value, an exported record or a settings file.
- **Outside the contract** covers implementation details, undocumented
  inputs and [the items listed below](#not-covered). A parser accepting an
  unknown key does not make that key a supported setting.

## Stable surfaces

| Surface | Proposed 1.x guarantee |
|---|---|
| [Configuration](configuration.md) | Documented YAML keys retain their names, types, accepted values, units and meanings. A valid stable-only 1.x configuration continues to work. Omitted new keys preserve the previous behavior. |
| Overrides | Documented runtime `ELIDA_*` overrides retain their parsing and precedence. Environment overrides apply after YAML. The `-listen` flag takes priority for the proxy address. See [settings precedence](configuration.md#settings-hierarchy-layered-configuration) for what persists across restarts. |
| Session identity and control | Preserve the lookup order, client namespace and block semantics [below](#session-identity-and-control). Treat returned IDs as opaque. |
| Routing and failover | Preserve the opt-ins, retry conditions, model and policy checks, pin behavior and streaming boundary [below](#routing-and-failover). |
| [Control API](api.md) | The listed operations retain their method, path, authorization requirements, status meanings and documented request and response fields. Field names, JSON types, units and meanings remain compatible. |
| [Session records](session-records.md) | Preserve documented history and export fields, including session identity, timestamps, state, byte and token counts, policy evidence and failover attribution. Optional fields may be absent under the documented capture, retention, redaction or availability rules. |
| Policy | Documented built-in rule names, framework categories and preset actions remain compatible. Pattern corrections are described below. |
| [Telemetry](integrations.md) | Preserve documented stable metric and attribute names, units, types and dimensions. An experimental feature's measurements follow that feature's status. |
| [Helm values](https://github.com/zamorofthat/elida/blob/staging/deploy/helm/elida/README.md) | Stable chart values keep their paths, types, meanings and defaults for existing installations. A prior 1.x values file remains valid. Passing experimental ELIDA configuration through Helm does not promote it. |
| Upgrades | Later 1.x releases accept earlier 1.x stable configuration and retained data. Back up the configuration and databases before upgrading. See [recovery](#upgrades-and-recovery). |

### Session identity and control

HTTP uses the configured session header first, then a valid
`X-Claude-Code-Session-Id`, then the configured body paths in order and the
optional OpenAI `user` field. With generation enabled, an unidentified
request falls back to the client address and backend. A named proxy key
instead scopes the ID to that client. A client-provided ID alone never
proves who sent a request. Named WebSocket handshakes follow HTTP header
precedence and use the same per-client defaults as the corresponding HTTP
endpoint. With KV routing enabled, chat POSTs and chat upgrades (including
`/ws`) share a configured replica group's default. Other endpoints keep
their per-backend defaults.
Other handshakes keep the configured header and client/backend fallback.
See [session ID behavior](configuration.md#session-id-behavior).

A kill blocks that session and allows an eligible resume. Termination
prevents resuming that session. Neither action bans an entire client.
ELIDA preserves the configured `duration`, `until_hour_change` and `permanent`
modes and the per-kill override. Cleanup can retain a killed ID beyond
the block interval. With the memory store, even permanent blocks are lost
when the process exits. See [kill block modes](api.md#kill-block-modes).

[Redis sessions](configuration.md#redis-session-state) can outlive an ELIDA
restart. Writes retain the effective block through its deadline. Permanent
blocks have no key expiry. Redis data loss and eviction remain outside this
guarantee. A disconnected replica checks for missed kills when it
resubscribes. In-flight cancellation can be delayed during an outage.

### Routing and failover

A successful fallback normally pins the session. A later failure can move
the pin, an incompatible request can bypass it, and `unpin` restores normal
routing. A stream can retry only before the client receives the response.
Enforcement and redaction still apply when a request changes destinations.

Cross-format retries require both failover switches and an allowed destination.
The [translation rules](configuration.md#failing-over-to-another-api) cover
supported Anthropic Messages and OpenAI Chat Completions features. A backend
speaking a similar wire format still needs qualification for each advertised
pair. The contract does not guarantee provider availability, identical model
outputs or translation of unsupported features.

### Control API operations

Paths below are relative to `/control`. Braces denote a path parameter.
Clients must ignore additional response fields. A new route, undocumented
method alias or dashboard request does not automatically join this list.

| Methods | Paths |
|---|---|
| GET | `/health`, `/ready`, `/stats` |
| GET | `/sessions`, `/sessions/{id}`, `/sessions/{id}/turns`, `/sessions/{id}/risk-curve`, `/sessions/events` |
| POST | `/sessions/{id}/kill`, `/sessions/{id}/terminate`, `/sessions/{id}/resume`, `/sessions/{id}/unpin` |
| DELETE | `/sessions/{id}` (kill) |
| GET | `/history`, `/history/stats`, `/history/timeseries`, `/history/{id}`, `/history/{id}/integrity` |
| GET | `/events`, `/events/stats`, `/events/{id}`, `/events/{id}/{eventID}/proof` |
| GET | `/policy`, `/flagged`, `/flagged/stats`, `/flagged/{id}` |
| GET, PUT, DELETE | `/settings`, `/settings/local` |
| GET | `/settings/defaults`, `/settings/diff` |
| GET | `/voice`, `/voice/{id}`, `/voice/{id}/{voiceID}`, `/voice-history`, `/voice-history/stats`, `/voice-history/{id}`, `/tts`, `/tts/stats` |
| POST | `/voice/{id}/{voiceID}/bye`, `/voice/{id}/{voiceID}/hold`, `/voice/{id}/{voiceID}/resume` |

Health and readiness are public probes. Use authenticated stats for details.
The [live event feed](api.md#live-session-events) requires control authentication,
uses bounded replay and can signal a gap. Read stored events separately.
Do not treat the feed as a durable record.

### Upgrades and recovery

A successful kill or terminate response confirms the block. With Redis it
also confirms that Redis reported at least one subscriber when publishing
the kill. Other replicas may miss it. See [kill acknowledgements](api.md#kill-acknowledgements)
for failure responses and the limits on in-flight cancellation. Check
`history` in `/control/stats` for persistence failures. SQLite retries failed
session endings in memory by default. With `storage.recovery.enabled`, a
committed queue entry survives process restart. Strict mode can reject new
sessions with HTTP 503 while leaving kill and terminate available. Neither
store can guarantee retention if both writes fail.

Drain recovery before an upgrade. Stop writes and back up configuration,
history, the paired recovery database and SQLite sidecar files together.
For rollback, restore that snapshot with the old binary and preserve newer
writes separately. See [installation](install.md) and
[recovering session history](deployment.md#recovering-session-history).

## What may change in a minor release

Minor releases may include the following changes.

- A new config key, environment variable, control API endpoint, response
  field, record field, metric or Helm value.
- A built-in rule's patterns, tightened or loosened to fix false positives and
  misses. The rule keeps its name, category and action.
- A new built-in rule in a preset, when it only flags. A new rule that blocks
  or terminates is added to a preset only in a major release, or as a security
  exception (below).
- Log wording, and the wording of error messages returned to clients. Status
  codes retain their meaning. Match a status or documented error code instead of the prose.

## Experimental

| Feature | Excluded configuration, API and data |
|---|---|
| [Agent controls](agent-controls.md) | `agent_controls.*`, run registration and revocation, local tool grants, catalog discovery, [session-aware data loss prevention](agent-controls.md#restrict-model-destinations-after-a-catalog-read), receipts and agent events |
| [Enterprise controls](enterprise-controls.md) | `control.auth.oidc.*`, `approvals.*`, `external_policy.*`, `fleet.*`, their role mappings, operations and decision records |
| [Semantic detection](semantic-detection.md) | `decision.*`, `ELIDA_DECISION_*`, `/control/decision`, model artifacts, thresholds, semantic decisions, shadow exports and the deprecated health compatibility switch |
| Temporal correlation | `correlation.*`, its engine settings and rules, matches, evidence and counters |
| Instruction integrity and provenance | `policy.instruction_integrity.*`, `/control/instructions` and its subpaths, instruction evidence and channel-specific rules |
| [Behavioral scoring](panel.md) | `fingerprint.*`, `panel.*`, `/control/panel`, `/control/fingerprint/baselines`, `/control/sessions/{id}/behavior`, shadow scores and `panel_opinions` |
| [KV routing and isolation](proposals/kv-cache-aware-routing.md) | `kv_routing.*`, `cache_isolation.*`, backend `kv_group`, `metrics_url` and `cache_salt_verified`, routing hints, isolation domains and experimental benchmark data |
| [Task outcomes](api.md#task-outcomes-experimental-opt-in), experiments and review | `control.outcome_reporters`, `elida eval`, `/control/outcomes`, `/control/comparisons`, `/control/experiments`, `/control/recommendations` and `/control/recommendations/review`, their evidence, summaries and recommendations |

An experimental field does not change the status of its containing record.
For example, a history reader may depend on `tokens_in` and `tokens_cached`
without depending on a routing hint or classifier score. Named proxy keys
and their session namespaces remain independent of outcome reporting.

Check the effective settings of the deployment. The packaged YAML enables
fingerprinting in shadow mode. KV routing, cache isolation and outcome
reporting require separate configuration.

## Not covered

| Surface | Why |
|---------|-----|
| Dashboard | The pages, layout, wording and URLs of the web UI may change in any release. Automate against the control API, which the dashboard itself uses. |
| Go packages under `internal/` | Not importable by other modules. |
| The SQLite schema | Read the data through the control API and the exported record. The tables are migrated forward as needed. |
| Undocumented metric names, log lines and debug endpoints | See the stable metric rule above. |

## Deprecation

For a planned incompatible change to a stable interface, follow these steps.

1. The deprecation is announced in the changelog of a minor release, with what
   to use instead.
2. From that release, ELIDA logs a warning at startup where it can detect the
   deprecated surface in use.
3. The surface keeps working for the rest of that major version. The earliest
   release that can remove it is the next major version.

## Security exceptions

A security fix may change a stable interface in a minor or patch release
only when preserving its behavior would leave installations exposed.

- The change is the smallest one that closes the problem.
- The changelog entry is marked **Security**, says what changed and gives the
  migration, including how to restore the old behavior where that is safe to
  offer.
- Where ELIDA can detect a config that depends on the old behavior, it says so
  at startup instead of silently behaving differently.

For example, ELIDA may need to refuse an unauthenticated network listener,
redact a previously visible field or block a credential leak that an earlier
rule only flagged.

## What the defaults do

The starting profile matters. These are the proposed stable defaults.

- With no config file, policy enforcement, failover, storage and semantic
  detection are all off. ELIDA proxies and tracks sessions.
- The home configuration from `elida init` enables the `coding-agent`
  preset in `audit` mode.
  Policy matches are recorded without blocking the request.
- The config shipped in the release archives, the Linux packages and the
  container image (`configs/elida.yaml`) uses `enforce` mode with the
  `standard` preset. In that preset most request-side rules, prompt injection
  included, **flag**. The request is recorded and still forwarded. Rules that
  **block** or **terminate** cover credentials, dangerous tool calls and the
  rate and volume limits. The [policy rules reference](policy-rules-reference.md)
  lists the action of each rule.
- Failover is off until `failover.enabled` is set. Failover between providers
  that speak different API formats is a second opt-in,
  `failover.cross_format.enabled`, and applies only to the backends named in
  `failover.cross_format.allow`.
- The binary defaults to loopback for the control API. The container
  overrides the address to `:9090`. Use control authentication and publish
  the port on host loopback as shown in [Docker setup](docker.md).

## What is not promised

- A classification, score or rule match is a probabilistic or pattern-based
  signal. Audit mode records matches without enforcing policy actions.
  Shadow outputs do not enforce a decision.
- Content captured by an ELIDA release can only be read back by the same or a
  compatible later release. SQLite migrations go forward. To roll back,
  restore the backup taken before the upgrade. See [install.md](install.md).
- Session identity derived from a request body or header is client-controlled.
  See the security note in [configuration.md](configuration.md).
- Cross-format failover translates what both formats can express. What a
  translation leaves out is listed in [configuration.md](configuration.md).
