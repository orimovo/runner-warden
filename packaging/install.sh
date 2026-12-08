#!/bin/sh
# Installs the latest (or RW_VERSION) runner-warden release:
#   curl -fsSL https://raw.githubusercontent.com/orimovo/runner-warden/main/packaging/install.sh | sh
#
# Without root it needs no sudo: the CLI goes in ~/.local/bin (or
# $XDG_BIN_HOME, or RW_BIN_DIR). As root it goes in /usr/local/bin with the
# systemd units, as before. Installing the service is `runner-warden setup`,
# which asks for admin rights itself.
set -eu

REPO=orimovo/runner-warden

fail() { echo "install: $*" >&2; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || fail "missing required command: $1"; }
ok() { echo "  ✓ $*"; }

need curl
need tar

OS=$(uname -s)
case "$OS" in
  Linux) GOOS=linux ;;
  Darwin) GOOS=darwin ;;
  *) fail "unsupported system: $OS" ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) ARCH=amd64 ;;
  aarch64 | arm64) ARCH=arm64 ;;
  *) fail "unsupported architecture: $(uname -m)" ;;
esac
[ "$GOOS/$ARCH" != darwin/amd64 ] || fail "macOS builds are for Apple silicon only"

if command -v sha256sum >/dev/null 2>&1; then
  SHA="sha256sum -c -"
elif command -v shasum >/dev/null 2>&1; then
  SHA="shasum -a 256 -c -"
else
  fail "missing required command: sha256sum or shasum"
fi

ROOT=0
[ "$(id -u)" -eq 0 ] && ROOT=1
if [ "$ROOT" = 1 ]; then
  BIN_DIR=${RW_BIN_DIR:-/usr/local/bin}
else
  BIN_DIR=${RW_BIN_DIR:-${XDG_BIN_HOME:-$HOME/.local/bin}}
fi
UNIT_DIR=${RW_UNIT_DIR:-/etc/systemd/system}

VERSION=${RW_VERSION:-}
if [ -z "$VERSION" ]; then
  VERSION=$(curl -fsSL "https://api.github.com/repos/$REPO/releases/latest" | sed -n 's/.*"tag_name": *"v\{0,1\}\([^"]*\)".*/\1/p' | head -n1)
  [ -n "$VERSION" ] || fail "could not determine the latest release"
fi
VERSION=${VERSION#v}

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
ARCHIVE="runner-warden_${VERSION}_${GOOS}_${ARCH}.tar.gz"
BASE="https://github.com/$REPO/releases/download/v$VERSION"

echo "runner-warden installer"
if [ "$ROOT" = 1 ]; then
  ok "$GOOS/$ARCH, as root: installing system-wide"
else
  ok "$GOOS/$ARCH, not root: installing for $(id -un) only, no sudo needed"
fi
echo "  Downloading runner-warden $VERSION"
PROGRESS=-sS
[ -t 2 ] && PROGRESS=-#
curl -fL $PROGRESS -o "$TMP/$ARCHIVE" "$BASE/$ARCHIVE"
curl -fsSL -o "$TMP/checksums.txt" "$BASE/checksums.txt"
# Authenticity: checksums.txt is signed keylessly by the release workflow.
if command -v cosign >/dev/null 2>&1; then
  curl -fsSL -o "$TMP/checksums.txt.sigstore.json" "$BASE/checksums.txt.sigstore.json"
  cosign verify-blob \
    --bundle "$TMP/checksums.txt.sigstore.json" \
    --certificate-identity-regexp "^https://github.com/$REPO/\.github/workflows/release\.yml@refs/tags/v" \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    "$TMP/checksums.txt" >/dev/null 2>&1 || fail "signature verification failed"
  SIG="signature verified"
elif [ "${RW_REQUIRE_SIGNATURE:-0}" = 1 ]; then
  fail "cosign not installed and RW_REQUIRE_SIGNATURE=1"
else
  SIG="signature not checked (install cosign to check it)"
fi
(cd "$TMP" && grep " $ARCHIVE\$" checksums.txt | $SHA >/dev/null) || fail "checksum mismatch"
ok "checksum verified, $SIG"

tar -xzf "$TMP/$ARCHIVE" -C "$TMP"
mkdir -p "$BIN_DIR"
install -m 0755 "$TMP/runner-warden" "$BIN_DIR/runner-warden"
ok "installed $BIN_DIR/runner-warden $VERSION"

if [ "$ROOT" = 1 ] && [ "$GOOS" = linux ]; then
  for u in "$TMP"/packaging/systemd/runner-warden*; do
    install -m 0644 "$u" "$UNIT_DIR/$(basename "$u")"
  done
  systemctl daemon-reload
  ok "systemd units installed"
  # Run with sudo: let that person use the CLI without sudo from now on.
  if [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != root ]; then
    "$BIN_DIR/runner-warden" grant-access --user "$SUDO_USER" >/dev/null 2>&1 &&
      ok "$SUDO_USER may use runner-warden without sudo"
  fi
  echo "  Next: runner-warden setup"
  exit 0
fi

case ":$PATH:" in
  *":$BIN_DIR:"*) ;;
  *)
    case "${SHELL:-}" in
      */zsh) RC=$HOME/.zshrc ;;
      */bash) RC=$HOME/.bashrc ;;
      *) RC=$HOME/.profile ;;
    esac
    LINE="export PATH=\"$BIN_DIR:\$PATH\""
    echo "  ! $BIN_DIR is not on your PATH"
    ANSWER=n
    # Piped from curl, stdin is this script: ask on the terminal instead.
    if (: </dev/tty >/dev/tty) 2>/dev/null; then
      printf "  Add it to %s? [Y/n] " "$RC" >/dev/tty
      read -r ANSWER </dev/tty || ANSWER=n
      [ -n "$ANSWER" ] || ANSWER=y
    fi
    case "$ANSWER" in
      y | Y | yes)
        printf '\n%s\n' "$LINE" >>"$RC"
        ok "added; open a new terminal, or run: . $RC"
        ;;
      *) echo "  Add this line to your shell's rc file: $LINE" ;;
    esac
    ;;
esac

HAVE_SERVICE=0
for s in /run/runner-warden/*.sock; do
  [ -S "$s" ] && HAVE_SERVICE=1
done
if [ "$GOOS" = linux ] && [ "$HAVE_SERVICE" = 0 ]; then
  echo "  Next: runner-warden setup (it asks for admin rights once, to install the service)"
else
  echo "  Next: runner-warden (opens the menu)"
fi
