# Install ELIDA on your computer

This page is for running ELIDA on your own Mac or Linux computer, in front of the AI tools you use there. For servers and teams, see [Deployment](deployment.md) and [Docker](docker.md).

## Install

Paste this into a terminal:

```bash
curl -fsSL https://raw.githubusercontent.com/zamorofthat/elida/main/scripts/install.sh | sh
```

Or, on a Mac with Homebrew:

```bash
brew install --cask zamorofthat/tap/elida
elida init && elida start
```

Either way you get the same `elida` command. The install script needs no administrator password and writes nothing outside your home folder. It:

1. downloads the release for your computer and checks it against the release's published checksums, refusing a download that does not match;
2. puts the `elida` command in `~/.local/bin` (and adds that folder to your `PATH` if it is not there already);
3. creates the ELIDA home folder, `~/.elida`, with a ready config;
4. starts ELIDA in the background, and at every login from then on.

When it finishes, open the dashboard:

```bash
elida dashboard
```

## Point an AI tool at ELIDA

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
| Session history | `~/.elida/data/elida.db` |
| Logs | `~/.elida/logs/` (capped at about 50 MB) |
| Background service | macOS: `~/Library/LaunchAgents/com.elida.proxy.plist`. Linux: `~/.config/systemd/user/elida.service` |

Set `ELIDA_HOME` to keep the home folder somewhere other than `~/.elida`.

**Ports.** ELIDA listens on this computer only: `127.0.0.1:8421` for AI tools and `127.0.0.1:9421` for the dashboard. If either port is taken when ELIDA is first set up, it uses the next free one; `elida status` always shows the real addresses.

**Editing the config.** `~/.elida/config.yaml` is yours: ELIDA never overwrites it, including on update or re-install. After editing it, run `elida restart`. Every setting is described in [Configuration](configuration.md).

**Linux without systemd.** ELIDA cannot be installed as a background service there. The installer says so and tells you how to run it yourself: `elida -config ~/.elida/config.yaml`.

## Update

```bash
elida update
```

This downloads the latest release, checks it against the release's checksums, replaces the command, and restarts ELIDA. A failed or incomplete download changes nothing. If you installed with Homebrew, use `brew upgrade --cask elida`; `elida update` tells you so.

## Uninstall

```bash
elida uninstall           # keeps ~/.elida (config and history)
elida uninstall --purge   # removes that too
```

It prints everything it removed and everything it kept. With Homebrew, run `elida uninstall` first and then `brew uninstall --cask elida`.

## Running ELIDA another way

Nothing here replaces the other ways of running ELIDA. `elida -config <file>` starts the server directly, exactly as before, and the [Docker image](docker.md) and the `.deb` and `.rpm` packages are unchanged.
