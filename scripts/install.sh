#!/bin/sh
# VibeBuildy control plane installer: downloads the release binaries, checks them against SHA256SUMS, installs them
# and lays out the install from your edition.json (control-plane install). It asks for no secret and prints none.
#   sh install.sh --edition ./edition.json [--prefix /opt/vibebuildy] [--driver incus|process] [--version vX.Y.Z]
#   --from DIR: take the binary and SHA256SUMS from a local folder instead of the release (offline, tests)
# Private editions (profile private-server or private-browser) run vibechat-server alone: this script also installs the
# vibechat-server package (Debian 13, amd64; it carries the cursor-sdk-bridge next to the binary), then runs
# `control-plane install --apply`, which applies the edition and stores CURSOR_API_KEY from the server env file into the
# server's secrets file (the value never stays in the env file). Extra options for them:
#   --server-version vX.Y.Z   release of buildytech/vibechat-desktop (default latest)
#   --env-file FILE           server env file holding CURSOR_API_KEY (default PREFIX/vibechat-server.env)
#   --no-apply                lay out only; print the steps
set -eu
REPO="buildytech/control-plane"
VERSION="latest"
EDITION=""
PREFIX="/opt/vibebuildy"
DRIVER="incus"
BIN="/usr/local/bin"
FROM=""
SERVER_VERSION="latest"
ENV_FILE=""
APPLY=1
while [ $# -gt 0 ]; do
  case "$1" in
    --edition) EDITION="$2"; shift 2 ;;
    --prefix) PREFIX="$2"; shift 2 ;;
    --driver) DRIVER="$2"; shift 2 ;;
    --version) VERSION="$2"; shift 2 ;;
    --bin) BIN="$2"; shift 2 ;;
    --from) FROM="$2"; shift 2 ;;
    --server-version) SERVER_VERSION="$2"; shift 2 ;;
    --env-file) ENV_FILE="$2"; shift 2 ;;
    --no-apply) APPLY=0; shift ;;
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
PROFILE="$(sed -n 's/.*"profile"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$EDITION" | head -1)"
case "$PROFILE" in
  private-server|private-browser)
    if ! command -v vibechat-server >/dev/null 2>&1 && [ "$APPLY" -eq 1 ]; then
      # The package ships the cursor-sdk-bridge, the sandbox helper and the systemd unit next to vibechat-server.
      [ "$ARCH" = amd64 ] || { echo "the vibechat-server package is built for amd64 only (this machine: $ARCH)" >&2; exit 1; }
      DEB="vibechat-server-linux-$ARCH.deb"
      if [ -n "$FROM" ]; then
        cp "$FROM/$DEB" "$FROM/SHA256SUMS.vibechat" "$TMP/" 2>/dev/null || { echo "with --from the folder needs $DEB and SHA256SUMS.vibechat" >&2; exit 1; }
        mv "$TMP/SHA256SUMS.vibechat" "$TMP/SHA256SUMS.deb"
      else
        if [ "$SERVER_VERSION" = "latest" ]; then
          SBASE="https://github.com/buildytech/vibechat-desktop/releases/latest/download"
        else
          SBASE="https://github.com/buildytech/vibechat-desktop/releases/download/$SERVER_VERSION"
        fi
        echo "downloading $DEB from $SBASE"
        curl -fsSL "$SBASE/$DEB" -o "$TMP/$DEB"
        curl -fsSL "$SBASE/SHA256SUMS" -o "$TMP/SHA256SUMS.deb"
      fi
      ( cd "$TMP" && grep " $DEB\$" SHA256SUMS.deb | sha256sum -c - ) || { echo "checksum mismatch: not installing vibechat-server" >&2; exit 1; }
      if [ "$(id -u)" -eq 0 ]; then apt-get install -y "$TMP/$DEB"; else sudo apt-get install -y "$TMP/$DEB"; fi
    fi
    set -- install --edition "$EDITION" --prefix "$PREFIX" --bin "$BIN"
    [ -n "$ENV_FILE" ] && set -- "$@" --env-file "$ENV_FILE"
    if [ "$APPLY" -eq 1 ]; then
      set -- "$@" --apply
      # Root: run the server commands as the package's service user, so its files belong to it.
      if [ "$(id -u)" -eq 0 ] && id vibechat >/dev/null 2>&1; then set -- "$@" --run-as vibechat; fi
    fi
    mkdir -p "$PREFIX" 2>/dev/null || $SUDO mkdir -p "$PREFIX"
    $SUDO "$BIN/control-plane" "$@"
    exit 0
    ;;
esac
if ! command -v vibechat-server >/dev/null 2>&1; then
  echo "note: vibechat-server is not installed: cells need it (buildytech/vibechat-desktop releases, or its install script)"
fi
mkdir -p "$PREFIX" 2>/dev/null || $SUDO mkdir -p "$PREFIX"
if [ -w "$PREFIX" ]; then SUDO=""; fi
$SUDO "$BIN/control-plane" install --edition "$EDITION" --prefix "$PREFIX" --driver "$DRIVER" --bin "$BIN"
