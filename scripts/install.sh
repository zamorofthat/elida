#!/bin/sh
# Install ELIDA on macOS or Linux:
#
#   curl -fsSL https://raw.githubusercontent.com/zamorofthat/elida/main/scripts/install.sh | sh
#
# It downloads the latest release for this computer, checks it against the
# release's checksums, puts the `elida` command in ~/.local/bin, creates
# ~/.elida, and starts ELIDA in the background. It needs no administrator
# password and writes nothing outside your home folder. Running it again
# upgrades ELIDA and keeps your config. To remove everything: elida uninstall
#
# Environment (all optional):
#   ELIDA_INSTALL_VERSION   install this version instead of the latest (e.g. 1.2.3)
#   ELIDA_INSTALL_BASE_URL  folder URL holding the archive and checksums.txt
#   ELIDA_INSTALL_BIN_DIR   where to put the command (default: ~/.local/bin)
#   ELIDA_HOME              ELIDA's home folder (default: ~/.elida)
set -eu

repo="zamorofthat/elida"
# A binary that has the init/start/status commands contains this string
# (CapabilityMarker in internal/cli/cli.go). Older releases treat every word
# as "start a server", so they cannot be asked by running them.
marker="elida-cli-capability:lifecycle-v1"
path_marker="# added by the ELIDA installer"

say() { printf '%s\n' "$*"; }
die() {
  printf 'ELIDA was not installed: %s\n' "$*" >&2
  exit 1
}

# main runs only once the whole script has been read, so a download cut off
# part-way cannot run half an install.
main() {
  need curl
  need tar
  need uname

  # As root (curl ... | sudo sh) the command, the config and the background
  # service would all belong to root, and your own account could not use them.
  if [ "$(id -u)" = 0 ]; then
    die "do not run this installer with sudo or as root. ELIDA installs into your own home folder and needs no administrator password: run the same command again without sudo."
  fi

  case "$(uname -s)" in
    Darwin) os=darwin ;;
    Linux) os=linux ;;
    *) die "this installer supports macOS and Linux. On $(uname -s), run ELIDA with Docker: https://github.com/$repo#readme" ;;
  esac
  case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    arm64 | aarch64) arch=arm64 ;;
    *) die "this installer supports 64-bit Intel/AMD and ARM computers, not $(uname -m). Run ELIDA with Docker: https://github.com/$repo#readme" ;;
  esac

  version="${ELIDA_INSTALL_VERSION:-}"
  if [ -z "$version" ]; then
    latest=$(curl -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/$repo/releases/latest") ||
      die "could not reach GitHub to find the latest release. Check your internet connection and try again."
    version=${latest##*/}
    case "$version" in
      v[0-9]*) ;;
      *) die "could not find a published release at https://github.com/$repo/releases" ;;
    esac
  fi
  version=${version#v}
  base="${ELIDA_INSTALL_BASE_URL:-https://github.com/$repo/releases/download/v$version}"
  archive="elida_${version}_${os}_${arch}.tar.gz"
  bin_dir="${ELIDA_INSTALL_BIN_DIR:-$HOME/.local/bin}"

  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT

  say "Downloading ELIDA $version for $os/$arch..."
  curl -fsSL -o "$tmp/checksums.txt" "$base/checksums.txt" ||
    die "could not download the checksums for ELIDA $version from $base"
  curl -fsSL -o "$tmp/$archive" "$base/$archive" ||
    die "could not download $archive from $base. This release may not support your computer."

  want=$(awk -v name="$archive" '$2 == name || $2 == "*" name { print $1; exit }' "$tmp/checksums.txt")
  [ -n "$want" ] || die "the release's checksum list has no entry for $archive, so the download cannot be verified."
  got=$(sha256 "$tmp/$archive")
  [ "$got" = "$want" ] || die "the download does not match its checksum (it may be incomplete or altered). Nothing was changed; try again."

  tar -xzf "$tmp/$archive" -C "$tmp" elida ||
    die "could not unpack $archive."
  [ -f "$tmp/elida" ] || die "$archive does not contain the elida program."
  LC_ALL=C grep -q "$marker" "$tmp/elida" ||
    die "ELIDA $version predates the installer. Try again after the next release, or run ELIDA with Docker: https://github.com/$repo#readme"
  chmod 755 "$tmp/elida"

  upgrade=0
  [ -e "$bin_dir/elida" ] && upgrade=1
  mkdir -p "$bin_dir"
  # Copy beside the destination, then rename over it: a running ELIDA keeps
  # its old file until it restarts, and a failed copy changes nothing.
  cp "$tmp/elida" "$bin_dir/.elida-install.$$"
  mv -f "$bin_dir/.elida-install.$$" "$bin_dir/elida"
  elida="$bin_dir/elida"

  add_to_path "$bin_dir"

  "$elida" init --method script --version-label "$version"
  # Neither step may stop the install: without a service manager, or with
  # ELIDA slow to come up, the summary below still says what to do next.
  "$elida" service install || true
  if [ "$upgrade" = 1 ]; then
    # An unchanged service file is left loaded, so the old binary would
    # keep running until the next login.
    "$elida" restart >/dev/null 2>&1 || true
  fi

  say ""
  if "$elida" status; then
    say ""
    say "ELIDA $version is installed and running."
  else
    say ""
    say "ELIDA $version is installed, but it is not running yet. To find out why: elida doctor"
  fi
  say "  See what your AI tools are doing:  elida dashboard"
  say "  Check or fix the install:          elida doctor"
  say "  Remove ELIDA:                      elida uninstall"
  if [ "$path_added" = 1 ]; then
    say ""
    say "Open a new terminal window before using the elida command."
  fi
}

need() {
  command -v "$1" >/dev/null 2>&1 || die "the '$1' command is required and was not found."
}

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | cut -d' ' -f1
  else
    die "neither sha256sum nor shasum was found, so the download cannot be verified."
  fi
}

# add_to_path makes sure a new terminal finds the elida command. It adds one
# marked line to your shell's startup file, and only when the folder is not
# on PATH already. `elida uninstall` removes that line.
path_added=0
add_to_path() {
  case ":$PATH:" in
    *":$1:"*) return 0 ;;
  esac
  case "${SHELL:-}" in
    */zsh) rc="$HOME/.zshrc" ;;
    */bash)
      if [ "$(uname -s)" = Darwin ]; then
        # A macOS terminal runs bash as a login shell, which reads only the
        # first of these that exists. Creating .bash_profile would switch
        # off a .profile the user already has, so use the one in use.
        rc="$HOME/.profile"
        for f in .bash_profile .bash_login .profile; do
          if [ -f "$HOME/$f" ]; then
            rc="$HOME/$f"
            break
          fi
        done
      else
        rc="$HOME/.bashrc"
      fi
      ;;
    *) rc="$HOME/.profile" ;;
  esac
  if [ -f "$rc" ] && grep -qF "$path_marker" "$rc"; then
    return 0
  fi
  dir=$1
  case "$dir" in
    "$HOME"/*) dir="\$HOME${dir#"$HOME"}" ;;
  esac
  printf "\nexport PATH=\"%s:\$PATH\" %s\n" "$dir" "$path_marker" >> "$rc"
  path_added=1
  say "Added $1 to your PATH in $rc."
}

main "$@"
