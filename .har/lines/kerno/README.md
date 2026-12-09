# Kerno backend validation

In ELIDA this line is opt-in and not required: it never gates `verify --full`
or a commit. The suite is the local, gitignored `.kerno/scenarios`, which
`.har/hooks/post-launch.sh` copies into each slot. Run `kerno init` in the
slot's work dir (it stops any other Kerno agent on the machine), then:
`har line gate validate --line kerno --agent <id>`. See `.har/README.md`.

A HAR **factory line**: an ordered program of stations plus a cumulative gate.

A line is not a verification plugin. Installing it registers stages but never
adds them to `verificationStages` — default `har env verify --full` stays
exactly as fast as it was. Line gate stages run on demand:

```bash
har line gate validate --line kerno
```

If a check should gate *every* verify, it belongs in a verification plugin
(`har plugin create` / `har env add-plugin`), not here.

## Layout

```text
kerno/
├── line.manifest.json   # kind: line — what `har line add` applies
├── line.json            # the program: stations, gate, handoff
└── README.md
```

## Stations

1. `validate`

## The ratchet

`gate.stages[].fromStation` tags a stage as required at that station **and
every later one**. Adding a station must never drop an earlier station's
stages — that is what `gate.cumulative: true` means, and it is contract.

## Install channels

```bash
har line add kerno                        # this repo (.har/lines/kerno)
har line add ./kerno                      # local path
har line add github:acme/kerno            # git
har line add @acme/kerno                  # npm
```

Publishing needs no format change: add a `package.json` and push.
