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

## Free-form Go repairs

**Decision — keep feedback opt-in.** Two local models wrote their own Go implementations for eight historical ELIDA bugs. The short diagnostic codes led to zero additional passing repairs. In one follow-up, a specific observation about a failing field helped the model produce a verified fix.

### Initial repairs

Each task included the issue, broken code, signature and supporting types. The models could write replacement functions and helpers. They had no list of patches, reference implementation or hidden tests. The initial attempt allowed one retry with compiler feedback.

| Task | Historical fix | Qwen2.5 7B | Gemma 4 12B |
|---|---|---|---|
| Preserve a provider URL prefix and escaping | `560bc9e` | Failed tests | Failed tests |
| Extract nested tool calls exactly once | `57cc5a8` | Compile error | Failed tests |
| Merge forwarded and flagged request captures | `64a8434` | Compile error | Failed tests |
| Choose the same matching replica | `3f6d0e8` | Compile error | Passed |
| Deep-copy flagged session snapshots | `300b0dc` | Failed tests | Failed tests |
| Avoid phantom statistics after a panel member panics | `869ea9a` | Failed tests | Passed |
| Count discarded entries on session restore | `0458b41` | Compile error | Passed |
| Reassemble streaming usage lines across reads | `00c3189` | Compile error | Failed tests |

The harness extracted or reduced the affected code into isolated tasks, including simplified data types. Every starting version failed its intended check and every reference implementation passed. All generated patches ran in disposable Linux containers with Go 1.27.5, no network, no host workspace and resource limits. A second set of tests checked additional inputs. All three initial passes survived those checks.

The three passing edits also passed the full router, panel and session package tests in a disposable copy of `3f6d0e8`, which has the model-selection signature used in the task. The router and panel functions were substituted directly. For restore, a small adapter assigned the generated helper's four fields inside the real session constructor. No generated patch was applied to the working tree.

### Matched retries

For each initial failure that compiled and received a diagnosis, both arms saw the same failed patch supplied by the local runner. The control received `test_failure`. The other arm received the code from `{{ELIDA_DIAGNOSTIC}}` through [ELIDA's evaluation CLI](../../docs/eval.md#verifier-diagnostics-and-corrections). Each pair used the same seed. Two seeds per task reversed the launch order. Compile failures stayed in the initial totals and had no compatible diagnostic code.

| Model | Initial passes | Tasks retried | Generic feedback | Diagnostic code |
|---|---|---|---|---|
| Qwen2.5 7B | 0/8 | 3 | 0/6 | 0/6 |
| Gemma 4 12B | 3/8 | 5 | 0/10 | 0/10 |

Ten of the sixteen matched retries produced identical code in both arms. The remaining six changed the code without passing. The two models saw different subsets of failures, and the repeated seeds reuse tasks. Neither arm produced a passing retry eligible for action recall in this study.

Four Gemma capture-merge retries passed the original Go regression file but failed the hidden tests. They lost the known HTTP status from the flagged record when the forwarded record had status zero. The [new regression](../../internal/storage/merge_captures_test.go) rejected all four and passed with the repository implementation.

### Separate snapshot reproduction

After reviewing the failures, we selected one snapshot case for a follow-up with Gemma. A separate probe changed `Semantic.Model` on a cloned violation and observed the same change in the original. With the same failed patch and seed, `state_error` alone failed. Adding the observed behavior produced a deep copy that passed the primary, additional and reproduction checks on the reduced types. The runner supplied the observation directly. ELIDA stored only a verified `copy_before_mutation` action and the original failure reference.

Two further matched retries compared citing a successful repair with supplying the action code from that repair. Both conditions failed twice. This is one selected example. The observation and code labels need a prospective comparison on new tasks before drawing conclusions about productivity.

### Evidence and limits

The main study used 48 sessions and 58 model requests. The separate reproduction used seven sessions and seven requests. All 55 sessions had unique IDs, and independent rescoring reproduced every primary verdict. Private evidence includes the generated patches, compiler attempts, verifier results, trial references, digests and test logs.

The local models used Q4_K_M weights, temperature 0.25 and up to 950 output tokens per request. A local adapter used ELIDA's Codex launcher interface. These results measure constrained, function-level coding with local models. Hosted Codex and Claude Code, interactive repository navigation and end-to-end developer productivity remain untested.

## Structured failure evidence on new Go tasks

**Keep recall experimental.** Adding one [verifier observation](../../docs/eval.md#structured-failure-evidence) helped Gemma preserve JSON numbers on two tries at the same bug. Both patches dropped trailing content on a later check. We found no fully correct additional repair across all checks.

### Tasks and scoring

The two local models wrote Go functions for eight other bugs from ELIDA history. These are reduced examples with the issue, starting code, supporting types and available imports. Neither model saw hidden checks or a reference solution. Before inference, each starting function failed the intended assertion, and each reference passed both the primary suite and a separate held-out suite.

| Historical change | Qwen2.5 7B initial | Gemma 4 12B initial |
|---|---|---|
| Audit-mode action ceiling (`44bb470`) | Pass | Pass |
| Preserve malformed UTF-8 bytes (`4e78c1e`) | Failed | Pass |
| JSON number precision (`91cdd13`) | Failed | Failed |
| Rule overrides (`f329f5a`) | Failed | Pass |
| Cached token ceiling (`0bdfdf7`) | Pass | Pass |
| Maximum reported severity (`1b7d4f7`) | Pass | Pass |
| Skipped block accounting (`c2214cb`) | Unclassified failure | Unclassified failure |
| HTML character references (`97e3241`) | Failed | Pass |

The verifier had an exact observation for five of seven failed attempts across four distinct tasks. The two remaining failures stayed in the initial totals. Each eligible failure got two pairs of fresh sessions, with seeds 954 and 2204 and alternating launch order. Both sides received the same task, prior failed code supplied by the runner and `{{ELIDA_DIAGNOSTIC}}`. Only one received `{{ELIDA_EVIDENCE}}`. For JSON precision this added “With a large number, expected numeric value unchanged but observed changed.”

Each attempt allowed one compiler retry and up to 950 output tokens per request. The Q4_K_M models ran locally at temperature 0.25 via the Codex launcher adapter. The initial seed was 721. Generated functions ran in disposable offline Go containers. Passing required the same code to pass both frozen suites.

| Model | Initial | Diagnostic alone | Diagnostic plus observation |
|---|---|---|---|
| Qwen2.5 7B | 3/8 | 0/8 | 0/8 |
| Gemma 4 12B | 6/8 | 0/2 | 2/2 |
| Total | 9/16 | 0/10 | 2/10 |

Six pairs produced identical final code. In the JSON task, both Gemma retries with the observation enabled `UseNumber`, then needed compiler feedback. The diagnostic-only retries decoded generic numbers through floating point. The observation group used 16 requests versus 13 for diagnostics alone. Each model retried its own eligible failures. Repeated seeds on a single task provide little evidence of general improvement.

All 36 sessions and 46 requests were accounted for. A separate pass recompiled the submitted patches and reproduced all primary results. The held-out checks rejected none of the primary passes. A replay against the final CLI matched every saved verdict and prompt digest after a validation change for inconsistent records.

### Additional whole-document check

Review of the JSON fixes prompted a new test **after** scoring. Both successful patches and the historical reference accepted the first JSON value of `{} []` and silently discarded the rest. A separate regression test reproduced this on the original repository redactor. The older function before the precision fix rejected the trailing data. Including this additional check leaves **0/10** complete fixes in each retry group. The original scores above remain unchanged.

We gave Gemma the whole-document bug as a separate task with an explicit requirement to preserve number precision. Its new implementation passed both follow-up suites after compiler feedback. On further inspection, it used `Decoder.More` to detect trailing data. A check of all 128 single-byte ASCII suffixes on `{}` and `[]` showed it still accepted extra closing braces and brackets. This one session and two requests are outside the comparison above.

The most useful next test is to give the verifier a broader set of independent regressions before inference, including preservation of working behavior. A successful check of the originally reported symptom can miss a regression elsewhere in the function.
