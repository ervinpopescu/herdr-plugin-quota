#!/bin/sh
set -eu

ROOT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
BIN_DIR="$ROOT_DIR/bin"
OUT_BIN="$BIN_DIR/herdr-plugin-quota"

# Skip rebuild if binary is already provisioned (e.g. Nix buildGoModule).
if [ -x "$OUT_BIN" ] && [ "${HERDR_QUOTA_FORCE_BUILD:-0}" != "1" ]; then
  exit 0
fi

mkdir -p "$BIN_DIR"

if command -v go >/dev/null 2>&1; then
  cd "$ROOT_DIR"
  go build -trimpath -ldflags="-s -w" -o "$OUT_BIN" ./cmd/herdr-plugin-quota
  chmod +x "$OUT_BIN"
  exit 0
fi

# Fallback: download version-pinned release binary and verify SHA256SUMS.
VERSION=$(sed -n 's/^version = "\([^"]*\)"/\1/p' "$ROOT_DIR/herdr-plugin.toml" | head -n 1)
REPO="${HERDR_QUOTA_REPO:-ervinpopescu/herdr-plugin-quota}"
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)
case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *) echo "unsupported architecture: $ARCH" >&2; exit 1 ;;
esac

ASSET="herdr-plugin-quota_${VERSION}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/v${VERSION}"
TMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/herdr-plugin-quota.XXXXXX")
trap 'rm -rf "$TMP_DIR"' EXIT

curl -fsSL "$BASE_URL/$ASSET" -o "$TMP_DIR/$ASSET"
curl -fsSL "$BASE_URL/SHA256SUMS" -o "$TMP_DIR/SHA256SUMS"

EXPECTED=$(awk -v f="$ASSET" '$2 == f || $2 == "*"f {print $1; exit}' "$TMP_DIR/SHA256SUMS")
if [ -z "$EXPECTED" ]; then
  echo "missing checksum for $ASSET in SHA256SUMS" >&2
  exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL=$(sha256sum "$TMP_DIR/$ASSET" | awk '{print $1}')
elif command -v shasum >/dev/null 2>&1; then
  ACTUAL=$(shasum -a 256 "$TMP_DIR/$ASSET" | awk '{print $1}')
else
  echo "neither sha256sum nor shasum available" >&2
  exit 1
fi

if [ "$ACTUAL" != "$EXPECTED" ]; then
  echo "checksum mismatch for $ASSET: expected $EXPECTED, got $ACTUAL" >&2
  exit 1
fi

tar -xzf "$TMP_DIR/$ASSET" -C "$TMP_DIR"
mv "$TMP_DIR/herdr-plugin-quota" "$OUT_BIN"
chmod +x "$OUT_BIN"
