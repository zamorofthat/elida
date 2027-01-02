# Install ELIDA on your computer

This page is for running ELIDA on your own Mac or Linux computer, in front of the AI tools you use there. For servers and teams, see [Deployment](deployment.md) and [Docker](docker.md).

## Install

Paste this into a terminal:

```bash
curl -fsSL https://raw.githubusercontent.com/zamorofthat/elida/main/scripts/install.sh | sh
```

Use the install script on macOS until the Homebrew tap is available and verified.

The install script needs no administrator password and writes nothing outside your home folder; run it as yourself, not with `sudo` (it refuses to run as root). It:

1. downloads the release for your computer and checks it against the release's published checksums, refusing a download that does not match;
2. puts the `elida` command in `~/.local/bin` (and adds that folder to your `PATH` if it is not there already);
3. creates the ELIDA home folder, `~/.elida`, with a ready config;
4. starts ELIDA in the background, and at every login from then on.

When it finishes, open the dashboard:

```bash
elida dashboard
```

## Connect Claude Code or Codex

For a local install, run setup once. **This enables proxy authentication
and restarts ELIDA when the configuration changes.** Finish active requests
first. Other clients using the same proxy will also need credentials.

```bash
elida setup
```

Launch whichever tool you use. Install the tool first and keep your usual
provider credentials. No ELIDA key needs to be copied into a shell profile.

```bash
elida run claude
elida run codex
```

Setup generates separate random keys named `claude-code` and `codex` in
`~/.elida/config.yaml` with owner-only permissions. Keep this file private.
Repeating setup reuses existing keys. It preserves provider settings and
does not change policy mode. Use `elida setup --no-start` to prepare the file
without touching the service. Restart your server to load the new keys.

The launchers use the configured local HTTP port and pass arguments through
to the tool. They supply the proxy key in the launched process environment.
They leave your shell and the tools' settings files unchanged. Use trusted
local tools and avoid printing their environments. Two tools running under
the same OS user can read the same config file.

- Claude Code uses its [custom headers](https://code.claude.com/docs/en/env-vars)
  and its own provider sign-in. Existing unrelated headers are retained.
- Codex uses an [API-key provider](https://developers.openai.com/codex/config-reference)
  and requires `OPENAI_API_KEY`. Each launch supplies a new X-Session-ID.
  This routes Responses API requests. A ChatGPT subscription alone does
  not supply the provider key for this launcher.

Check `elida status` or open `elida dashboard` after sending a request.
If you use TLS, a remote proxy or trusted loopback bypass, configure
your tools and credentials manually.

To verify a task automatically after the tool exits, see [Evaluate an agent run](eval.md). The opt-in `elida setup --eval` enables control authentication and creates separate reporter credentials.

## Point an AI tool at ELIDA without proxy authentication

ELIDA only sees traffic that is sent through it. `elida status` prints the address your tools should use (by default `http://127.0.0.1:8421`):

```bash
# Claude Code
ANTHROPIC_BASE_URL=http://127.0.0.1:8421 claude

# Any OpenAI-compatible tool
OPENAI_BASE_URL=http://127.0.0.1:8421 your-tool
```

A new install only watches: risky requests are flagged and shown in the dashboard, and nothing is blocked. That is the `coding-agent` preset in `audit` mode; see [Policy Engine](security-policies.md) to change it.

## Commands

| Command | What it does |
|---|---|
| `elida setup` | Generate named proxy keys and start or restart ELIDA |
| `elida run claude` / `elida run codex` | Launch a local tool with its own proxy credentials |
| [`elida eval`](eval.md) | Run an independent check and record a task outcome (experimental) |
| `elida status` | Whether ELIDA is running, the address for your AI tools, and the dashboard address |
| `elida dashboard` | Open the dashboard in your browser |
| `elida doctor` | Check the install; each problem comes with the command that fixes it. `--online` also checks for a newer release |
| `elida start` / `stop` / `restart` | Control the background ELIDA |
| `elida logs` | Print the background ELIDA's log. `-f` keeps following it |
| `elida update` | Update to the latest release |
| `elida uninstall` | Remove ELIDA. `--purge` also deletes your config and history |
| `elida init` | Create the home folder and config (the installer runs this for you) |
| `elida service install` / `uninstall` | Add or remove the background service without touching anything else |

If something is not working, start with `elida doctor`.

## What is installed where

| What | Where |
|---|---|
| The `elida` command | `~/.local/bin/elida` (install script) or Homebrew's `bin` folder |
| Config | `~/.elida/config.yaml` |
| Settings saved from the dashboard | `~/.elida/settings.yaml` |
| Session history | `~/.elida/data/elida.db` |
| Logs | `~/.elida/logs/` (capped at about 50 MB) |
| Background service | macOS: `~/Library/LaunchAgents/com.elida.proxy.plist`. Linux: `~/.config/systemd/user/elida.service` |

Set `ELIDA_HOME` to keep the home folder somewhere other than `~/.elida`. It names the ELIDA folder itself, not the folder `.elida` goes in, and it has to be set the same way for every `elida` command and for the installer.

**Ports.** ELIDA listens on this computer only: `127.0.0.1:8421` for AI tools and `127.0.0.1:9421` for the dashboard. If either port is taken when ELIDA is first set up, it uses the next free one; `elida status` always shows the real addresses.

**Editing the config.** `~/.elida/config.yaml` is yours: updates, re-installs and `elida init` preserve it. The optional `elida setup` command edits proxy authentication and may reformat YAML. After editing it, run `elida restart`. Every setting is described in [Configuration](configuration.md).

**Linux without systemd.** ELIDA cannot be installed as a background service there. The installer says so and tells you how to run it yourself: `elida -config ~/.elida/config.yaml`.

## Update

```bash
elida update
```

This downloads the latest release, checks it against the release's checksums, replaces the command, and restarts ELIDA. A failed or incomplete download changes nothing. If you installed with Homebrew, use `brew upgrade --cask elida`, which also restarts ELIDA; `elida update` tells you so. `elida update` only ever replaces the copy the installer placed: run from another copy, such as a build in a source checkout, it changes nothing and points you at the installed one.

## Back up before an update, and go back

An update can change how the session history is stored. The change only ever goes forward: a newer ELIDA reads what an older one wrote, and an older ELIDA must not be started on a database a newer one has opened. So going back means restoring a backup, not just installing the older command.

If you use Redis, follow the [Redis upgrade steps](configuration.md#upgrading-redis-sessions)
before updating. Copying `~/.elida` does not back up Redis. For rollback, restore
the pre-upgrade Redis backup separately and verify outstanding blocks before
allowing traffic.

**Back up** before you update. Stop ELIDA first, so the database is complete on disk:

```bash
elida stop
cp -Rp ~/.elida ~/.elida-backup
elida update
```

The backup holds everything an install keeps: `config.yaml`, `settings.yaml` (changes saved from the dashboard), and `data/elida.db` with your history.

**Go back** to the version you had, with the data you had:

```bash
elida stop
mv ~/.elida ~/.elida-newer            # keep the upgraded copy, do not delete it
cp -Rp ~/.elida-backup ~/.elida
curl -fsSL https://raw.githubusercontent.com/zamorofthat/elida/main/scripts/install.sh | ELIDA_INSTALL_VERSION=0.36.0 sh
```

Put the version you are going back to in place of `0.36.0`. The installer keeps the config it finds and starts ELIDA.

- **How long it takes:** copying the folder and one install; under a minute for a typical history. ELIDA is down for that time.
- **What is lost:** sessions recorded after the backup. They are still in `~/.elida-newer`, and the newer version can read them there, but the older version cannot, and nothing merges the two.
- **What stops a mistake:** the database records the version of its layout. A release that meets a database from a newer one refuses to start and says so in the log, leaving the file untouched. Releases up to 0.36.0 do not make this check and start without complaint, so when going back to one of those the backup is the only protection.
- **In a container or on Kubernetes** the same rule holds: snapshot the volume that holds the database before changing the image tag, and roll back the image and the volume together.

The upgrade and the way back are tested on every change, from each released version listed in `scripts/upgrade-baselines` (`scripts/test-upgrade.sh`).

## Uninstall

```bash
elida uninstall           # keeps ~/.elida (config and history)
elida uninstall --purge   # removes that too
```

It prints everything it removed and everything it kept. `--purge` deletes ELIDA's own files (`config.yaml`, `install.json`, the database and the log files) and then each folder that this left empty. A file ELIDA did not create stays where it is, and the folder with it. It refuses outright if `ELIDA_HOME` is your home folder or a folder above it, or if `config.yaml` there was not written by `elida init`.

With Homebrew, `brew uninstall --cask elida` removes the command and the background service and keeps `~/.elida`; add `--zap` to remove that too.

## Running ELIDA another way

Nothing here replaces the other ways of running ELIDA. `elida -config <file>` starts the server directly, exactly as before, and the [Docker image](docker.md) and the `.deb` and `.rpm` packages are unchanged.
