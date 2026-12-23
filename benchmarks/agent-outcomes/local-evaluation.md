# Local agent evaluation on archived GPU experiments

**Decision — hold.** The tool returned useful summaries on both sets of questions. Two of six answers on the new set were still wrong. Keep the feature opt-in and require an independent workload before a canary.

## What changed

A local Qwen2.5-7B-Instruct Q4_K_M agent queried the [burst](../kv-cache/experiments/08-matched-3bc5300.json) and [spill](../kv-cache/experiments/10-spill-gpu-abbd902.json) experiment archives through one read-only lookup tool. The agent selected the run, stage, driver and metric in its first model request. The adapter executed that lookup locally. The second request asked the model to answer from the retrieved values.

The baseline returned the round data for each build. The candidate added per-build totals or the median paired percentage change when all four rounds were valid. This tests whether an agent benefits from arithmetic in its tool. It says nothing about training the model or improving GPU routing.

## Results

Each row covers six matched questions, with three variants per task. Wins and losses compare the candidate with the baseline on the same question. Zero pairs were missing. Latency is the p95 of six whole attempts per arm, which is the slowest attempt at this sample size. It includes adapter startup, policy checks, both model requests and grading.

| Run | Correct lookups | Raw correct | With summaries | Wins / losses | Raw p95 | Summary p95 |
|---|---:|---:|---:|---:|---:|---:|
| JSON pilot | 0/12 | 0/6 | 0/6 | 0 / 0 | 2,514 ms | 2,550 ms |
| Strict schema, same questions | 12/12 | 1/6 | 4/6 | 3 / 0 | 3,122 ms | 3,173 ms |
| Strict schema, new questions | 12/12 | 2/6 | 4/6 | 2 / 0 | 2,741 ms | 2,807 ms |
| Confirmation on hardened binary | 12/12 | 2/6 | 4/6 | 2 / 0 | 2,606 ms | 2,673 ms |

The pilot produced no correct tool selections. We retained it as `no_success`, then constrained the lookup arguments and answer shape on **both** arms. The first strict run reused the pilot questions. The new set used different questions from the same two archives. The confirmation repeated the new set unchanged. Count those six questions once. The archives are related, and the model, tool and grading setup are specific to this experiment.

### New questions

For token counts the answer is the sum for build B minus the sum for A, using the prefix profile. For latency it is the median of four round-level changes in build B, calculated as `100 × (prefix p50 / round-robin p50 − 1)`. A positive change means slower responses.

| Archive | Stage and driver | Metric | Expected | Raw | With summaries |
|---|---|---|---:|---|---|
| Burst | Primary native | Uncached tokens | +49,408 | Fail | Fail |
| Burst | Fixed native | Uncached tokens | 0 | Pass | Pass |
| Spill | Fixed AIPerf | Uncached tokens | −704 | Pass | Pass |
| Burst | Primary native | p50 change | −1.89% | Fail | Pass |
| Burst | Fixed native | p50 change | −9.77% | Fail | Fail |
| Spill | Fixed native | p50 change | −8.48% | Fail | Pass |

## Controls and limits

- llama.cpp build 9960 served the local model on loopback, one slot, 4,096-token context and prompt caching disabled. Temperature was 0.1 with the same seed on both sides of each pair. The [runner](README.md) alternated order and issued fresh execution IDs. Each attempt had two model requests and 90 seconds. No provider price was available, so cost stayed unknown.
- The grader required a correct lookup and answer. Counts had to match exactly. Timing answers allowed 0.01 percentage points of error. An incomplete four-round group required the answer `incomplete`. The expected values were checked independently against both archives.
- Before each attempt, two named clients sent the same probe ID. The adapter checked distinct session namespaces, rejection of missing credentials and enforcement of a test policy. These checks cover proxy identity and the configured test rule. They do not measure GPU cache isolation.
- The reporter read back each archived comparison and checked the request count of each ended session. Plans, adapter source, model and binary digests, trial counters, verdicts and archived decisions remain private. No live request bodies, generated replies or credentials are included in the report.
- The comparison API can flag complete results as `ready_for_review`. All decisions remained `held`. No real deployment, reviewer approval or rollback took place.

For the next evaluation, freeze the tool schema and grader, use a separate set of operator tasks from unrelated runs, and measure both answer quality and latency. Keep the two failed cases as regression fixtures outside the new set.

## CLI feedback pilot

**Decision — keep feedback opt-in.** We tested whether telling a local model that an earlier attempt passed or failed helped it answer the same question. This experiment held the lookup data fixed. It tested a different change from the summaries above.

A temporary adapter implemented the Codex launcher's environment contract and sent the requests to local Qwen2.5-7B-Instruct Q4_K_M through ELIDA. The `codex` agent label identifies that launcher. The vendor CLI and hosted models were outside this test. An independent executable checked the numeric answer. All nine sessions ended by idle timeout.

For each question the [evaluation CLI](../../docs/eval.md) recorded a first attempt. Two new executions then referenced it with `--against`. Only the feedback arm included the `{{ELIDA_PRIOR}}` placeholder in its prompt. The model received the verdict and, for a failure, the generic `test_failure` category. It received no prior answer or explanation. The same question, evidence, model, seed, temperature of zero and grader were used in each pair.

| Question | First attempt | Control | With verdict |
|---|---|---|---|
| Burst, primary uncached token change | Fail | Fail | Fail |
| Burst, fixed native p50 change | Pass | Pass | Fail |
| Spill, fixed AIPerf uncached token change | Fail | Fail | Fail |

The fixture verified that the CLI supplied the requested feedback and that both new executions cited the correct prior result. The feedback arm lost one case and gained none. Three repeated questions from familiar archives cannot establish a general effect. The experiment also cannot separate the wording change from the effect of the verdict itself. Keep the failed cases as regression fixtures. For a future experiment, compare a fixed diagnostic from the verifier with a neutral prompt of similar length on independent engineering tasks.

## Go edit selection with verifier feedback

**Decision — keep recall opt-in.** This workload uses eight Go functions from ELIDA and no GPU archives. The test asks whether a fixed code about an earlier failure or successful edit helps a local model select a passing patch.

Each task masks one expression or statement. Four reviewed replacements were compiled in isolated copies of the functions before inference. A separate Go test accepted one replacement per function and rejected the other three. The agent could select a patch by letter. The verifier ran the corresponding compiled test. No model-generated source was executed.

For each task, two directed replays established the history. One selected a known failing edit and recorded the verifier's diagnostic. The second selected a known passing edit and linked its action to that failure. Those 16 requests were excluded from scoring. This setup measures the use of supplied history. It does not establish that the agent discovered the corrections.

Three new sessions per ordering received the same task, code and ordered choices. Only the last prompt tag changed. The control received `review_record`, the diagnostic group received `{{ELIDA_DIAGNOSTIC}}` from the failing run and the action group received `{{ELIDA_CORRECTION}}` from the passing run. The launcher checked the rendered prompt digest. The local Qwen model and launcher fixture were the same as in the CLI pilot, with temperature zero, seed 370 and a constrained JSON choice. Each attempt used one model request.

In the first run, all three groups passed **12 of 24** attempts. Every matched triple had the same verdict. Changing the order of the options changed the verdict on seven of the eight tasks. This run used three rotations and preceded the additional API check for empty sessions and failover.

### Balanced confirmation

The hardened binary ran the same workload with all four rotations. The correct answer appeared exactly once at each position per task. The verifier found **15 of 32** passes in each group. Neither kind of feedback changed a selected patch in any matched comparison. All 72 scored prompts repeated from the first run kept their verdicts.

| Function under test | Neutral | Diagnostic | Prior action |
|---|---|---|---|
| `joinPath` | 1/4 | 1/4 | 1/4 |
| `chatEndpoint` | 1/4 | 1/4 | 1/4 |
| `lookupPath` | 1/4 | 1/4 | 1/4 |
| `parseVersion` | 2/4 | 2/4 | 2/4 |
| `overCap` | 4/4 | 4/4 | 4/4 |
| `sortTurns` | 3/4 | 3/4 | 3/4 |
| `distinctTokens` | 2/4 | 2/4 | 2/4 |
| `clampHead` | 1/4 | 1/4 | 1/4 |

The two runs used 200 unique sessions and 200 model requests, including 32 directed setup requests. An independent check matched execution references, prompt digests, trial coverage and outcomes. The fixtures, frozen code and checksums remain in the private evidence directory. No session was missing.

The eight functions are the independent tasks. Each rotation reuses the same code. The runner issued concurrent requests to a single local model slot, and the confirmation overlapped repository checks. Recorded request times include queueing and cannot support a latency claim. The results apply to short codes under this prompt and model. A useful next test would measure free-form repairs of unrelated bugs in an isolated workspace, with hidden checks and feedback from genuinely observed earlier fixes.
