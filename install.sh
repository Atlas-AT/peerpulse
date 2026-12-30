#!/bin/sh
# PeerPulse installer: curl -fsSL https://raw.githubusercontent.com/atlas-at/peerpulse/main/install.sh | sh
# Options: --dest DIR (default ~/.local/bin), --version TAG (default: the latest release).
# Env: PEERPULSE_BASE_URL (overrides both release URLs). Never reads stdin, never uses sudo.
set -eu

die() { echo "$*" >&2; exit 1; }

fetch() { # url, output file
  if command -v curl >/dev/null 2>&1; then curl -fsSL -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then wget -qO "$2" "$1"
  else die "Need curl or wget to download PeerPulse"; fi
}

# Everything runs from main, called on the last line, so a cut-off download runs nothing.
main() {
  release=https://github.com/atlas-at/peerpulse/releases/latest/download
  dest=
  while [ $# -gt 0 ]; do
    case $1 in
      --dest) [ $# -ge 2 ] || { echo "--dest needs a folder" >&2; exit 2; }; dest=$2; shift 2 ;;
      --version) [ $# -ge 2 ] || { echo "--version needs a release tag" >&2; exit 2; }
        release=https://github.com/atlas-at/peerpulse/releases/download/$2; shift 2 ;;
      *) echo "usage: install.sh [--dest DIR] [--version TAG]" >&2; exit 2 ;;
    esac
  done
  base=${PEERPULSE_BASE_URL:-$release}
  if [ -z "$dest" ]; then
    [ -n "${HOME:-}" ] || die "HOME is not set; pass --dest DIR"
    dest=$HOME/.local/bin
  fi

  case $(uname -s) in
    Darwin) os=darwin ;;
    Linux) os=linux ;;
    MINGW*|MSYS*|CYGWIN*) die "This installer does not support Windows. Download peerpulse-windows-amd64.exe from https://github.com/atlas-at/peerpulse/releases" ;;
    *) os= ;;
  esac
  case $(uname -m) in
    x86_64|amd64) arch=amd64 ;;
    arm64|aarch64) arch=arm64 ;;
    *) arch= ;;
  esac
  [ -n "$os" ] && [ -n "$arch" ] || die "No PeerPulse build for this system ($(uname -s) $(uname -m)). See https://github.com/atlas-at/peerpulse/releases"
  asset=peerpulse-$os-$arch

  tmp=$(mktemp -d) || die "cannot create a temp folder"
  stage=
  trap 'rm -rf "$tmp"; [ -z "$stage" ] || rm -f "$stage"' EXIT
  trap 'exit 1' HUP INT TERM

  fetch "$base/$asset" "$tmp/$asset" || die "Download failed: $base/$asset"
  fetch "$base/SHA256SUMS" "$tmp/SHA256SUMS" || die "Download failed: $base/SHA256SUMS (cannot verify checksum)"

  want=$(awk -v n="$asset" '{f=$2; sub(/^\*/,"",f)} f==n {print $1; exit}' "$tmp/SHA256SUMS")
  [ -n "$want" ] || die "No checksum for $asset in SHA256SUMS"
  if command -v sha256sum >/dev/null 2>&1; then got=$(sha256sum "$tmp/$asset" | awk '{print $1}')
  elif command -v shasum >/dev/null 2>&1; then got=$(shasum -a 256 "$tmp/$asset" | awk '{print $1}')
  else die "Need sha256sum or shasum to verify the download"; fi
  [ "$got" = "$want" ] || die "checksum mismatch for $asset; nothing was installed"

  [ ! -d "$dest/peerpulse" ] || die "$dest/peerpulse is a directory; nothing was installed"
  chmod 755 "$tmp/$asset"
  mkdir -p "$dest"
  # Stage inside dest so the final mv is atomic; the trap removes the stage file on failure.
  stage=$dest/.peerpulse.$$
  cp "$tmp/$asset" "$stage" && mv -f "$stage" "$dest/peerpulse" || die "Could not write to $dest"
  stage=
  if [ "$os" = darwin ]; then xattr -d com.apple.quarantine "$dest/peerpulse" 2>/dev/null || true; fi

  echo "Installed $dest/peerpulse"
  case ":$PATH:" in
    *":$dest:"*) ;;
    *) echo "Add it to your PATH:  export PATH=\"$dest:\$PATH\"" ;;
  esac
}

main "$@"
