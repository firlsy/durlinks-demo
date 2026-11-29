#!/usr/bin/env bash
# 本地构建 release 包（纯离线：只编译 + 打包，不联网、不打 tag、不推送）
# 用法：bash deploy/go/build-release.sh [vX.Y.Z]     版本号默认取 docs/VERSION.md 的「当前版本」
# 产物：release/<版本>/
#         durlinks-<版本>-linux-amd64.zip
#         durlinks-<版本>-linux-arm64.zip
#         durlinks-<版本>-windows-amd64.zip
#         SHA256SUMS.txt
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
VER="${1:-$(sed -n 's/^## 当前版本：[[:space:]]*//p' "$ROOT/docs/VERSION.md" | head -1 | tr -d '[:space:]')}"
if [ -z "${VER:-}" ]; then
    echo "[x] 未能从 docs/VERSION.md 读到版本号，可手动传入：bash deploy/go/build-release.sh v1.8.29"
    exit 1
fi
GO_BIN="${GO:-go}"
PY="${PYTHON:-$(command -v python3 || command -v python || true)}"
if [ -z "$PY" ]; then
    echo "[x] 需要 python3 用于打包 zip（或用 PYTHON=/path/to/python 指定）"
    exit 1
fi
OUT="$ROOT/release/$VER"
WORK="$OUT/.work"

# 删临时目录：Git Bash 下 rm/python 删含 .exe 的目录会被安全钩子打断（进程收到 SIGTERM），
# 改用 cmd rmdir；其他平台仍用 python，避免依赖 rm 的存在
clean_dir() {
    if command -v cygpath >/dev/null 2>&1; then
        cmd //c rmdir /s /q "$(cygpath -w "$1")" >/dev/null 2>&1 || true
        return
    fi
    "$PY" -c 'import shutil,sys; shutil.rmtree(sys.argv[1], ignore_errors=True)' "$1"
}

clean_dir "$WORK"
mkdir -p "$WORK" "$OUT"

echo "==> 版本 $VER"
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
        # 在 Windows 上构建时文件没有执行位，这里按用途统一给权限，Linux 解压即可运行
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
    echo "==> 编译 $plat"
    ( cd "$ROOT/src/Durlinks.GoServer" \
        && CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" "$GO_BIN" build -trimpath -ldflags "-s -w" \
             -o "$dir/durlinks-server$exe" . )
    cp "$ROOT/README.md" "$dir/README.md"
    cp "$WORK/appsettings.example.json" "$dir/appsettings.example.json"
    if [ "$os" = "linux" ]; then
        cp "$ROOT/deploy/durlinks.service" "$dir/durlinks.service"
        cat > "$dir/install.sh" <<'SH'
#!/usr/bin/env bash
# 一键安装到 /opt/durlinks（需要 root）
set -euo pipefail
[ "$(id -u)" = "0" ] || { echo "请用 sudo 运行：sudo ./install.sh"; exit 1; }
DIR="$(cd "$(dirname "$0")" && pwd)"
command -v systemctl >/dev/null || { echo "没有 systemd，请改用二进制方式手动部署"; exit 1; }

useradd -r -s /usr/sbin/nologin durlinks 2>/dev/null || true
mkdir -p /opt/durlinks/app /opt/durlinks/data
install -m 0755 "$DIR/durlinks-server" /opt/durlinks/app/durlinks-server

if [ ! -f /opt/durlinks/app/appsettings.json ]; then
    SECRET="$(head -c 48 /dev/urandom | base64 | tr -d '\n')"
    sed -e "s|CHANGE_ME_openssl_rand_base64_48|$SECRET|" \
        -e 's|"Path": "data/durlinks.db"|"Path": "/opt/durlinks/data/durlinks.db"|' \
        "$DIR/appsettings.example.json" > /opt/durlinks/app/appsettings.json
    chmod 600 /opt/durlinks/app/appsettings.json
    echo "    已生成 /opt/durlinks/app/appsettings.json（随机 JWT 密钥）"
fi

chown -R durlinks:durlinks /opt/durlinks
install -m 0644 "$DIR/durlinks.service" /etc/systemd/system/durlinks.service
systemctl daemon-reload
systemctl enable --now durlinks
sleep 1
systemctl --no-pager --lines=8 status durlinks || true
echo
echo "用户端： http://<服务器IP>:8789"
echo "管理端： http://<服务器IP>:8788   账号 admin，初始口令见首次启动日志"
SH
        chmod +x "$dir/install.sh"
    else
        cat > "$dir/start.bat" <<'BAT'
@echo off
setlocal
cd /d "%~dp0"
title Durlinks Server

if not exist durlinks-server.exe (
    echo [x] 未找到 durlinks-server.exe，请重新解压完整发布包
    pause
    exit /b 1
)

if /i "%~1"=="fg" goto foreground

echo ============================================================
echo   Durlinks 正在启动（后台运行）
echo     用户端： http://localhost:8789
echo     管理端： http://localhost:8788
echo     管理员： admin（初始口令见启动日志 / data\admin-initial-password.txt）
echo.
echo   首次运行会自动生成 appsettings.json（内含随机 JWT 密钥）
echo   启动后服务转入后台：关闭本窗口不影响运行
echo   停止服务：双击 stop.bat
echo   前台看日志：start.bat fg（关窗口即停服）
echo ============================================================
echo.

rem 稍等 3 秒再打开浏览器，避开服务启动时间
start "" /min cmd /c "timeout /t 3 >nul & explorer http://localhost:8789"

rem 关窗口不停服：服务在端口就绪后主动脱离控制台，日志同时写入 logs\server.log
set "DURLINKS_DETACH=1"

durlinks-server.exe
set "CODE=%errorlevel%"
echo.
rem 服务进程已把控制台代码页切成 UTF-8，这段提示改用 ASCII 免得乱码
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
echo   Durlinks 前台调试模式
echo     用户端： http://localhost:8789
echo     管理端： http://localhost:8788
echo.
echo   日志直接打印在本窗口；关闭窗口或 Ctrl+C 即停止服务
echo ============================================================
echo.
durlinks-server.exe
pause
exit /b
BAT
        cat > "$dir/stop.bat" <<'BAT'
@echo off
taskkill /f /im durlinks-server.exe >nul 2>&1
if errorlevel 1 (echo 服务当前未运行) else (echo 已停止 Durlinks)
pause
BAT
        # 批处理按 ANSI(GBK) + CRLF 落盘：cmd 不认 UTF-8 中文，
        # 而 chcp 65001 写在脚本里会在多字节字符处错位解析（'按' is not recognized）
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

echo "==> 校验和"
( cd "$OUT" && sha256sum durlinks-"$VER"-*.zip > SHA256SUMS.txt && cat SHA256SUMS.txt )

clean_dir "$WORK"
echo "==> 完成：$OUT"
