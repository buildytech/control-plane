#!/bin/sh
# VibeBuildy control plane installer: downloads the release binaries, checks them against SHA256SUMS, installs them
# and lays out the install from your edition.json (control-plane install). It asks for no secret and prints none.
#   sh install.sh --edition ./edition.json [--prefix /opt/vibebuildy] [--driver incus|process] [--version vX.Y.Z]
#   --from DIR: take the binary and SHA256SUMS from a local folder instead of the release (offline, tests)
set -eu
REPO="buildytech/control-plane"
VERSION="latest"
EDITION=""
PREFIX="/opt/vibebuildy"
DRIVER="incus"
BIN="/usr/local/bin"
FROM=""
while [ $# -gt 0 ]; do
  case "$1" in
    --edition) EDITION="$2"; shift 2 ;;
    --prefix) PREFIX="$2"; shift 2 ;;
    --driver) DRIVER="$2"; shift 2 ;;
    --version) VERSION="$2"; shift 2 ;;
    --bin) BIN="$2"; shift 2 ;;
    --from) FROM="$2"; shift 2 ;;
    *) echo "unknown option $1" >&2; exit 2 ;;
  esac
done
[ -n "$EDITION" ] || { echo "usage: sh install.sh --edition ./edition.json" >&2; exit 2; }
[ -f "$EDITION" ] || { echo "no file $EDITION" >&2; exit 2; }
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) echo "unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac
if [ "$VERSION" = "latest" ]; then
  BASE="https://github.com/$REPO/releases/latest/download"
else
  BASE="https://github.com/$REPO/releases/download/$VERSION"
fi
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
NAME="control-plane-linux-$ARCH"
if [ -n "$FROM" ]; then
  cp "$FROM/$NAME" "$FROM/SHA256SUMS" "$TMP/"
else
  echo "downloading $NAME from $BASE"
  curl -fsSL "$BASE/$NAME" -o "$TMP/$NAME"
  curl -fsSL "$BASE/SHA256SUMS" -o "$TMP/SHA256SUMS"
fi
( cd "$TMP" && grep " $NAME\$" SHA256SUMS | sha256sum -c - ) || { echo "checksum mismatch: not installing" >&2; exit 1; }
SUDO=""
[ "$(id -u)" -eq 0 ] || [ -w "$BIN" ] || SUDO="sudo"
$SUDO install -m 0755 "$TMP/$NAME" "$BIN/control-plane"
if ! command -v vibechat-server >/dev/null 2>&1; then
  echo "note: vibechat-server is not installed: cells need it (buildytech/vibechat-desktop releases, or its install script)"
fi
mkdir -p "$PREFIX" 2>/dev/null || $SUDO mkdir -p "$PREFIX"
if [ -w "$PREFIX" ]; then SUDO=""; fi
$SUDO "$BIN/control-plane" install --edition "$EDITION" --prefix "$PREFIX" --driver "$DRIVER" --bin "$BIN"
