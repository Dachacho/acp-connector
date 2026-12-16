#!/bin/sh
# Install ramen: curl -fsSL https://raw.githubusercontent.com/Dachacho/ramen/main/install.sh | sh
#
# Downloads the release archive for this machine, checks it against the
# release's SHA256SUMS, and puts the `ramen` binary in ~/.local/bin. No sudo.
#
#   RAMEN_VERSION=v0.1.0      install that tag instead of the latest release
#   RAMEN_INSTALL_DIR=~/bin   install somewhere else
set -eu

main() {
  repo="Dachacho/ramen"
  version="${RAMEN_VERSION:-latest}"
  install_dir="${RAMEN_INSTALL_DIR:-$HOME/.local/bin}"
  if [ -n "${RAMEN_DOWNLOAD_BASE:-}" ]; then
    base="$RAMEN_DOWNLOAD_BASE"
  elif [ "$version" = "latest" ]; then
    base="https://github.com/$repo/releases/latest/download"
  else
    base="https://github.com/$repo/releases/download/$version"
  fi

  case "$(uname -s)" in
    Darwin) os=darwin ;;
    Linux) os=linux ;;
    *) die "ramen runs on macOS and Linux; this is $(uname -s)" ;;
  esac
  case "$(uname -m)" in
    arm64 | aarch64) arch=arm64 ;;
    x86_64 | amd64) arch=amd64 ;;
    *) die "unsupported CPU: $(uname -m)" ;;
  esac
  # A shell running under Rosetta reports x86_64 on Apple Silicon.
  if [ "$os" = darwin ] && [ "$arch" = amd64 ] && [ "$(sysctl -n hw.optional.arm64 2>/dev/null || echo 0)" = 1 ]; then
    arch=arm64
  fi

  asset="ramen_${os}_${arch}.tar.gz"
  tmp=$(mktemp -d "${TMPDIR:-/tmp}/ramen-install.XXXXXX")
  trap 'rm -rf "$tmp"' EXIT INT TERM

  say "downloading $asset ($version)"
  fetch "$base/$asset" "$tmp/$asset"
  fetch "$base/SHA256SUMS" "$tmp/SHA256SUMS"

  expected=$(awk -v f="$asset" '$2 == f || $2 == "*" f { print $1 }' "$tmp/SHA256SUMS")
  [ -n "$expected" ] || die "no checksum for $asset in SHA256SUMS"
  actual=$(sha256 "$tmp/$asset")
  [ "$expected" = "$actual" ] || die "checksum mismatch for $asset (expected $expected, got $actual)"
  say "checksum ok"

  tar -xzf "$tmp/$asset" -C "$tmp" ramen
  mkdir -p "$install_dir"
  mv -f "$tmp/ramen" "$install_dir/ramen"
  chmod 755 "$install_dir/ramen"
  if [ "$os" = darwin ]; then
    xattr -d com.apple.quarantine "$install_dir/ramen" 2>/dev/null || true
  fi

  say "installed $("$install_dir/ramen" --version) to $install_dir/ramen"
  case ":$PATH:" in
    *":$install_dir:"*) ;;
    *) say "add it to your PATH:  export PATH=\"$install_dir:\$PATH\"" ;;
  esac
  say "run it:  ramen   then open http://127.0.0.1:7337"
  say "it drives the agent CLIs you already have (claude-agent-acp, codex, agy, opencode)"
}

fetch() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 2 -o "$2" "$1" || die "download failed: $1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$2" "$1" || die "download failed: $1"
  else
    die "need curl or wget"
  fi
}

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{ print $1 }'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{ print $1 }'
  else
    die "need sha256sum or shasum to verify the download"
  fi
}

say() { printf 'ramen: %s\n' "$1"; }
die() { printf 'ramen: %s\n' "$1" >&2; exit 1; }

main "$@"
