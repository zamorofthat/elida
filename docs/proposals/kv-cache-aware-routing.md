# KV cache accounting, affinity and isolation

ELIDA can use session history to choose among equivalent inference replicas.
The inference service owns the KV blocks and handles eviction. ELIDA should
remain usable with one backend and without a tokenizer, GPU runtime or cgo.

## 1. Measure cache reporting

Implemented in this branch. [Session records](../session-records.md#prompt-cache-usage)
show which serving backends have reported cached tokens, including zero.
An absent report leaves support unknown. This evidence says nothing about
salt enforcement, available memory or whether a specific prefix is still warm.
There are no probes or changes to backend selection.

Before enabling routing, capture a baseline on realistic multi-turn sessions
with a fixed model, replica count, concurrency and GPU allocation. Record the
fraction of replies with cache counts alongside the token hit ratio. Some
backends may only report positive hits, biasing a partial sample upward.

## 2. Test session affinity behind an opt-in setting

Rank eligible replicas of the same model after policy, health, context limits,
explicit routing and existing failover constraints. Prefer the replica that
last served a successful turn. Keep this hint separate from failover pins.
Expire it on restart, model revision change or loss of eligibility. Use queue
depth and KV pressure to spill to another replica. When load data goes stale,
fall back to local in-flight counts and existing routing. Never widen eligibility.

Replay identical sessions against at least two replicas. Compare round-robin,
sticky sessions and load-aware affinity under normal load, hot sessions and
replica loss. Measure time to first content token at p50 and p95, throughput,
cache reporting coverage and uncached prompt tokens. Require a repeatable
latency improvement over sticky routing or a measurable reduction in tail
latency under load without reducing throughput before choosing defaults.

## 3. Verify isolation independently

Require authenticated tenant identity and a trusted policy source for zones.
Use a unique server-side session instance for session isolation. Derive a salt
from a referenced secret and an unambiguous encoding of the deployment, mode
and domain components. Support explicit shared, tenant, tenant plus zone and
per-session scopes. Policy may tighten the boundary. Strip client salts and
apply the server value to the final serialized body on every attempt, including
translations, retries and failover. Keep salts and prompt fingerprints out of logs.

Require verified support across every cache tier and request format. Fail
closed if identity, secret or eligible backends are missing. Test with a
fresh prefix and a positive same-domain reuse control on each replica, then
repeat across domains, through failover and after secret rotation. Missing
measurements make the test inconclusive. A cross-domain hit blocks release.

## 4. Evaluate prefix matching

Only after isolation is verified, test a bounded, expiring in-memory index of
keyed fingerprints over the stable prompt head and successive messages.
Partition by isolation domain, model revision, adapter and chat template.
Treat a match as an estimate. Compare against session affinity on forks and
shared tools. Measure memory per entry and avoid fixed million-entry defaults
until the benefit and footprint are known.

## 5. Investigate eviction signals

Byte fingerprints cannot identify token blocks directly. Validate a reliable
mapping before using block events to evict specific entries. Start with
backend-level invalidation, discard stale state on reconnect and test under
memory pressure. Evaluate an external tokenizer or delegation to the cluster
scheduler only if replay data justifies the operational cost.
