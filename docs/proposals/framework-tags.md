# Proposal: framework tags on policy rules

**Status:** design agreed 2026-12-08; implemented on `feat/framework-tags`.

## Why

Security teams report by framework: "show every OWASP LLM finding this
month", "which MITRE ATLAS techniques did we see". Competing products lead
with this mapping. ELIDA already has most of the plumbing, but the mapping
is parsed out of free text, covers only some rules, and uses an outdated
numbering.

## Where things stand today

- A violation carries one `FrameworkRef` string
  (`internal/policy/policy.go:207`). It reaches the OCSF finding as
  `analytic.uid` (`internal/telemetry/ocsf.go`), the SQLite history
  (`internal/storage/sqlite.go:49`) and the session detail view
  (`web/src/components/SessionDetailModal.jsx:677`).
- For content rules it is parsed from the description's prefix by
  `frameworkRefFromDescription` (`internal/policy/policy.go:3197`). Only two
  prefixes are recognised: `LLM0n:` becomes `OWASP-LLM0n`, and
  `FIREWALL:` becomes `ELIDA-FIREWALL`. Semantic detection and the anomaly
  detectors set fixed values (`OWASP-LLM01`, `M3-POISSON`, `M3-CUSUM`,
  `M3-SHANNON`).

Three problems follow:

1. **Rules lose their reference.** The ten MCP rules (`MCP-01:` to
   `MCP-10:`) and the `NIST` rules carry a framework ID in their
   description that the parser does not recognise, so their findings
   export with no reference. Of 96 preset rule descriptions, 48 start with
   an OWASP LLM ID.
2. **The OWASP numbering is the 2023 list (v1.1), not the current 2026
   list (released 2026-09-01), and the reference does not say which.** The
   same ID means a different risk in each:

   | ID | ELIDA uses it for (2023 meaning) | 2026 meaning |
   | --- | --- | --- |
   | LLM02 | SQL in a response (Insecure Output Handling) | Sensitive Information Disclosure |
   | LLM06 | Credentials, card numbers (Sensitive Information Disclosure) | Unbounded Consumption |
   | LLM07 | Dangerous tool calls (Insecure Plugin Design) | Misinformation |
   | LLM08 | Shell, destructive file operations (Excessive Agency) | Hidden Context Exposure |
   | LLM10 | Model extraction (Model Theft) | Improper Output Handling |

   A SIEM rule written against the current list files ELIDA's
   `OWASP-LLM07` (a dangerous tool call) under misinformation.

   The MCP rules have the same problem: their `MCP-01` to `MCP-10`
   numbers do not follow the published OWASP MCP Top 10 (2025). ELIDA's
   `MCP-01` is tool poisoning, which OWASP numbers MCP03.
   `docs/policy-rules-reference.md` uses the 2023 names too.
3. **One reference per rule.** A credential in a tool argument is both an
   OWASP LLM risk and a MITRE ATLAS technique; a rule cannot say both.

## Goals

- Every preset rule carries structured framework tags, set in the rule,
  not parsed from its description.
- Each tag names its framework and version, so the 2023 and 2026 OWASP
  lists cannot be confused.
- A rule can carry several tags across frameworks.
- Tags reach every place `framework_ref` reaches today: OCSF findings,
  history, the session detail view, logs. The dashboard can filter by
  framework.
- Operators can tag their own custom rules the same way.

## Non-goals

- Compliance reporting (control coverage, audit evidence packs). Tags are
  the input such a report would need, not the report.
- Mapping to every framework. The first set is OWASP LLM Top 10 (2026),
  OWASP Top 10 for Agentic Applications (2026), OWASP MCP Top 10 (2025)
  and MITRE ATLAS (data version 2026.11).
  NIST AI 600-1 and the EU AI Act can follow on request.

## Anti-goals

- **A tag that changes enforcement.** Tags describe; they never alter
  severity, action or risk.
- **A wrong tag presented as authoritative.** Every mapping is checked
  against the published list, and the source version is in the tag.
- **Breaking existing SIEM rules silently.** Consumers of `analytic.uid`
  get a documented transition (see Compatibility).

## Design sketch

### Config

```yaml
policy:
  rules:
    - name: dangerous_tool_call
      description: "Block dangerous tool calls"
      frameworks:
        - "owasp-llm-2026:LLM03"
        - "owasp-agentic-2026:ASI02"
        - "mitre-atlas:AML.T0053"
```

The IDs above illustrate the form only; the real mapping for each rule is checked against the published lists in delivery step 2.

A tag is `<framework>-<version>:<id>`. Config validation rejects an
unknown framework or an ID that is not on that framework's list, so a typo
fails at startup rather than exporting a bad tag. The known frameworks and
their IDs live in one table in code, next to the source URL and version
each was checked against.

`Rule` gains `Frameworks []string`; `Violation` gains
`Frameworks []string`. Descriptions lose their `LLM0n:` prefixes once the
tags carry the reference.

### OCSF

- MITRE ATLAS tags go in the finding's `attacks` array as techniques, where
  SIEMs already look for ATT&CK-style mappings. (To check against the OCSF
  1.8 schema: the exact object and whether ATLAS IDs are accepted there.)
- All tags also go in `unmapped.frameworks`, as the list above.
- `analytic.uid` keeps carrying one reference during the transition (see
  Compatibility).

### Dashboard and history

- The session detail view shows every tag, not one.
- History stores the list; the Sessions page's Flagged filter can narrow
  to one framework. Filtering by a single ID is left for later.

## Compatibility

`analytic.uid` currently holds strings like `OWASP-LLM07` in the 2023
numbering. For one release it keeps that value, and the release notes say
it is deprecated and why. The release after, it holds the rule's primary
tag in the new form. Stored history keeps its old `framework_ref`; new
records add the list.

## Testing

- Every preset rule has at least one tag, and every tag validates against
  the known-ID table.
- A config with an unknown framework or ID fails validation with a message
  naming the rule and the tag.
- An OCSF finding for a tagged rule carries the ATLAS technique in
  `attacks` and all tags in `unmapped.frameworks`.
- The 2023 → 2026 remapping is a reviewed table, each row checked against
  the published OWASP lists.

## Delivery

1. Known-ID table and validation; `frameworks` on rules and violations.
2. Tag every preset rule; remap OWASP to 2026; fix
   `docs/policy-rules-reference.md`.
3. OCSF, history and dashboard carry the list; the transition for
   `analytic.uid`.

## Open questions

- Which ATLAS techniques fit the behavioural detectors (rate, anomaly,
  tool-chain), which describe sessions rather than an attack technique?
- The MCP rules' names and descriptions keep their `mcpNN_` numbering
  for now; tags carry the published IDs. Renaming the rules would break
  saved `disabled_rules` and custom-rule overrides, so it waits for a
  decision of its own.
