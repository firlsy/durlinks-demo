#!/usr/bin/env bash
# Cross-compile a Linux single binary (default amd64; also accepts arm64 / armv7 / 386)
# Usage: bash deploy/go/build-linux.sh [amd64|arm64]
# Output: dist/durlinks-server-linux-<arch> (CGO disabled, statically linked; frontend and import templates are embed'ed into the binary)
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ARCH="${1:-amd64}"
OUT="$ROOT/dist"
BIN="$OUT/durlinks-server-linux-$ARCH"
GO_BIN="${GO:-go}"

mkdir -p "$OUT"
cd "$ROOT/src/Durlinks.GoServer"

echo "==> Building linux/$ARCH (CGO_ENABLED=0, static link)"
CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" "$GO_BIN" build -trimpath -ldflags "-s -w" -o "$BIN" .

echo "==> Output: $BIN"
echo "    Size: $(ls -lh "$BIN" | awk '{print $5}')"
if command -v sha256sum >/dev/null 2>&1; then
    echo "    sha256: $(sha256sum "$BIN" | cut -d' ' -f1)"
elif command -v shasum >/dev/null 2>&1; then
    echo "    sha256: $(shasum -a 256 "$BIN" | cut -d' ' -f1)"
fi
echo "==> Deploy: the remote host only needs this binary + appsettings.json + the data/ directory (import templates are built in)"
echo "    scp \"$BIN\" root@your-host:/opt/durlinks/app/durlinks-server"
