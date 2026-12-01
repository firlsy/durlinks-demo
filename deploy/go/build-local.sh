#!/usr/bin/env bash
# Build locally and deploy the Go server to <repo root>/run
# Usage: bash deploy/go/build-local.sh
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
OUT="$ROOT/run"
GO_BIN="${GO:-go}"

# On Windows (Git Bash/MSYS) add .exe; on Linux/macOS do not, so the .exe is never copied around as a Linux binary
BIN="durlinks-server"
case "$(uname -s)" in
    MINGW*|MSYS*|CYGWIN*) BIN="durlinks-server.exe" ;;
esac

echo "==> Building the Go server (native platform, output $BIN)"
cd "$ROOT/src/Durlinks.GoServer"
"$GO_BIN" build -trimpath -ldflags "-s -w" -o "$OUT/$BIN" .

mkdir -p "$OUT/data" "$OUT/templates" "$OUT/wwwroot-user" "$OUT/wwwroot-admin"

echo "==> Import templates are built into the binary (to customize, drop templates/import-template.xlsx over them)"

echo "==> Generating appsettings.json (kept as-is if it already exists)"
if [ ! -f "$OUT/appsettings.json" ]; then
    SECRET="$(head -c 48 /dev/urandom | base64 | tr -d '\n')"
    cat > "$OUT/appsettings.json" <<EOF
{
  "Database": { "Provider": "sqlite", "Path": "data/durlinks.db" },
  "Kestrel": { "Host": "localhost" },
  "Ports": { "Public": 8789, "Admin": 8788 },
  "StaticFiles": { "UserDir": "wwwroot-user", "AdminDir": "wwwroot-admin" },
  "Web": { "Mode": "go" },
  "Jwt": { "Secret": "$SECRET" }
}
EOF
    echo "    Random JWT secret written"
fi

echo "==> Done: $OUT/$BIN"
echo "    Start: cd \"$OUT\" && ./$BIN"
echo "    For Linux servers use deploy/go/build-linux.sh to cross-compile instead"
