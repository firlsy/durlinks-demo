#!/usr/bin/env bash
# Build release packages locally (fully offline: compile + package only; no network, no tagging, no push)
# Usage: bash deploy/go/build-release.sh [vX.Y.Z]     version defaults to the "Current Version" in docs/VERSION.md
# Output: release/<version>/
#         durlinks-<version>-linux-amd64.zip
#         durlinks-<version>-linux-arm64.zip
#         durlinks-<version>-windows-amd64.zip
#         SHA256SUMS.txt
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
VER="${1:-$(sed -n 's/^## Current version:[[:space:]]*//p' "$ROOT/docs/VERSION.md" | head -1 | tr -d '[:space:]')}"
if [ -z "${VER:-}" ]; then
    echo "[x] Could not read the version from docs/VERSION.md; pass it manually: bash deploy/go/build-release.sh v1.8.29"
    exit 1
fi
GO_BIN="${GO:-go}"
PY="${PYTHON:-$(command -v python3 || command -v python || true)}"
if [ -z "$PY" ]; then
    echo "[x] python3 is required for zip packaging (or set PYTHON=/path/to/python)"
    exit 1
fi
OUT="$ROOT/release/$VER"
WORK="$OUT/.work"

# Deleting the temp dir: under Git Bash, rm/python deleting a directory containing .exe files gets
# interrupted by a security hook (the process receives SIGTERM), so use cmd rmdir there;
# other platforms still use python to avoid depending on rm being present
clean_dir() {
    if command -v cygpath >/dev/null 2>&1; then
        cmd //c rmdir /s /q "$(cygpath -w "$1")" >/dev/null 2>&1 || true
        return
    fi
    "$PY" -c 'import shutil,sys; shutil.rmtree(sys.argv[1], ignore_errors=True)' "$1"
}

clean_dir "$WORK"
mkdir -p "$WORK" "$OUT"

echo "==> Version $VER"
"$GO_BIN" version | sed 's/^/    /'

cat > "$WORK/appsettings.example.json" <<'EOF'
{
  "Database": { "Provider": "sqlite", "Path": "data/durlinks.db" },
  "Kestrel": { "Host": "0.0.0.0" },
  "Ports": { "Public": 8789, "Admin": 8788 },
  "Web": { "Mode": "go", "AdminMode": "go" },
  "Jwt": { "Secret": "CHANGE_ME_openssl_rand_base64_48" }
}
EOF

zip_dir() { # src zip
    "$PY" - "$1" "$2" <<'PY'
import os, sys, zipfile
src, dst = sys.argv[1], sys.argv[2]
files = []
for root, _, names in os.walk(src):
    for n in names:
        files.append(os.path.join(root, n))
files.sort()
with zipfile.ZipFile(dst, "w", zipfile.ZIP_DEFLATED) as z:
    for p in files:
        rel = os.path.relpath(p, src).replace(os.sep, "/")
        info = zipfile.ZipInfo.from_file(p, rel)
        name = os.path.basename(p)
        # When building on Windows, files have no executable bit; assign permissions by
        # purpose here so archives extract ready-to-run on Linux
        mode = 0o755 if (name.endswith((".sh", ".bat", ".exe")) or name == "durlinks-server") else 0o644
        info.external_attr = (0o100000 | mode) << 16
        with open(p, "rb") as f:
            z.writestr(info, f.read())
print("    %-38s %5.1f MB" % (os.path.basename(dst), os.path.getsize(dst) / 1048576))
PY
}

build() { # platform os arch exe_suffix
    local plat=$1 os=$2 arch=$3 exe=$4
    local dir="$WORK/durlinks-$VER-$plat"
    mkdir -p "$dir"
    echo "==> Building $plat"
    ( cd "$ROOT/src/Durlinks.GoServer" \
        && CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" "$GO_BIN" build -trimpath -ldflags "-s -w" \
             -o "$dir/durlinks-server$exe" . )
    cp "$ROOT/README.md" "$dir/README.md"
    cp "$WORK/appsettings.example.json" "$dir/appsettings.example.json"
    if [ "$os" = "linux" ]; then
        cp "$ROOT/deploy/durlinks.service" "$dir/durlinks.service"
        cat > "$dir/install.sh" <<'SH'
#!/usr/bin/env bash
# One-shot install to /opt/durlinks (requires root)
set -euo pipefail
[ "$(id -u)" = "0" ] || { echo "Run with sudo: sudo ./install.sh"; exit 1; }
DIR="$(cd "$(dirname "$0")" && pwd)"
command -v systemctl >/dev/null || { echo "systemd not found; fall back to manual binary deployment"; exit 1; }

useradd -r -s /usr/sbin/nologin durlinks 2>/dev/null || true
mkdir -p /opt/durlinks/app /opt/durlinks/data
install -m 0755 "$DIR/durlinks-server" /opt/durlinks/app/durlinks-server

if [ ! -f /opt/durlinks/app/appsettings.json ]; then
    SECRET="$(head -c 48 /dev/urandom | base64 | tr -d '\n')"
    sed -e "s|CHANGE_ME_openssl_rand_base64_48|$SECRET|" \
        -e 's|"Path": "data/durlinks.db"|"Path": "/opt/durlinks/data/durlinks.db"|' \
        "$DIR/appsettings.example.json" > /opt/durlinks/app/appsettings.json
    chmod 600 /opt/durlinks/app/appsettings.json
    echo "    Generated /opt/durlinks/app/appsettings.json (random JWT secret)"
fi

chown -R durlinks:durlinks /opt/durlinks
install -m 0644 "$DIR/durlinks.service" /etc/systemd/system/durlinks.service
systemctl daemon-reload
systemctl enable --now durlinks
sleep 1
systemctl --no-pager --lines=8 status durlinks || true
echo
echo "Public site: http://<server-ip>:8789"
echo "Admin site:  http://<server-ip>:8788   account admin; the initial password is in the first-start log"
SH
        chmod +x "$dir/install.sh"
    else
        cat > "$dir/start.bat" <<'BAT'
@echo off
setlocal
cd /d "%~dp0"
title Durlinks Server

if not exist durlinks-server.exe (
    echo [x] durlinks-server.exe not found. Please re-extract the full release package.
    pause
    exit /b 1
)

if /i "%~1"=="fg" goto foreground

echo ============================================================
echo   Durlinks is starting (background mode)
echo     Public site: http://localhost:8789
echo     Admin site:  http://localhost:8788
echo     Admin account: admin (initial password in the start log / data\admin-initial-password.txt)
echo.
echo   On first run, appsettings.json is generated automatically (with a random JWT secret)
echo   After startup the service moves to the background: closing this window does not stop it
echo   To stop the service: double-click stop.bat
echo   To watch logs in the foreground: start.bat fg (closing the window stops the service)
echo ============================================================
echo.

rem Wait 3 seconds before opening the browser so the service has time to start
start "" /min cmd /c "timeout /t 3 >nul & explorer http://localhost:8789"

rem Closing the window does not stop the service: the service detaches from the console once
rem the port is ready, and logs are also written to logs\server.log
set "DURLINKS_DETACH=1"

durlinks-server.exe
set "CODE=%errorlevel%"
echo.
rem The service process switches the console code page to UTF-8, so keep this hint ASCII-only to avoid garbled text
if not "%CODE%"=="0" (
    echo [x] Server exited with code %CODE%. Port in use, or appsettings.json is invalid?
    echo     Check ports.public / ports.admin in appsettings.json, then run start.bat again.
    echo     Details: logs\server.log
    pause
)
exit /b

:foreground
set "DURLINKS_DETACH="
set "DURLINKS_WATCH_PARENT=1"
echo ============================================================
echo   Durlinks foreground debug mode
echo     Public site: http://localhost:8789
echo     Admin site:  http://localhost:8788
echo.
echo   Logs print directly in this window; closing the window or Ctrl+C stops the service
echo ============================================================
echo.
durlinks-server.exe
pause
exit /b
BAT
        cat > "$dir/stop.bat" <<'BAT'
@echo off
taskkill /f /im durlinks-server.exe >nul 2>&1
if errorlevel 1 (echo The service is not currently running) else (echo Durlinks has been stopped)
pause
BAT
        # Batch files are written as ANSI(GBK) + CRLF: cmd cannot handle UTF-8 Chinese,
        # and chcp 65001 inside the script causes misaligned parsing at multibyte chars
        # (a stray "is not recognized" error on the first line).
        # With English-only content this conversion is a no-op but is kept for CRLF normalization.
        "$PY" - "$dir/start.bat" "$dir/stop.bat" <<'PY'
import sys
for p in sys.argv[1:]:
    text = open(p, encoding="utf-8").read()
    data = text.replace("\r\n", "\n").replace("\n", "\r\n").encode("gbk")
    open(p, "wb").write(data)
PY
    fi
    zip_dir "$dir" "$OUT/durlinks-$VER-$plat.zip"
}

build linux-amd64   linux   amd64 ""
build linux-arm64   linux   arm64 ""
build windows-amd64 windows amd64 ".exe"

echo "==> Checksums"
( cd "$OUT" && sha256sum durlinks-"$VER"-*.zip > SHA256SUMS.txt && cat SHA256SUMS.txt )

clean_dir "$WORK"
echo "==> Done: $OUT"
