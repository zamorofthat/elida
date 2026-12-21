# KV cache routing and isolation

**Experimental.** Routing and isolation are independent opt-ins. The default
build supports session hints, message fingerprints and a local tokenizer
interface. Build with `-tags kv_events` to consume vLLM events. The inference
service owns all KV blocks. ELIDA keeps only short-lived routing hints.

See the [H100 findings and validation plan](kv-routing-validation-plan.md).
Local tests exercise simulated backends. Real GPU latency, production cache
separation, tokenizer parity and offload-tier behavior remain release gates.
Do not enable multi-tenant traffic on the strength of a successful HTTP response.

## Stage 1. Measure usage

Use [session records](../session-records.md#prompt-cache-usage) to check
reporting coverage. Absent cache counts are unknown. If a provider only
reports hits, the observed hit ratio overstates performance. Check cold and
warm replies, including the final stream usage event. Reporting cached tokens
does not establish support for cache salts.

## Stage 2. Route within a replica group

Give equivalent OpenAI-compatible chat replicas the same `kv_group`. Group
membership is an operator assertion that model revisions, adapters, templates,
credential scope, policy and cache tiers are interchangeable. Give each
backend its own key. Use exact model names. Move to a fresh group on revision
changes. Start with `levels: [session]` and isolation off on a single-tenant lab.

```yaml
backends:
  gpu-a:
    url: http://gpu-a:8000
    type: openai
    api_key: "${GPU_A_KEY}"
    default: true
    models: [lab-model]
    kv_group: lab-v1
    metrics_url: http://gpu-a:8000/metrics
  gpu-b:
    url: http://gpu-b:8000
    type: openai
    api_key: "${GPU_B_KEY}"
    models: [lab-model]
    kv_group: lab-v1
    metrics_url: http://gpu-b:8000/metrics
kv_routing:
  enabled: true
  levels: [session]
  weights: {affinity: 1.0, queue: 0.6, kv_usage: 0.2}
  spill_queue_depth: 16
  metrics_interval: 1s
  ttl: 5m
  prefix_index_max_entries: 65536
  fingerprint_messages: 4
```

Only POST /v1/chat/completions participates. Normal selection and request
policy run first. Explicit `X-Backend` selections and failover pins take
precedence. Candidates must match the group, API type, model patterns,
estimated context fit and available failover health flags. There is no
background health probe. Transport errors and HTTP 5xx responses take the
replica out of automatic selection for ten seconds, even with failover off.
After cooldown, one routed request at a time can test recovery. Successful
recovery restores normal selection. Explicit backend requests keep their
target. An empty candidate set returns 503. A failed attempt uses the existing failover controller and configured fallback order.
Keep that order within the same trust boundary.

Implicit chat sessions use the replica group as their identity scope, so
changing replicas preserves the session. Explicit session IDs keep their
existing meaning. Session and prefix hints carry the order of routing
decisions. A late completion cannot overwrite a newer successful hint.
A cold request prefers the lowest load, breaking ties by backend name. Queue pressure uses
the greater of in-flight chat requests (including explicit targets) and the largest reported
`vllm:num_requests_waiting`. The score subtracts weighted queue depth
divided by the spill threshold and weighted `vllm:kv_cache_usage_perc` from
weighted affinity. At the threshold, the warm replica loses its bonus.

With `session` plus `prefix` or `tokens` and a positive queue weight, the
router also checks for bursts before honoring a pin. If the replica's
three most recent admissions all started within 5 ms and are still in
flight, the next pinned turn can spill to an eligible peer. The peer must
be outside a burst and recovery. Reserve one extra unit of queue pressure
on the peer for the incoming turn. Its projected pressure must stay below
the spill threshold and the pinned replica's current pressure. Its weighted
load with that reservation must also be strictly lower. For example, at
three active requests versus two with no other load signals, keep the pin.
At three versus one, the peer can take the turn. Among qualifying peers
the lowest projected weighted load wins, with ties broken by name. Explicit requests count
toward bursts and retain their destinations. The router adds no delay.
Only a successful spill updates the pin. Session-only routing keeps the
original threshold behavior.

The three-request and 5 ms limits are experimental. A spill can require a
cold prefill. Compare token reuse and latency together at the same offered
load before enabling this profile.

Each configured KV replica has a background sampler that runs immediately and
then every `metrics_interval`, including idle periods. Scrapes for a replica
never overlap and carry no credentials or redirects. Closing the proxy with
`StopKV` cancels outstanding scrapes.
Samples expire after three intervals. A missing configured sample uses local
load and 50% usage. Omit metrics URLs for purely local load tracking.

## Stage 3. Enforce a cache domain

Use a dedicated ELIDA instance for this profile. It accepts chat completions
and answers GET /v1/models locally. Other endpoints, upgrades, encoded bodies
and query strings are rejected. Every configured backend, including every
fallback, must use the OpenAI format and declare `cache_salt_verified: true`.
Enable that flag only in a controlled verification lab first. It records an
operator assertion. ELIDA cannot detect an engine that silently ignores salts.

Add the following sections to the replica example and set the verified flag
on each backend. Provide a separate random secret of at least 32 bytes
through the named environment variable. Restart all replicas together to
rotate it. Rotation gives cold cache domains.

```yaml
proxy:
  auth:
    enabled: true
    keys:
      - {name: alice, key: "${KV_KEY_A}"}
      - {name: bob, key: "${KV_KEY_B}"}
session:
  header: X-Session-ID
  generate_if_missing: true
cache_isolation:
  enabled: true
  deployment: lab-west
  mode: tenant
  salt_secret_ref: env:ELIDA_CACHE_SALT_SECRET
  clients:
    alice: {tenant: team-a, zone: engineering}
    bob: {tenant: team-b, zone: engineering}
```

| Mode | Reuse scope |
| --- | --- |
| shared | One deployment, explicitly single trust zone |
| tenant | Deployment and authenticated tenant, the default when enabled |
| zone | Deployment, tenant and configured zone |
| session | Deployment, tenant, zone, named client and session instance |

Named identity comes from proxy credentials. A shared key or trusted network
cannot supply a tenant. Session mode requires a resolvable session identity.
Clients sharing credentials can deliberately reuse an active session ID.
Give mutually untrusted agents different credentials. With a policy engine,
a positive `session_risk_threshold` tightens the mode for the rest of a live
session once the score reaches that value. Require a session ID on every
request when using this option. Redis uses optimistic transactions to
persist escalation before forwarding and to merge per-request token and
cache accounting. A failed isolation check stops the request. Upgrade
all writers together. Older writers can still replace a newer session blob.

The proxy removes client salts before capture, then applies an HMAC-SHA256
salt to each final upstream JSON body, including retries. Upstream error
bodies are replaced to avoid echoing input. Keep the backend network private,
require trusted servers that never reflect request fields and disable request
body logging upstream. Salting limits prefix reuse. It cannot provide complete
tenant isolation or eliminate shared GPU timing effects. Verify all offload
tiers and prevent direct access to inference servers. See
[vLLM security guidance](https://docs.vllm.ai/en/latest/usage/security/).

## Stage 4. Test message prefixes

After verifying domains, enable `levels: [session, prefix]`. New sessions
can inherit a hint from the longest matching message chain within the same
domain, group and model. A hint for an ineligible replica cannot hide a
shorter match on an eligible replica. A session that stays on its warm
replica skips tokenization and prefix lookup. If scoring moves the session,
the router computes the current prefix and updates its hint only after the
new replica succeeds. The router records a spill only when queue pressure
causes a change of replica.
Enable prefix without session if every turn must contribute to the index.
Each eligible replica gets credit for its own longest matching prefix. Each
replica copy consumes one entry in the shared LRU. Equal warm scores prefer
the latest successful placement. If a single copy is busy and another eligible
replica has no queue or in-flight work, new sessions use load scoring to give
the idle replica a chance to warm up. This rule requires a positive queue weight
and leaves existing session pins alone.

The keyed fingerprint includes tools and template
options. It is an estimate. The process-local LRU shares a TTL and capacity
across session and prefix keys. Restarts discard hints. No prompt
fingerprints are exported. Compare fork-heavy workloads with stage 2.

## Stage 5. Test eviction awareness

Build with `CGO_ENABLED=0 go build -tags kv_events ./cmd/elida`. Add these
keys inside `kv_routing` and configure each vLLM publisher with the same topic.
Use private, trusted TCP endpoints. The subscriber has no CurveZMQ support.

```yaml
levels: [session, prefix, events]
events:
  topic: kv
  stale_after: 30s
  endpoints:
    gpu-a: tcp://gpu-a:5557
    gpu-b: tcp://gpu-b:5557
```

The [vLLM event feed](https://github.com/vllm-project/vllm/blob/main/vllm/distributed/kv_events.py)
uses multipart ZeroMQ messages. ELIDA reads event tags, ignoring token IDs.
A clear, first batch, sequence gap or resumed stale feed invalidates that
replica's hints. A removal discounts affinity to 25% until the stale interval
expires. There is no per-block residency map. Require an improvement under
memory pressure before enabling the subscriber in a deployment.

## Stage 6. Test block-aligned token matching

With isolation enabled, add `tokens` to the levels, set `block_size` to the
engine block size, and configure `tokenizer_socket` with an absolute Unix
socket path. A trusted operator-provided sidecar receives the unsalted chat
JSON via POST /tokenize and must return `{"count": 3, "tokens": [1, 2, 3]}`
with the actual token IDs. Restrict socket permissions. The sidecar sees
prompts and must use the exact model tokenizer, template and adapter settings.

The default `tokenizer_timeout` is 100ms. Failure falls back to message
fingerprints if enabled. The first 1,024 complete blocks at most are indexed.
These local keys track successful requests. They cannot establish physical
block residency or correlate directly with vLLM block hashes. Verify parity
against real engine output before trusting scores. Measure the added latency.

## Verification and rollout

Run on a private test deployment with authorized inputs. Set KV_KEY_A and
KV_KEY_B to keys for different tenants, use header routing, disable failover
for the per-replica check and confirm backend identities in session records.
Each configured backend must point directly to a single replica. A load
balancer behind a backend name makes physical placement unverifiable.

```sh
python3 scripts/kv_bench.py isolate http://127.0.0.1:8421 lab-model --backend gpu-a --backend gpu-b
python3 scripts/kv_bench.py replay http://127.0.0.1:8421 turns.jsonl --label session-prefix --workers 4
python3 scripts/kv_bench.py report < sessions.json
```

Use one JSON object per line with a `session_id` and a `body` containing a
complete chat request for that turn. Replay sends the supplied content to
the chosen URL. Use loopback or authenticated TLS. Each session runs in
order. Capture sessions.json from the authorized GET /control/sessions API.

The isolation command checks cold and warm responses for A then B using
a fresh prefix on each replica. For isolated requests with an explicit
target, ELIDA sets `X-Elida-Serving-Backend` only when the requested backend
actually served the reply. Missing or mismatched confirmation on any of
the four replies, missing counts and failed warm controls are
inconclusive and exit nonzero. Any cross-domain reuse blocks rollout.
Repeat through failover and after rotation. For performance, compare
separately configured round-robin, sticky, prefix and event deployments at
fixed GPU count, model, workload and concurrency. Use matching cold starts
and warmups. Check reporting coverage, TTFT p50/p95, uncached tokens and
throughput. No performance improvement has been established by local tests.

Roll back optional scoring by removing levels or disabling kv_routing. Keep
cache isolation enabled while mutually untrusted traffic shares the service.
