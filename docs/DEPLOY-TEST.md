# 部署到测试服务器（Go 单二进制）

测试服务器跑的是 `durlinks-go.service`，一个静态链接的单二进制，前端模板、CSS、JS 与导入模板全部 `go:embed` 进二进制。**只换一个文件 + 重启服务**，不需要传静态资源，也不需要 Node 或其它运行时。

> 本文不记录任何主机地址、域名与口令。连接信息统一放在根目录 `secrets.env`（已在 `.gitignore`，`SERVER_HOST` / `SERVER_SSH_PORT` / `SERVER_USER` / `SERVER_PASSWORD`）。

## 服务器布局

| 项目 | 位置 |
|---|---|
| systemd 单元 | `durlinks-go.service` |
| 工作目录 | `/opt/durlinks-go` |
| 可执行文件 | `/opt/durlinks-go/durlinks-server`（即单元里的 `ExecStart`） |
| 环境文件 | `/opt/durlinks-go/durlinks.env`（`DURLINKS_*`，权限 600） |
| 数据库 | PostgreSQL，连接串在 `durlinks.env` 的 `DURLINKS_POSTGRES` |
| 用户端 | `127.0.0.1:8789`，由前置反代对外 |
| 管理端 | `127.0.0.1:8788`，由前置反代对外 |
| 备份 | 同目录 `durlinks-server.bak.<时间戳>`，保留最近 5 份 |

> **反代必配**：只要前面有 Nginx / Lucky / Caddy 等代理，必须在 `durlinks.env` 里设置
> `DURLINKS_BEHIND_PROXY=true`。v1.8.27 起 `BehindProxy=false` 时**一律不信任** `X-Real-IP` /
> `X-Forwarded-For`，投稿 IP 会记成 `127.0.0.1`，导致「每 IP 每小时 10 批」限流和 IP 提交排行全部失效。
> 未显式配置 `DURLINKS_TRUSTED_PROXIES` 时只信任回环地址（适用于代理与本服务同机）；前置代理必须
> **覆盖**而不是追加这两个头，否则客户端可伪造 IP 绕过限流。

## 一键部署

```bash
# 1) 交叉编译（CGO_ENABLED=0，产物 dist/durlinks-server-linux-amd64）
bash deploy/go/build-linux.sh amd64

# 2) 推送 + 重启 + 探活
MSYS_NO_PATHCONV=1 python deploy/go/remote_deploy.py \
  --binary dist/durlinks-server-linux-amd64 \
  --env-file secrets.env \
  --remote-dir /opt/durlinks-go \
  --service durlinks-go \
  --health http://127.0.0.1:8789/ \
  --health http://127.0.0.1:8788/
```

在 PowerShell / cmd 里执行时去掉 `MSYS_NO_PATHCONV=1` 前缀；Git Bash 里必须加，否则 `/opt/durlinks-go` 会被 MSYS 改写成 `D:/Program Files/.../opt/durlinks-go`。

脚本行为：

- 远端 `sha256` 与本地一致 → 打印「已是最新版本」，**不上传、不重启**（约 0.5 秒）
- 不一致 → 备份 → SFTP 上传到 `durlinks-server.new.<epoch>` → 校验 → `mv` 原子替换 → `systemctl restart`
- 重启后探活，任一 URL 非 2xx/3xx → 自动用备份回滚并重启
- 目标路径取自 `systemctl show durlinks-go -p ExecStart`，不靠文件名猜

`--dry-run` 只比对差异；`--force` 强制重推（验证链路时用）。

## 验证

```bash
sha256sum /opt/durlinks-go/durlinks-server                 # 与本地 dist 一致
systemctl is-active durlinks-go                            # active
systemctl show -p ActiveEnterTimestamp --value durlinks-go # 启动时间应晚于替换时间
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8789/
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8788/
curl -s http://127.0.0.1:8788/console/assets/admin.js | grep -c toggleAllChannels   # 确认 embed 资源是这一版
```

最后一条别省：**二进制哈希对得上，不代表浏览器拿到的是新资源**，还要确认 embed 进去的静态文件确实是这一版（`admin.css?v=N` / `admin.js?v=N` 是否已递增）。

## 回滚

```bash
ls -1t /opt/durlinks-go/durlinks-server.bak.* | head -3
mv -f /opt/durlinks-go/durlinks-server.bak.<时间戳> /opt/durlinks-go/durlinks-server
chmod 755 /opt/durlinks-go/durlinks-server
systemctl restart durlinks-go
```

## 已知坑

| 现象 | 原因 | 处理 |
|---|---|---|
| 上传几秒就断，`Socket is closed` | 用 `exec cat >` 传大文件 | 改用 SFTP（脚本已是） |
| `Text file busy` | 直接覆盖运行中的二进制 | 先传临时名再 `mv` |
| 部署「成功」但页面没变 | 远端文件名不是 `ExecStart` 指向的文件 | 脚本会打印「部署到 …（取自 ExecStart）」 |
| `mv: cannot stat '...new'` | 固定临时名被其他流程消费 | 用唯一后缀 |
| Git Bash 里路径变 `D:/Program Files/...` | MSYS 路径转换 | `MSYS_NO_PATHCONV=1` |
| 重启后 502 | 新版本起不来 | 查 `journalctl -u durlinks-go -n 100`，或回滚 |

一次完整的失败复盘见技能 `ssh-binary-deploy` 的 `references/incident-2026-11-29.md`（用户级技能目录 `~/.workbuddy/skills/ssh-binary-deploy/`）。
