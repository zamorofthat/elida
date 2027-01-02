#!/bin/sh
# End-to-end test of scripts/install.sh against a release built from this
# checkout. It installs into throwaway HOME and ELIDA_HOME folders, so it
# never touches a real install's files; on a machine that already runs an
# installed ELIDA it refuses to run, because the background service has one
# name per user.
#
# Usage: sh scripts/test-install.sh
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
real_home=$HOME

for f in "$real_home/Library/LaunchAgents/com.elida.proxy.plist" "$real_home/.config/systemd/user/elida.service"; do
  if [ -e "$f" ]; then
    echo "an installed ELIDA service exists ($f); not running the installer test here" >&2
    exit 1
  fi
done

work=$(mktemp -d)

# Build before HOME changes: Go keeps its module and build caches under it.
echo "building elida..."
(cd "$root" && go build -ldflags "-X main.Version=0.0.1-ci" -o "$work/elida-v1" ./cmd/elida)
(cd "$root" && go build -ldflags "-X main.Version=0.0.2-ci" -o "$work/elida-v2" ./cmd/elida)

export HOME="$work/home"
export ELIDA_HOME="$HOME/.elida"
export ELIDA_INSTALL_BIN_DIR="$HOME/.local/bin"
export SHELL=/bin/zsh
mkdir -p "$HOME"
elida="$ELIDA_INSTALL_BIN_DIR/elida"
manual_pid=""

stop_manual() {
  if [ -n "$manual_pid" ]; then
    kill "$manual_pid" 2>/dev/null || true
    manual_pid=""
  fi
}

cleanup() {
  stop_manual
  # Any copy this test installed removes the one per-user service.
  for e in "$elida" "$work"/*/.local/bin/elida; do
    if [ -x "$e" ]; then
      "$e" service uninstall >/dev/null 2>&1 || true
    fi
  done
  rm -rf "$work"
}
trap cleanup EXIT

pass() { echo "ok    $1"; }
fail() { echo "FAIL  $1" >&2; exit 1; }

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) fail "unsupported architecture $(uname -m)" ;;
esac

if command -v sha256sum >/dev/null 2>&1; then
  sum() { sha256sum "$1" | cut -d' ' -f1; }
else
  sum() { shasum -a 256 "$1" | cut -d' ' -f1; }
fi

# pack <dir> <version> <path to the elida file>: a release folder holding
# one archive for this platform and its checksums.txt.
pack() {
  mkdir -p "$1/stage"
  cp "$3" "$1/stage/elida"
  chmod +x "$1/stage/elida"
  echo readme > "$1/stage/README.md"
  name="elida_${2}_${os}_${arch}.tar.gz"
  tar -czf "$1/$name" -C "$1/stage" elida README.md
  echo "$(sum "$1/$name")  $name" > "$1/checksums.txt"
  rm -rf "$1/stage"
}

run_install() { sh "$root/scripts/install.sh"; }

pack "$work/rel1" 0.0.1-ci "$work/elida-v1"
pack "$work/rel2" 0.0.2-ci "$work/elida-v2"

# 1. A fresh install.
export ELIDA_INSTALL_BASE_URL="file://$work/rel1" ELIDA_INSTALL_VERSION=0.0.1-ci
run_install || fail "install.sh exited $?"
[ -x "$elida" ] || fail "no binary at $elida"
[ -f "$ELIDA_HOME/config.yaml" ] || fail "no config.yaml"
grep -q '"method": "script"' "$ELIDA_HOME/install.json" || fail "install.json does not record the script method"
grep -q 'added by the ELIDA installer' "$HOME/.zshrc" || fail "no PATH line in .zshrc"
pass "fresh install"

# 2. Without a user service manager (common on CI runners) the install
# still succeeds; ELIDA is then started by hand.
if "$elida" status >/dev/null 2>&1; then
  echo "      (the background service is running)"
else
  echo "      (no background service here; starting ELIDA by hand)"
  "$elida" -config "$ELIDA_HOME/config.yaml" >"$work/manual.log" 2>&1 &
  manual_pid=$!
  i=0
  until "$elida" status >/dev/null 2>&1; do
    i=$((i + 1))
    [ "$i" -lt 30 ] || { cat "$work/manual.log" >&2; fail "ELIDA did not become healthy"; }
    sleep 1
  done
fi

# 3. Healthy.
"$elida" status || fail "elida status exited $?"
pass "elida status is healthy"

# 4. Re-running upgrades in place and never touches the config.
echo "# my edit" >> "$ELIDA_HOME/config.yaml"
before=$(sum "$ELIDA_HOME/config.yaml")
export ELIDA_INSTALL_BASE_URL="file://$work/rel2" ELIDA_INSTALL_VERSION=0.0.2-ci
run_install || fail "the second install.sh run exited $?"
[ "$(sum "$ELIDA_HOME/config.yaml")" = "$before" ] || fail "config.yaml was changed by a re-install"
"$elida" version | grep -q '0.0.2-ci' || fail "the binary was not upgraded: $("$elida" version)"
[ "$(grep -c 'added by the ELIDA installer' "$HOME/.zshrc")" = 1 ] || fail "the PATH line was added twice"
pass "re-install upgrades and keeps the config"

# 5. A download that does not match its checksum installs nothing.
installed=$(sum "$elida")
pack "$work/bad" 0.0.3-ci "$work/elida-v2"
echo "tampered" >> "$work/bad/elida_0.0.3-ci_${os}_${arch}.tar.gz"
export ELIDA_INSTALL_BASE_URL="file://$work/bad" ELIDA_INSTALL_VERSION=0.0.3-ci
if out=$(run_install 2>&1); then fail "a tampered archive was installed"; fi
echo "$out" | grep -qi 'checksum' || fail "the failure does not mention the checksum: $out"
[ "$(sum "$elida")" = "$installed" ] || fail "the binary changed after a failed checksum"
pass "a tampered download is refused"

pack "$work/nosum" 0.0.3-ci "$work/elida-v2"
echo "0000  something-else.tar.gz" > "$work/nosum/checksums.txt"
export ELIDA_INSTALL_BASE_URL="file://$work/nosum"
if out=$(run_install 2>&1); then fail "an archive with no checksum entry was installed"; fi
echo "$out" | grep -qi 'checksum' || fail "the failure does not mention the checksum: $out"
[ "$(sum "$elida")" = "$installed" ] || fail "the binary changed although there was no checksum entry"
pass "a download with no checksum entry is refused"

# 6. A release from before the lifecycle commands is refused, and leaves a
# fresh machine untouched.
printf '#!/bin/sh\necho "an old elida: every word starts a server"\n' > "$work/old-elida"
pack "$work/old" 0.0.0-old "$work/old-elida"
fresh="$work/fresh"
mkdir -p "$fresh"
if out=$(HOME="$fresh" ELIDA_HOME="$fresh/.elida" ELIDA_INSTALL_BIN_DIR="$fresh/.local/bin" \
  ELIDA_INSTALL_BASE_URL="file://$work/old" ELIDA_INSTALL_VERSION=0.0.0-old run_install 2>&1); then
  fail "a release that predates the installer was installed"
fi
echo "$out" | grep -q 'predates' || fail "the failure does not say the release predates the installer: $out"
[ -z "$(ls -A "$fresh")" ] || fail "a refused install left files behind: $(ls -A "$fresh")"
pass "a release that predates the installer is refused"

# 7. Uninstall removes everything but the home folder.
stop_manual
"$elida" uninstall || fail "elida uninstall exited $?"
[ ! -e "$elida" ] || fail "the binary is still there"
[ ! -e "$HOME/Library/LaunchAgents/com.elida.proxy.plist" ] || fail "the LaunchAgent is still there"
[ ! -e "$HOME/.config/systemd/user/elida.service" ] || fail "the systemd unit is still there"
if grep -q 'added by the ELIDA installer' "$HOME/.zshrc"; then fail "the PATH line is still in .zshrc"; fi
[ -f "$ELIDA_HOME/config.yaml" ] || fail "uninstall removed the home folder without --purge"
pass "uninstall removes everything but the home folder"

# 7b. --purge removes ELIDA's own files and nothing else: a file the user put
# in the home folder, or beside the database, is still there afterwards.
purge_home="$work/purge-home"
mkdir -p "$purge_home"
export ELIDA_INSTALL_BASE_URL="file://$work/rel2" ELIDA_INSTALL_VERSION=0.0.2-ci
HOME="$purge_home" ELIDA_HOME="$purge_home/.elida" ELIDA_INSTALL_BIN_DIR="$purge_home/.local/bin" \
  run_install >/dev/null || fail "install.sh exited $? before the purge check"
case "$purge_home" in "$work"/*) ;; *) fail "the purge check is not inside the test folder" ;; esac
mkdir -p "$purge_home/.elida/data"
echo "mine" > "$purge_home/.elida/notes.txt"
echo "mine" > "$purge_home/.elida/data/export.csv"
HOME="$purge_home" ELIDA_HOME="$purge_home/.elida" "$purge_home/.local/bin/elida" uninstall --purge >/dev/null ||
  fail "elida uninstall --purge exited $?"
[ ! -e "$purge_home/.elida/config.yaml" ] || fail "--purge left config.yaml"
[ ! -e "$purge_home/.elida/install.json" ] || fail "--purge left install.json"
[ "$(cat "$purge_home/.elida/notes.txt" 2>/dev/null)" = mine ] || fail "--purge removed a file ELIDA did not create"
[ "$(cat "$purge_home/.elida/data/export.csv" 2>/dev/null)" = mine ] || fail "--purge removed a file beside the database"
pass "uninstall --purge keeps files ELIDA did not create"

# 8. bash on macOS reads only the first of .bash_profile, .bash_login and
# .profile. Creating .bash_profile would silently switch off a .profile the
# user already has, so the PATH line goes into the file bash already reads.
if [ "$os" = darwin ]; then
  bash_home="$work/bash-home"
  mkdir -p "$bash_home"
  echo 'export MY_SETTING=1' > "$bash_home/.profile"
  export ELIDA_INSTALL_BASE_URL="file://$work/rel2" ELIDA_INSTALL_VERSION=0.0.2-ci
  HOME="$bash_home" ELIDA_HOME="$bash_home/.elida" ELIDA_INSTALL_BIN_DIR="$bash_home/.local/bin" SHELL=/bin/bash \
    run_install >/dev/null || fail "install.sh exited $? for a bash user"
  HOME="$bash_home" ELIDA_HOME="$bash_home/.elida" "$bash_home/.local/bin/elida" uninstall >/dev/null ||
    fail "elida uninstall exited $? for a bash user"
  [ ! -e "$bash_home/.bash_profile" ] || fail "the installer created .bash_profile, which hides the user's .profile"
  grep -q 'MY_SETTING' "$bash_home/.profile" || fail "the user's .profile lost its own line"
  if grep -q 'added by the ELIDA installer' "$bash_home/.profile"; then fail "uninstall left the PATH line in .profile"; fi
  pass "a bash user's .profile keeps working"
fi

# 9. Run as root (curl ... | sudo sh), everything would belong to root and
# the user's own elida could not read its config. The installer refuses.
mkdir -p "$work/fakebin" "$work/root-home"
printf '#!/bin/sh\necho 0\n' > "$work/fakebin/id"
chmod +x "$work/fakebin/id"
if out=$(PATH="$work/fakebin:$PATH" HOME="$work/root-home" ELIDA_HOME="$work/root-home/.elida" \
  ELIDA_INSTALL_BIN_DIR="$work/root-home/.local/bin" run_install 2>&1); then
  fail "the installer ran as root"
fi
echo "$out" | grep -q 'sudo' || fail "the refusal does not mention sudo: $out"
[ -z "$(ls -A "$work/root-home")" ] || fail "a refused root install left files behind: $(ls -A "$work/root-home")"
pass "running as root is refused"

echo "all installer checks passed"
