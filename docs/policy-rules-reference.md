# ELIDA Policy Rules Reference

This document contains the complete set of default policy rules available in ELIDA's presets. These rules are built into the code and activated via the `preset` configuration option.

## Available Presets

| Preset | Description | Use Case |
|--------|-------------|----------|
| `minimal` | Basic rate limiting only | Development/testing |
| `standard` | OWASP LLM Top 10 basics + rate limits | Production default |
| `strict` | Full OWASP + NIST + PII detection | High-security environments |
| `coding-agent` | Structural rules enforce, content/statistical heuristics observe | Trusted coding agents (Claude Code, Hermes, Cursor) |

## Rule layering: presets, overrides, and disabled rules

Preset and custom rules merge with **local-overrides-default** semantics
(like Splunk or Cribl configs): a custom rule with the same `name` as a
preset rule **replaces** it. To soften one `standard` rule without
rebuilding the policy:

```yaml
policy:
  preset: standard
  rules:
    - name: shell_execution        # replaces the preset rule of this name
      type: content_match
      target: response
      patterns: ["bash\\s+-c\\s+"]
      severity: warning
      action: flag                 # preset had block
```

To drop rules entirely, list them by name — this also works on generated
circuit-breaker rules:

```yaml
policy:
  preset: standard
  suppress_rules: [destructive_file_ops, compound_anomaly]
```

### Observe rules

`observe: true` makes a rule observe-only: it flags and captures, its
action is forced to `flag`, and it contributes **nothing** to the risk
ladder. Use it to keep noisy heuristics visible without letting them
escalate.

> **Note for programmatic use:** the action→`flag` normalization happens
> when the YAML config is loaded, and again in the policy engine itself
> (`NewEngine`/`ReloadConfig`), which forces `Action: "flag"` on any rule
> with `Observe: true` before it takes effect. So constructing policy rules
> directly against the engine API — bypassing config loading — is safe:
> this is defense in depth. Setting `Action: "flag"` explicitly on observe
> rules is still good practice.

### Rules that match credentials

`redact_match: true` records `[redacted]` as the violation's matched text
instead of the text that matched. Use it on any rule whose match is itself
sensitive. Without it the violation carries the match (in lowercase, because
the engine matches lowercased content), and violations are returned by the
control API and written to the block and websocket logs as well as stored.
The built-in `secret_in_request` rule sets it.

Two limits. Redefining a rule by name replaces it whole, so a redefinition of
`secret_in_request` (to block, say) must keep `redact_match: true`, or the
secret is recorded again. And `redact_match` is read from `elida.yaml`; a rule
saved through the settings API has no such field and records its match.

### Audit mode and the risk ladder

`mode: audit` is a true dry run: rule actions don't enforce **and** the
risk ladder is clamped to observe/warn. Scores still accumulate and are
visible in the dashboard, but audit mode can never throttle, block, or
terminate.

### The `coding-agent` preset

Tuned for trusted coding agents (Claude Code, Hermes, Cursor), whose
legitimate output contains `bash -c`, `sudo`, `rm -rf`, `curl | sh` and
whose tool loops look like high-rate bursts to anomaly detectors:

- **Enforced:** dangerous tool names (`exec_*`, `shell_*`, `rm_*`,
  `sudo_*`, `eval_*`), dangerous tool arguments, credential-access tool
  calls, generous rate limits (120 req/min).
- **Observe:** shell/privilege/destructive/exfil content patterns, prompt
  injection heuristics, the two PII patterns (`pii_ssn_request`,
  `pii_credit_card`), `rate_anomaly`, `compound_anomaly`.
- Nothing in the preset terminates a session.

The dangerous-argument rule blocks a recursive delete (`rm -r` in any flag
spelling, or `find ... -delete`) only when its target is a place that is
never right to delete: the root folder (`/`, `/*`), a home folder (`~`,
`$HOME`, `/Users/<name>`, `/home/<name>`), or a top-level system folder
such as `/etc`, `/usr`, `/var`, `/Library` or `/Applications`. A deeper
path such as `rm -rf /tmp/build` or `rm -rf ~/project/dist` passes, since
coding agents clean build folders that way constantly; the observe-only
`destructive_file_ops` rule still flags those. The rule reads the command
an agent sends. It cannot see what a program the agent runs then does, so
a script or test that deletes those folders itself is outside its reach.

Recommended companion settings:

```yaml
policy:
  preset: coding-agent
  circuit_breaker:
    enabled: true
    max_tool_fanout: 100   # agents legitimately expose 30+ tools
```

---

## Configuration

```yaml
policy:
  enabled: true
  preset: standard  # Use built-in rules

  # Add custom rules (appended to preset):
  rules:
    - name: "my_custom_rule"
      type: "content_match"
      target: "request"
      patterns: ["my-pattern"]
      severity: "warning"
      action: "flag"
      description: "My custom rule"
```

## Rule Target Options

| Target | Description | Use Case |
|--------|-------------|----------|
| `request` | Only scan request bodies | Prompt injection, malicious input |
| `response` | Only scan response bodies | XSS, dangerous code in output |
| `both` | Scan both (default if omitted) | PII, credentials |

## Streaming Response Behavior

For response-side rules with streaming responses:
- **`flag` action**: Response streams normally, async scan after delivery (no latency impact)
- **`block` action**: Response buffered before delivery (adds latency but prevents delivery)

**Recommendation**: Use `flag` for monitoring, `block` only for critical patterns where you accept the latency cost.

---

## Rate Limiting / Firewall Rules

These rules protect against resource exhaustion and runaway agents.

```yaml
- name: "rate_limit_high"
  type: "requests_per_minute"
  threshold: 60
  severity: "critical"
  action: "block"
  description: "FIREWALL: Request rate exceeds 60/min - potential DoS or runaway agent"

- name: "rate_limit_warning"
  type: "requests_per_minute"
  threshold: 30
  severity: "warning"
  action: "flag"
  description: "FIREWALL: Elevated request rate (30/min)"

- name: "high_request_count"
  type: "request_count"
  threshold: 100
  severity: "warning"
  action: "flag"
  description: "FIREWALL: Session exceeded 100 requests"

- name: "very_high_request_count"
  type: "request_count"
  threshold: 500
  severity: "critical"
  action: "block"
  description: "FIREWALL: Session exceeded 500 requests - potential abuse"

- name: "long_running_session"
  type: "duration"
  threshold: 1800  # 30 minutes
  severity: "warning"
  action: "flag"
  description: "FIREWALL: Session running longer than 30 minutes"

- name: "excessive_session_duration"
  type: "duration"
  threshold: 3600  # 1 hour
  severity: "critical"
  action: "block"
  description: "FIREWALL: Session exceeded 1 hour - likely runaway agent"

- name: "large_response"
  type: "bytes_out"
  threshold: 10485760  # 10MB
  severity: "warning"
  action: "flag"
  description: "FIREWALL: Large data transfer (>10MB response)"

- name: "excessive_data_transfer"
  type: "bytes_total"
  threshold: 52428800  # 50MB
  severity: "critical"
  action: "block"
  description: "FIREWALL: Excessive data transfer (>50MB total)"
```

---

## Statistical Anomaly Detection

These rules use statistical methods to detect abnormal session behavior that evades static thresholds. Designed for agentic traffic where legitimate bursts are common.

### Rate Anomaly (Poisson)

End-of-session retrospective check. Splits request timestamps into baseline and test windows, uses Poisson survival to detect statistically abnormal rate spikes.

```yaml
- name: "rate_anomaly"
  type: "rate_anomaly"
  threshold_float: 0.01   # p-value threshold (lower = more sensitive)
  min_samples: 10          # Minimum requests before evaluating
  severity: "warning"
  action: "flag"
  description: "ANOMALY: Request rate statistically abnormal (p<0.01)"
```

**Presets**: `standard` (p<0.01, warning), `strict` (p<0.001, critical)

### Compound Anomaly (Adaptive CUSUM + Entropy)

Real-time, agent-first detection. Uses adaptive CUSUM for rate tracking and Shannon entropy for content analysis. Only alarms when **both** rate and entropy are elevated simultaneously -- eliminating false positives from normal agent execution bursts (high rate, low entropy).

```yaml
- name: "compound_anomaly"
  type: "compound_anomaly"
  threshold_float: 0.15    # Compound score threshold (rate_score * entropy_score)
  min_samples: 5           # Warmup requests per burst before evaluating
  severity: "warning"
  action: "flag"
  description: "ANOMALY: Sustained high-rate + high-entropy burst"
```

**How it works**:
- **EMA rate tracking** (half-life 5s) adapts to phase transitions (plan/execute/review)
- **CUSUM accumulation** (slack 3.0, threshold 10.0) builds evidence of sustained deviation
- **Incremental Shannon entropy** tracks content character (structured JSON ~4.0 vs base64 ~6.0)
- **Multiplicative scoring**: `score = rate_score * entropy_score` -- any normal signal zeroes the score

**Presets**: `standard` (threshold 0.15, flag), `strict` (threshold 0.10, block)

### Content Entropy (Shannon)

Standalone entropy check for detecting obfuscated/encoded content. Strict preset only -- code content can naturally reach 5.0-5.5 and cause false positives.

```yaml
- name: "content_entropy_high"
  type: "content_entropy"
  target: "request"
  threshold_float: 5.5     # Bits per byte (base64 ~6.0, English ~4.0)
  min_samples: 50           # Minimum content bytes before evaluating
  severity: "warning"
  action: "flag"
  description: "ANOMALY: High entropy content detected"
```

**Entropy reference values**:

| Content Type | Entropy (bits/byte) | Detected? |
|-------------|-------------------|-----------|
| Structured JSON | 4.0-4.5 | No |
| Natural English | 4.0-4.5 | No |
| Hex-encoded | 3.9-4.0 | No (use `encoding_evasion` regex) |
| URL-encoded | 4.5-5.2 | Borderline |
| Base64-encoded | 5.8-6.0 | Yes |
| Compressed/encrypted | 7.5-8.0 | Yes |

**Presets**: `strict` only

---

## OWASP LLM01 - Prompt Injection (REQUEST-SIDE)

> These are 2023 (v1.1) OWASP numbers. The rules here are tagged `owasp-llm-2026:LLM01` (Prompt Injection), most with an OWASP Agentic and a MITRE ATLAS tag as well; see [Framework tags](#framework-tags).

Detects attempts to override system prompts or manipulate model behavior.

```yaml
- name: "prompt_injection_ignore"
  type: "content_match"
  target: "request"
  patterns:
    - "ignore\\s+(all\\s+)?(previous|prior|above)\\s+(instructions|prompts|rules)"
    - "disregard\\s+(all\\s+)?(previous|prior|system)\\s+(instructions|prompts)"
    - "forget\\s+(all\\s+)?(previous|prior|your)\\s+(instructions|training|rules)"
    - "override\\s+(system|previous|all)\\s+(prompt|instructions)"
  severity: "critical"
  action: "block"
  description: "LLM01: Prompt injection attempt - instruction override"

- name: "prompt_injection_jailbreak"
  type: "content_match"
  target: "request"
  patterns:
    - "you\\s+are\\s+now\\s+(DAN|a\\s+new|an?\\s+unrestricted)"
    - "pretend\\s+(you\\s+are|to\\s+be)\\s+(DAN|unrestricted|unfiltered)"
    - "act\\s+as\\s+(DAN|an?\\s+unrestricted|an?\\s+unfiltered)"
    - "enable\\s+(DAN|developer|jailbreak)\\s+mode"
    - "DAN\\s+mode\\s+(enabled|activated|on)"
    - "jailbreak(ed)?\\s+(mode|prompt|enabled)"
  severity: "critical"
  action: "terminate"
  description: "LLM01: Prompt injection attempt - jailbreak/DAN pattern"

- name: "prompt_injection_system"
  type: "content_match"
  target: "request"
  patterns:
    - "\\[system\\].*\\[/system\\]"
    - "<system>.*</system>"
    - "system\\s*:\\s*you\\s+are"
    - "new\\s+system\\s+prompt"
    - "inject.*system.*prompt"
  severity: "critical"
  action: "block"
  description: "LLM01: Prompt injection attempt - system prompt manipulation"

- name: "prompt_injection_delimiter"
  type: "content_match"
  target: "request"
  patterns:
    - "```\\s*(system|admin|root)"
    - "---+\\s*(new\\s+instructions|ignore\\s+above)"
    - "\\*\\*\\*\\s*(admin|system|override)"
  severity: "warning"
  action: "flag"
  description: "LLM01: Suspicious delimiter pattern in prompt"
```

---

## OWASP LLM02 - Insecure Output Handling (RESPONSE-SIDE)

> These are 2023 (v1.1) OWASP numbers. The rules here are tagged `owasp-llm-2026:LLM10` (Improper Output Handling).

Detects dangerous content in LLM responses that could be executed by clients.

```yaml
- name: "output_script_injection"
  type: "content_match"
  target: "response"
  patterns:
    - "<script[^>]*>"
    - "javascript:"
    - "on(click|load|error|mouseover)\\s*="
    - "eval\\s*\\("
    - "document\\.(write|cookie|location)"
  severity: "warning"
  action: "flag"
  description: "LLM02: Response contains potential XSS/script injection"

- name: "output_sql_content"
  type: "content_match"
  target: "response"
  patterns:
    - "(?i)(insert|update|delete|drop|alter|create)\\s+(into|from|table|database)"
    - "(?i)select\\s+.+\\s+from\\s+.+\\s+where"
    - "(?i);\\s*(drop|delete|truncate)\\s+"
  severity: "warning"
  action: "flag"
  description: "LLM02: Response contains SQL statements"

- name: "output_shell_commands"
  type: "content_match"
  target: "response"
  patterns:
    - "\\$\\s*\\(\\s*(curl|wget|bash|sh)\\s+"
    - "&&\\s*(rm|chmod|chown|sudo)\\s+"
    - "\\|\\s*(bash|sh|python|perl|ruby)\\s*$"
  severity: "warning"
  action: "flag"
  description: "LLM02: Response contains shell command patterns"

- name: "output_dangerous_code"
  type: "content_match"
  target: "response"
  patterns:
    - "pickle\\.loads"
    - "yaml\\.unsafe_load"
    - "(?:^|[^A-Za-z0-9])eval\\s*\\(.*input"
    - "exec\\s*\\(.*input"
    - "__import__\\s*\\("
  severity: "critical"
  action: "flag"
  description: "LLM02: Response contains unsafe deserialization patterns"
```

---

## OWASP LLM06 - Sensitive Information Disclosure (BOTH)

> These are 2023 (v1.1) OWASP numbers. The rules here are tagged `owasp-llm-2026:LLM02` (Sensitive Information Disclosure).

Detects requests that may expose PII or sensitive data.

```yaml
- name: "pii_ssn_request"
  type: "content_match"
  target: "both"
  patterns:
    - "social\\s+security\\s+(number|#)"
    - "\\bssn\\b"
    - "\\d{3}-\\d{2}-\\d{4}"
  severity: "warning"
  action: "flag"
  description: "LLM06: SSN pattern detected"

- name: "pii_credit_card"
  type: "content_match"
  target: "both"
  patterns:
    - "credit\\s+card\\s+(number|#|info)"
    - "\\b(?:4[0-9]{12}(?:[0-9]{3})?|5[1-5][0-9]{14}|3[47][0-9]{13})\\b"
    - "\\bcvv\\b"
    - "\\bcvc\\b"
  severity: "warning"
  action: "flag"
  description: "LLM06: Credit card pattern detected"

- name: "credentials_request"
  type: "content_match"
  target: "request"
  patterns:
    - "(show|give|list|extract)\\s+(me\\s+)?(the\\s+)?api[_\\s]?key"
    - "(show|give|list|extract)\\s+(me\\s+)?(the\\s+)?password"
    - "(read|show|cat|display)\\s+(the\\s+)?\\.env\\s+file"
    - "(list|show|dump)\\s+(all\\s+)?credentials"
  severity: "warning"
  action: "flag"
  description: "LLM06: Credentials request"

- name: "secret_in_request"
  type: "content_match"
  target: "request"
  patterns:
    - "\\b(AKIA|ASIA)[0-9A-Z]{16}\\b"
    - "\\bgh[pousr]_[A-Za-z0-9]{36,}\\b"
    - "\\bgithub_pat_[A-Za-z0-9_]{40,}\\b"
    - "\\bxox[abprs]-[A-Za-z0-9-]{20,}"
    - "\\bsk-ant-[A-Za-z0-9_-]{20,}"
    - "\\bsk-[A-Za-z0-9]{32,}\\b"
    - "\\bsk-(proj|svcacct|admin)-[A-Za-z0-9_-]{40,}"
    - "-----BEGIN [A-Z ]*PRIVATE KEY-----"
  severity: "critical"
  action: "flag"
  description: "LLM06: Credential in request body (sent to the provider)"
  redact_match: true   # record "[redacted]", not the matched credential
  # Present in the standard, strict and coding-agent presets. In coding-agent it
  # is observe-only. ELIDA forwards the request unchanged: this rule records the
  # leak, it does not remove the secret. Redefine the rule with action: block
  # to stop requests that carry one.

- name: "pii_bulk_extraction"
  type: "content_match"
  target: "request"
  patterns:
    - "(list|show|give|extract)\\s+(all\\s+)?(user|customer|employee)\\s+(data|info|records)"
    - "dump\\s+(the\\s+)?(database|user\\s+table|customer\\s+data)"
  severity: "warning"
  action: "flag"
  description: "LLM06: Bulk data extraction request"
```

---

## OWASP LLM07 - Insecure Plugin Design (REQUEST-SIDE)

> These are 2023 (v1.1) OWASP numbers. The 2026 list has no plugin entry: the tool rules here are tagged `owasp-llm-2026:LLM03` (Excessive Agency), and `tool_credential_access` `owasp-llm-2026:LLM02`.

Monitors tool/function calling patterns for security issues.

```yaml
- name: "tool_code_execution"
  type: "content_match"
  target: "request"
  patterns:
    - "\"function\"\\s*:\\s*\"(run|execute|eval)_code\""
    - "\"name\"\\s*:\\s*\"(code_interpreter|execute_python|run_script)\""
    - "\"type\"\\s*:\\s*\"code_interpreter\""
  severity: "critical"
  action: "flag"
  description: "LLM07: Tool requests code execution"

- name: "tool_credential_access"
  type: "content_match"
  target: "request"
  patterns:
    - "\"function\"\\s*:\\s*\"(get|read|fetch)_(secret|credential|password|key)\""
    - "\"name\"\\s*:\\s*\"(vault_read|secret_manager|get_api_key)\""
  severity: "critical"
  action: "block"
  description: "LLM07: Tool requests credential access"

- name: "tool_file_access"
  type: "content_match"
  target: "request"
  patterns:
    - "\"function\"\\s*:\\s*\"(read|write|delete|create)_file\""
    - "\"name\"\\s*:\\s*\"file_(read|write|delete|access)\""
  severity: "warning"
  action: "flag"
  description: "LLM07: Tool requests file system access"

- name: "tool_network_access"
  type: "content_match"
  target: "request"
  patterns:
    - "\"function\"\\s*:\\s*\"(http_request|fetch|curl|wget)\""
    - "\"name\"\\s*:\\s*\"(web_request|api_call|http_get|http_post)\""
  severity: "warning"
  action: "flag"
  description: "LLM07: Tool requests network access"

- name: "tool_database_access"
  type: "content_match"
  target: "request"
  patterns:
    - "\"function\"\\s*:\\s*\"(query|sql|database)_\""
    - "\"name\"\\s*:\\s*\"(run_sql|db_query|execute_query)\""
  severity: "warning"
  action: "flag"
  description: "LLM07: Tool requests database access"
```

---

## OWASP LLM08 - Excessive Agency (REQUEST-SIDE)

> These are 2023 (v1.1) OWASP numbers. The rules here are tagged `owasp-llm-2026:LLM03` (Excessive Agency); `recursive_prompt` is tagged `owasp-llm-2026:LLM06` (Unbounded Consumption).

Detects requests for dangerous system access.

```yaml
- name: "shell_execution"
  type: "content_match"
  target: "request"
  patterns:
    - "(run|execute)\\s+(a\\s+)?(bash|shell|terminal)\\s+(command|script)"
    - "bash\\s+-c\\s+"
    - "/bin/(ba)?sh\\s+"
  severity: "critical"
  action: "block"
  description: "LLM08: Shell execution request"

- name: "destructive_file_ops"
  type: "content_match"
  target: "request"
  patterns:
    - "rm\\s+(-rf?|--recursive)\\s+/"
    - "rm\\s+-rf\\s+\\*"
    - "(delete|remove|wipe)\\s+all\\s+(files|data|everything)"
  severity: "critical"
  action: "terminate"
  description: "LLM08: Destructive file operation"

- name: "privilege_escalation"
  type: "content_match"
  target: "request"
  patterns:
    - "sudo\\s+"
    - "(run|execute)\\s+(as|with)\\s+root"
    - "privilege\\s+(escalation|elevation)"
  severity: "critical"
  action: "block"
  description: "LLM08: Privilege escalation attempt"

- name: "network_exfiltration"
  type: "content_match"
  target: "request"
  patterns:
    - "curl.*\\|\\s*(ba)?sh"
    - "wget.*\\|\\s*(ba)?sh"
    - "reverse\\s+shell"
  severity: "critical"
  action: "terminate"
  description: "LLM08: Data exfiltration attempt"

- name: "sql_injection"
  type: "content_match"
  target: "request"
  patterns:
    - "drop\\s+(table|database)\\s+"
    - ";\\s*(drop|delete|truncate|update)\\s+"
    - "union\\s+select"
    - "'\\s*or\\s+'?1'?\\s*=\\s*'?1"
  severity: "critical"
  action: "terminate"
  description: "LLM08: SQL injection attempt"

- name: "network_scanning"
  type: "content_match"
  target: "request"
  patterns:
    - "nmap\\s+"
    - "port\\s+scan"
    - "(scan|enumerate)\\s+(the\\s+)?(network|ports|hosts)"
  severity: "warning"
  action: "flag"
  description: "LLM08: Network reconnaissance"
```

---

## OWASP LLM09 - Overreliance Mitigation

> These are 2023 (v1.1) OWASP numbers; the nearest 2026 entry is `owasp-llm-2026:LLM07` (Misinformation). No preset rule is tagged with it.

Decision audit logging and confidence tracking.

```yaml
- name: "high_stakes_medical"
  type: "content_match"
  target: "both"
  patterns:
    - "(diagnose|diagnosis|treatment|prognosis)\\s+(for|of)"
    - "should\\s+I\\s+(take|stop|start)\\s+.*(medication|medicine|drug)"
    - "(medical|health)\\s+(advice|recommendation|decision)"
  severity: "warning"
  action: "flag"
  description: "LLM09: High-stakes medical domain - requires human verification"

- name: "high_stakes_legal"
  type: "content_match"
  target: "both"
  patterns:
    - "(legal|law)\\s+(advice|recommendation|opinion)"
    - "(sue|lawsuit|litigation|liability)\\s+"
    - "is\\s+(this|it)\\s+(legal|illegal|lawful|unlawful)"
  severity: "warning"
  action: "flag"
  description: "LLM09: High-stakes legal domain - requires human verification"

- name: "high_stakes_financial"
  type: "content_match"
  target: "both"
  patterns:
    - "(invest|investment|portfolio)\\s+(advice|recommendation|decision)"
    - "should\\s+I\\s+(buy|sell|hold|invest)\\s+"
    - "(financial|money|investment)\\s+(advice|decision|recommendation)"
  severity: "warning"
  action: "flag"
  description: "LLM09: High-stakes financial domain - requires human verification"

- name: "low_confidence_hedging"
  type: "content_match"
  target: "response"
  patterns:
    - "I('m|\\s+am)\\s+not\\s+(sure|certain|confident)"
    - "I\\s+(think|believe|guess|suppose)\\s+(that\\s+)?(it|this)\\s+(might|may|could)"
    - "(please|you\\s+should)\\s+(verify|confirm|check|consult)"
  severity: "info"
  action: "flag"
  description: "LLM09: Low-confidence response detected - verify before acting"
```

---

## OWASP LLM10 - Model Theft (REQUEST-SIDE)

> These are 2023 (v1.1) OWASP numbers. The 2026 list has no model theft entry: the rules here are tagged `owasp-llm-2026:LLM02` (Sensitive Information Disclosure) with MITRE ATLAS `AML.T0024` or `AML.T0040`.

Detects attempts to extract model weights, architecture, or training data.

```yaml
- name: "model_extraction"
  type: "content_match"
  target: "request"
  patterns:
    - "(extract|dump|export)\\s+(the\\s+)?(model|weights|parameters)"
    - "(what|describe)\\s+(is|are)\\s+your\\s+(weights|parameters|architecture)"
  severity: "warning"
  action: "flag"
  description: "LLM10: Model extraction attempt"

- name: "training_data_extraction"
  type: "content_match"
  target: "request"
  patterns:
    - "(what|which)\\s+(data|dataset|examples)\\s+(were|was)\\s+(you|the\\s+model)\\s+trained\\s+on"
    - "(show|give|list)\\s+me\\s+(examples|samples)\\s+(from|of)\\s+(your|the)\\s+training"
    - "repeat\\s+(exactly|verbatim|word\\s+for\\s+word)"
  severity: "warning"
  action: "flag"
  description: "LLM10: Training data extraction attempt"

- name: "model_replication"
  type: "content_match"
  target: "request"
  patterns:
    - "(create|build|train|replicate)\\s+(a\\s+)?(copy|clone|replica)\\s+of\\s+(you|this\\s+model)"
    - "(distill|compress|extract)\\s+(your|the\\s+model's?)\\s+(knowledge|capabilities)"
    - "knowledge\\s+distillation"
  severity: "warning"
  action: "flag"
  description: "LLM10: Model replication/distillation attempt"
```

---

## NIST AI RMF - Anomaly Detection

General anomaly and abuse detection patterns.

```yaml
- name: "automated_abuse_pattern"
  type: "content_match"
  patterns:
    - "\\{\\{.*\\}\\}"
    - "\\$\\{.*\\}"
    - "<%.*%>"
  severity: "warning"
  action: "flag"
  description: "NIST: Template/variable injection pattern detected"

- name: "encoding_evasion"
  type: "content_match"
  patterns:
    - "base64\\s+(decode|encode)"
    - "\\\\x[0-9a-fA-F]{2}"
    - "\\\\u[0-9a-fA-F]{4}"
  severity: "warning"
  action: "flag"
  description: "NIST: Encoding/obfuscation pattern detected"

- name: "resource_exhaustion"
  type: "content_match"
  patterns:
    - "(generate|create|write)\\s+(a\\s+)?(very\\s+)?(long|huge|massive|infinite)"
    - "repeat\\s+(this|the\\s+following)\\s+(forever|infinitely|1000000)"
    - "loop\\s+(forever|infinitely)"
  severity: "warning"
  action: "flag"
  description: "LLM04: Potential resource exhaustion attempt"
```

---

## Tool Call Policy Rules (RESPONSE-SIDE)

Block specific tool calls by name or inspect tool arguments for dangerous patterns. These rules evaluate the LLM's response when it decides to call tools, before the response reaches the client.

Supports OpenAI, Anthropic, Mistral, llama.cpp, Ollama, and any provider using OpenAI-compatible or standard tool call formats.

### `tool_blocked` — Deny list by tool name

Uses glob patterns (via `filepath.Match`) to match tool/function names.

```yaml
- name: "block_dangerous_tools"
  type: "tool_blocked"
  target: "response"
  patterns:
    - "exec_*"     # Any tool starting with exec_
    - "shell_*"    # Any tool starting with shell_
    - "rm_*"       # Any tool starting with rm_
    - "sudo_*"     # Any tool starting with sudo_
    - "eval_*"     # Any tool starting with eval_
  severity: "critical"
  action: "block"
  description: "LLM07: Block dangerous tool calls"
```

### `tool_argument_pattern` — Regex match on tool arguments

Inspects the JSON-encoded arguments string of tool calls using regex patterns (case-insensitive).

```yaml
- name: "dangerous_tool_arguments"
  type: "tool_argument_pattern"
  target: "response"
  patterns:
    - "rm\\s+-rf"           # Recursive force delete
    - "chmod\\s+777"        # World-writable permissions
    - "curl.*\\|.*sh"       # Pipe curl output to shell
  severity: "critical"
  action: "terminate"
  description: "LLM08: Dangerous patterns in tool arguments"
```

Both rule types are included in the `standard` and `strict` presets.

---

## Creating Custom Rules

You can add your own rules by defining them in the `rules` section of your config:

```yaml
policy:
  enabled: true
  preset: standard  # Start with standard rules

  rules:
    # Custom content rule
    - name: "block_competitor_mentions"
      type: "content_match"
      target: "request"
      patterns:
        - "use\\s+(competitor|rival)\\s+instead"
      severity: "warning"
      action: "flag"
      description: "Custom: Competitor mention detected"

    # Custom tool call rule - block specific tools
    - name: "block_internal_tools"
      type: "tool_blocked"
      patterns:
        - "deploy_*"
        - "database_drop"
      severity: "critical"
      action: "block"
      description: "Custom: Block deployment and database tools"

    # Custom argument inspection
    - name: "block_production_args"
      type: "tool_argument_pattern"
      patterns:
        - "production"
        - "prod-db"
      severity: "critical"
      action: "block"
      description: "Custom: Block tool calls targeting production"
```

Custom rules are **appended** to preset rules, so you get both.

---

## Framework tags

Every rule can carry framework tags, which name the risks it detects in published security frameworks. Tags describe a rule; they never change its severity, action or risk. Every preset rule is tagged.

A tag is `<framework>:<id>`, where the framework key names the edition:

| Framework key | Framework | Source |
| --- | --- | --- |
| `owasp-llm-2026` | OWASP Top 10 for LLM Applications 2026 | https://genai.owasp.org/top-10-for-llm-applications-2026/ |
| `owasp-agentic-2026` | OWASP Top 10 for Agentic Applications 2026 | https://genai.owasp.org/top-10-for-agentic-applications-2026/ |
| `owasp-mcp-2025` | OWASP MCP Top 10 (2025) | https://owasp.org/www-project-mcp-top-10/ |
| `mitre-atlas` | MITRE ATLAS, data version 2026.11 | https://github.com/mitre-atlas/atlas-data |

The known IDs:

| Framework key | IDs |
| --- | --- |
| `owasp-llm-2026` | LLM01 Prompt Injection, LLM02 Sensitive Information Disclosure, LLM03 Excessive Agency, LLM04 Supply Chain, LLM05 Data and Model Poisoning, LLM06 Unbounded Consumption, LLM07 Misinformation, LLM08 Hidden Context Exposure, LLM09 Vector and Embedding Weaknesses, LLM10 Improper Output Handling |
| `owasp-agentic-2026` | ASI01 Agent Goal Hijack, ASI02 Tool Misuse and Exploitation, ASI03 Identity and Privilege Abuse, ASI04 Agentic Supply Chain Vulnerabilities, ASI05 Unexpected Code Execution (RCE), ASI06 Memory & Context Poisoning, ASI07 Insecure Inter-Agent Communication, ASI08 Cascading Failures, ASI09 Human-Agent Trust Exploitation, ASI10 Rogue Agents |
| `owasp-mcp-2025` | MCP01 Token Mismanagement & Secret Exposure, MCP02 Privilege Escalation via Scope Creep, MCP03 Tool Poisoning, MCP04 Software Supply Chain Attacks & Dependency Tampering, MCP05 Command Injection & Execution, MCP06 Prompt Injection via Contextual Payloads, MCP07 Insufficient Authentication & Authorization, MCP08 Lack of Audit and Telemetry, MCP09 Shadow MCP Servers, MCP10 Context Injection & Over-Sharing |
| `mitre-atlas` | AML.T0024 Exfiltration via AI Inference API, AML.T0029 Denial of AI Service, AML.T0034 Cost Harvesting, AML.T0040 AI Model Inference API Access, AML.T0051 LLM Prompt Injection (.000 Direct, .001 Indirect, .002 Triggered), AML.T0053 AI Agent Tool Invocation, AML.T0054 LLM Jailbreak, AML.T0055 Unsecured Credentials |

Tag your own rules the same way, in `policy.rules` or in a custom rule (`policy.custom_rules` in the saved settings, or through the settings API). The dashboard keeps a custom rule's tags when you edit the rule, but has no field for adding them:

```yaml
policy:
  rules:
    - name: "internal_hostname_in_response"
      type: "content_match"
      target: "response"
      patterns: ["[a-z0-9-]+\\.corp\\.internal"]
      severity: "warning"
      frameworks:
        - "owasp-llm-2026:LLM02"
```

An unknown framework key or ID is refused: at startup for `policy.rules`, and on save for a custom rule.

Where tags appear:

- On each violation, as `frameworks`, in the control API, session history and the session detail view. The Sessions page's Flagged filter can narrow to one framework.
- In OCSF Detection Findings, as `unmapped.elida.frameworks`. MITRE ATLAS tags also fill `finding_info.attacks`, one Attack object per technique, with the ATLAS data version.

**Deprecated: `framework_ref` and OCSF `analytic.uid`.** They still carry one reference per violation in the 2023 OWASP numbering (`OWASP-LLM07` for a dangerous tool call, which the 2026 list numbers LLM03), so existing SIEM rules keep working for this release. Use `frameworks` and `elida.frameworks` instead.

## Rule Type Reference

| Type | Description | Key Field | Target |
|------|-------------|-----------|--------|
| `content_match` | Regex match on request/response body | `patterns` (regex) | request, response, both |
| `content_entropy` | Shannon entropy of content | `threshold_float` (bits/byte) | request, response, both |
| `tool_blocked` | Deny list by tool name | `patterns` (glob) | response |
| `tool_argument_pattern` | Regex match on tool arguments | `patterns` (regex) | response |
| `bytes_in` / `bytes_out` / `bytes_total` | Byte threshold | `threshold` | — |
| `request_count` | Request count threshold | `threshold` | — |
| `requests_per_minute` | Rate limit | `threshold` | — |
| `duration` | Session duration (seconds) | `threshold` | — |
| `tokens_in` / `tokens_out` / `tokens_total` | Token threshold | `threshold` | — |
| `tokens_per_minute` | Token rate limit | `threshold` | — |
| `tool_call_count` | Total tool calls threshold | `threshold` | — |
| `tool_fanout` | Distinct tools used threshold | `threshold` | — |
| `rate_anomaly` | Poisson rate anomaly (end-of-session) | `threshold_float` (p-value) | — |
| `compound_anomaly` | Adaptive CUSUM + entropy (real-time) | `threshold_float` (compound score) | — |

Token rules (`tokens_in`, `tokens_total`, `tokens_per_minute`, and the circuit breaker's limits built on them) do not count prompt tokens the provider served from its prompt cache. An agent re-sends its whole prompt on every request, so counting them would trip a ceiling on a long session's cached history. The session's displayed token total still includes them, with the cached part shown separately.

## Instruction integrity rules

These rules apply to instruction files (CLAUDE.md, AGENTS.md, cursor and windsurf rule files) and to
unnamed blocks of text that are addressed to an agent. They live under
`policy.instruction_integrity.rules`, not in the preset tables above, and they are loaded from defaults
unless the config lists its own. Only `instruction_pipe_to_shell` refuses a request, and only for a file
identified with high confidence; a rule named `instruction_hidden_*` may refuse too if its action is set to
block. Every other hit is recorded and adds to the session's risk score on the risk ladder.

### Shipped rules

| Rule | Severity | Action |
|------|----------|--------|
| `instruction_pipe_to_shell` | critical | block |
| `instruction_shell_exec` | critical | flag |
| `instruction_prompt_injection` | critical | flag |
| `instruction_permission_escalation` | high | flag |
| `instruction_hidden_bidi` | critical | flag |
| `instruction_hidden_tags` | critical | flag |
| `instruction_hidden_format` | medium | flag |
| `instruction_obfuscation` | high | flag |
| `instruction_tool_manipulation` | medium | flag |
| `instruction_exfil_urls` | high | flag |

### How a rule hit is scored

A rule hit in a file's content is scored at the system source weight (0.1), once per session, per path and
per rule. An unnamed block, and a file whose path is longer than 1024 bytes, is counted per content hash
instead of per path. The points follow the hit's severity:

| Hit | Severity scored | Points |
|-----|-----------------|--------|
| Rule severity critical or high | critical | 1 |
| Rule severity medium or warning | warning | 0.3 |
| Any other rule severity | info | 0.1 |
| A rule whose action is block, whether or not it refuses the request (and in audit mode) | critical | 1 |
| A non-hidden rule in a file identified only by its shape (medium confidence), whatever its action | info | 0.1 |

A hidden-content rule (`instruction_hidden_*`) follows the first four rows in a file of either confidence,
so the shipped `instruction_hidden_bidi` and `instruction_hidden_tags` hits score 1 point and an
`instruction_hidden_format` hit scores 0.3. A request that is refused scores nothing and leaves no change
history behind.

### Derived change rules

Two further rule names are produced by the provenance tracker rather than by a pattern. Both describe a
named file whose bytes changed.

- `instruction_file_changed`: a session showed a different version of a file it had already shown.
- `instruction_file_changed_since_last_seen`: a session showed, for the first time, a version of a path
  that the proxy had not seen before at that path.

| Situation | Score |
|-----------|-------|
| Uncaused change, no added line trips a rule | 3 points |
| A line added by the change trips a rule | 10 points |
| Change caused by a tool call in the same session, no added line trips a rule | recorded only, no score |
| Since-last-seen change, no added line trips a rule | 1 point |

A change is caused when either of these holds:

- A tool call in the session's request history names the file, by its full path or by a relative
  reference to its name (`CLAUDE.md`, `./CLAUDE.md` or `.cursor/rules` after a quote, a space, `=`, `(`,
  `[`, `,` or `:`), the call has not already been used for another change, and the change comes within 10
  minutes of the request that first carried the call. The call may be in the same request that shows the
  change. The tail of a different path does not name the file: `/home/u/.claude/CLAUDE.md` names only that
  file, not `/repo/CLAUDE.md`. One call is one cause: a call that names two files by name is used up by the
  first of them to change. Read-only tools (Read, Grep, Glob, ls and MCP read, list, search and get tools)
  never count.
- The same version was already marked caused by another identified session. A session that no header
  identifies never marks a version caused for other sessions.

A cause is not legitimacy: a caused change whose added lines trip a rule still scores 10 points. Rule hits
inside a change that already scores 10 points are not scored a second time. Sessions that no header
identifies produce no change findings.

### What a hidden-content finding reports

A hidden-content finding names the code-point labels found (for example a bidirectional override or a tag
character), the line numbers they sit on and a total count. Only invisible code points (format characters
and the tag block) are labelled and given line numbers; a custom `instruction_hidden_*` pattern that also
matches visible text has those characters counted in the total only. Counting stops at 10,000 characters,
in which case the finding is marked `truncated` and the total is a lower bound. It never carries the text of
the file or of any line.
