#!/bin/sh
# repogo one-line installer (Linux amd64 / arm64):
#   curl -fsSL https://raw.githubusercontent.com/ardiandideyashidiq/repogo/main/install.sh | sh
#
# Downloads the matching static binary from GitHub Releases (resumable + retried),
# verifies its SHA-256 against SHA256SUMS.txt, and installs to ~/.local/bin.
# No root required.
#
# Options:
#   REPOGO_VERSION=v0.1.0    Install a specific release tag (default: latest)
#   REPOGO_BIN_DIR=/path     Install directory (default: $HOME/.local/bin)
set -eu

say() { printf '%s\n' "$*" >&2; }
die() { say "repogo install: $*"; exit 1; }

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in
  linux) os=linux ;;
  *) die "unsupported OS: $os (prebuilt binaries are currently built for Linux only; build from source with Go)" ;;
esac

arch=$(uname -m)
case "$arch" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) die "unsupported CPU architecture: $arch" ;;
esac

asset="repogo-${os}-${arch}"

if [ -n "${REPOGO_VERSION:-}" ]; then
  base="https://github.com/ardiandideyashidiq/repogo/releases/download/${REPOGO_VERSION}"
else
  base="https://github.com/ardiandideyashidiq/repogo/releases/latest/download"
fi

bindir="${REPOGO_BIN_DIR:-$HOME/.local/bin}"
mkdir -p "$bindir" || die "cannot create $bindir"
tmp=$(mktemp -d 2>/dev/null || mktemp -d -t repogo)
trap 'rm -rf "$tmp"' EXIT INT TERM

# Resumable, retried download (same spirit as repogo and mrzroot/sabr).
fetch() {
  i=0
  while :; do
    i=$((i + 1))
    if command -v curl >/dev/null 2>&1; then
      curl -fL --retry 3 --connect-timeout 20 -sS -C - -o "$2" "$1" && return 0
    elif command -v wget >/dev/null 2>&1; then
      wget -q -c -O "$2" "$1" && return 0
    else
      die "need curl or wget to download $1"
    fi
    [ "$i" -ge 10 ] && return 1
    say "  connection dropped; resuming ($i)..."
    sleep 2
  done
}

say "==> Downloading ${asset}"
fetch "${base}/${asset}" "${tmp}/repogo" || die "download failed: ${base}/${asset}"
fetch "${base}/SHA256SUMS.txt" "${tmp}/SHA256SUMS.txt" || die "could not download SHA256SUMS.txt"

want=$(grep " ${asset}\$" "${tmp}/SHA256SUMS.txt" | awk '{print $1}')
[ -n "$want" ] || die "${asset} is not listed in SHA256SUMS.txt"

if command -v sha256sum >/dev/null 2>&1; then
  got=$(sha256sum "${tmp}/repogo" | awk '{print $1}')
elif command -v shasum >/dev/null 2>&1; then
  got=$(shasum -a 256 "${tmp}/repogo" | awk '{print $1}')
else
  die "need sha256sum or shasum to verify checksum"
fi

[ "$want" = "$got" ] || die "checksum mismatch (expected ${want}, got ${got})"
say "  checksum ok"

chmod +x "${tmp}/repogo"
mv -f "${tmp}/repogo" "${bindir}/repogo"
say "==> Installed $("${bindir}/repogo" version) to ${bindir}/repogo"

add_to_profile() {
  rc="$1"
  line="$2"
  mkdir -p "$(dirname "$rc")" 2>/dev/null || return 1
  if [ -f "$rc" ] && grep -Fqs "$bindir" "$rc"; then
    return 2
  fi
  {
    printf '\n# Added by repogo installer\n%s\n' "$line"
  } >> "$rc" 2>/dev/null || return 1
  return 0
}

case ":${PATH}:" in
  *":${bindir}:"*) ;;
  *)
    shell_name=$(basename "${SHELL:-sh}")
    rc_file=""
    rc_line="export PATH=\"${bindir}:\$PATH\""
    case "$shell_name" in
      zsh) rc_file="$HOME/.zshrc" ;;
      bash) rc_file="$HOME/.bashrc" ;;
      fish)
        rc_file="$HOME/.config/fish/config.fish"
        rc_line="fish_add_path \"${bindir}\""
        ;;
      *)
        if [ -f "$HOME/.bashrc" ]; then
          rc_file="$HOME/.bashrc"
        elif [ -f "$HOME/.zshrc" ]; then
          rc_file="$HOME/.zshrc"
        else
          rc_file="$HOME/.profile"
        fi
        ;;
    esac

    rc_status=0
    add_to_profile "$rc_file" "$rc_line" || rc_status=$?
    say ""
    if [ "$rc_status" -eq 0 ]; then
      say "==> Added ${bindir} to PATH in ${rc_file}"
      if [ "$shell_name" = "fish" ]; then
        say "    Reload your shell or run: source ${rc_file}"
      else
        say "    Reload your shell or run: export PATH=\"${bindir}:\$PATH\""
      fi
    elif [ "$rc_status" -eq 2 ]; then
      say "Note: ${bindir} is already configured in ${rc_file}."
      say "      Reload your shell or run: export PATH=\"${bindir}:\$PATH\""
    else
      say "Note: ${bindir} is not in your PATH. Add it with:"
      say "  ${rc_line}"
    fi
    ;;
esac
