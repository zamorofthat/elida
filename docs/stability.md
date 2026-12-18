# Stability and Compatibility

This page says how much to rely on each part of ELIDA staying the same between
releases. ELIDA is versioned with [Semantic Versioning](https://semver.org/).

**Today ELIDA is below version 1**, so any release may change any surface;
every breaking change is listed in the changelog under **Breaking**, with the
migration. The levels below describe intent until then.

**From the first stable release the policy on this page is a commitment** for
every 1.x release. It is published now, as a proposal, so that it can be
reviewed before that release is made. Until it is approved it may change.

## Levels

- **Stable:** not broken within a major version. What "broken" means for each
  surface is in the table below. A change that would break one waits for the
  next major version, after the deprecation notice described under
  [Deprecation](#deprecation).
- **Experimental:** works and is tested, but may change or be removed in any
  release. Changes are still listed in the changelog.
- **Not covered:** may change in any release without notice.

## Stable surfaces

| Surface | What is covered |
|---------|-----------------|
| Config file | An existing YAML key keeps its name, type and meaning. A config file that a 1.x release accepts is accepted by every later 1.x release and does the same thing. A new key defaults to the behavior before it existed. |
| Environment variable overrides | An existing `ELIDA_*` variable keeps its name and meaning, and keeps taking precedence over the config file. |
| Session identity | The order in which a session ID is chosen: header, body path, `user` field, then the client-IP fallback. |
| Kill behavior | A killed session is refused until its kill block ends, in each documented mode (`duration`, `until_hour_change`, `permanent`). Kill, terminate and resume keep their meaning in the control API. |
| Failover | When failover is enabled, a session moves to a fallback on the documented conditions, stays there for its lifetime, and the policy that applied on the primary applies on the fallback. |
| Control API (`/control/*`) | Existing endpoints, methods, status codes and response fields keep their name, type and meaning. New endpoints and new fields may appear; a client must ignore fields it does not know. |
| Session detail records | Existing fields of the stored and exported record. New fields may appear. |
| Policy rule names and categories | Existing built-in rule names and their framework categories. |
| Metric and telemetry names | Names documented in [semantic-detection.md](semantic-detection.md) or [integrations.md](integrations.md). Names that are not documented are not covered. |
| Helm chart values | An existing value keeps its name and meaning. A values file that a 1.x chart accepts is accepted by every later 1.x chart. |
| Upgrades | A 1.x release starts on the data and config of any earlier 1.x release. See [What is not promised](#what-is-not-promised) for the other direction. |

## What may change in a minor release

These are not breaking changes:

- A new config key, environment variable, control API endpoint, response
  field, record field, metric or Helm value.
- A built-in rule's patterns, tightened or loosened to fix false positives and
  misses. The rule keeps its name, category and action.
- A new built-in rule in a preset, when it only flags. A new rule that blocks
  or terminates is added to a preset only in a major release, or as a security
  exception (below).
- Log wording, and the wording of error messages returned to clients. Status
  codes are covered; message text is not.

## Experimental

| Surface | What that means |
|---------|-----------------|
| Semantic injection detection | Config keys under `decision.*`, the thresholds, the model artifact and its scores. See [semantic-detection.md](semantic-detection.md). |
| Temporal correlation rules | Shadow and policy correlation shapes. |
| Instruction integrity and provenance | Any rule or setting that reads instruction channels. |
| Panel and M3-lite scoring | `/control/panel` and the scoring behind it. |

An experimental feature is off unless the config turns it on, so a stable
install is not changed by one.

## Not covered

| Surface | Why |
|---------|-----|
| Dashboard | The pages, layout, wording and URLs of the web UI may change in any release. Automate against the control API, which the dashboard itself uses. |
| Go packages under `internal/` | Not importable by other modules. |
| The SQLite schema | Read the data through the control API and the exported record. The tables are migrated forward as needed. |
| Undocumented metric names, log lines and debug endpoints | See the stable metric rule above. |

## Deprecation

A stable surface is removed or changed incompatibly only in a major version,
and only after it has been deprecated:

1. The deprecation is announced in the changelog of a minor release, with what
   to use instead.
2. From that release, ELIDA logs a warning at startup where it can detect the
   deprecated surface in use.
3. The surface keeps working for the rest of that major version. The earliest
   release that can remove it is the next major version.

## Security exceptions

A security fix may change a stable surface in a minor or patch release when
keeping the old behavior would leave installs exposed. This is the only
exception, and it is kept narrow:

- The change is the smallest one that closes the problem.
- The changelog entry is marked **Security**, says what changed and gives the
  migration, including how to restore the old behavior where that is safe to
  offer.
- Where ELIDA can detect a config that depends on the old behavior, it says so
  at startup instead of silently behaving differently.

Examples of what this covers: refusing to start on a config that exposes the
control API without authentication, redacting a field that was returned in
full, or making a built-in rule block where it used to flag because the flag
alone let a credential through.

## What the defaults do

Compatibility covers what a config means, so it matters what the shipped
defaults are. These are covered as stable:

- With no config file, policy enforcement, failover, storage and semantic
  detection are all off. ELIDA proxies and tracks sessions.
- The config that `elida init` writes for a home install watches only: the
  policy engine is on in `audit` mode with the `coding-agent` preset, so
  matches are flagged and recorded and nothing is blocked.
- The config shipped in the release archives, the Linux packages and the
  container image (`configs/elida.yaml`) enforces: `enforce` mode with the
  `standard` preset. In that preset most request-side rules, prompt injection
  included, **flag**: the request is recorded and still forwarded. Rules that
  **block** or **terminate** cover credentials, dangerous tool calls and the
  rate and volume limits. The [policy rules reference](policy-rules-reference.md)
  lists the action of each rule.
- Failover is off until `failover.enabled` is set. Failover between providers
  that speak different API formats is a second opt-in,
  `failover.cross_format.enabled`, and applies only to the backends named in
  `failover.cross_format.allow`.
- The control API listens on loopback.

## What is not promised

- A classification, score or rule match is a probabilistic or pattern-based
  signal, not a guarantee. Shadow and audit modes record evidence and protect
  nothing.
- Content captured by an ELIDA release can only be read back by the same or a
  later release. The on-disk SQLite schema is migrated forward, not backward:
  to go back to an earlier release, restore the database backup taken before
  the upgrade. See [install.md](install.md).
- Session identity derived from a request body or header is client-controlled.
  See the security note in [configuration.md](configuration.md).
- Cross-format failover translates what both formats can express. What a
  translation leaves out is listed in [configuration.md](configuration.md).
