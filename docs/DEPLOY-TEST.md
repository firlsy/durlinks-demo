# Deploying to the Test Server (Go Single Binary)

The test server runs `durlinks-demo.service` — a statically linked single binary with all frontend templates, CSS, JS and import templates `go:embed`-ed into the binary. **Replacing one file + restarting the service** is all it takes: no static asset uploads, no Node or any other runtime.

> This document records no host addresses, domains or passwords. Connection details live in `secrets.env` at the repo root (already in `.gitignore`; `SERVER_HOST` / `SERVER_SSH_PORT` / `SERVER_USER` / `SERVER_PASSWORD`).

## Server layout

| Item | Location |
|---|---|
| systemd unit | `durlinks-demo.service` |
| Working directory | `/opt/durlinks-demo` |
| Executable | `/opt/durlinks-demo/durlinks-server` (the `ExecStart` in the unit) |
| Environment file | `/opt/durlinks-demo/durlinks.env` (`DURLINKS_*`, mode 600) |
| Database | PostgreSQL; connection string in `durlinks.env` as `DURLINKS_POSTGRES` |
| Public site | `127.0.0.1:8789`, exposed by a front reverse proxy |
| Admin console | `127.0.0.1:8788`, exposed by a front reverse proxy |
| Backups | `durlinks-server.bak.<timestamp>` in the same directory, last 5 kept |

> **Reverse proxy requirement**: whenever Nginx / Lucky / Caddy or any other proxy sits in front, you must set
> `DURLINKS_BEHIND_PROXY=true` in `durlinks.env`. Since v1.8.27, with `BehindProxy=false` the server **never trusts**
> `X-Real-IP` / `X-Forwarded-For`; submission IPs would be recorded as `127.0.0.1`, breaking both the
> "10 batches per IP per hour" rate limit and the IP submission leaderboard.
> Without an explicit `DURLINKS_TRUSTED_PROXIES`, only loopback is trusted (fine when the proxy runs on the same host);
> the front proxy must **overwrite** — not append — these two headers, otherwise clients can forge their IP and bypass rate limits.

## One-click deployment

```bash
# 1) Cross-compile (CGO_ENABLED=0, output dist/durlinks-server-linux-amd64)
bash deploy/go/build-linux.sh amd64

# 2) Push + restart + health probe
MSYS_NO_PATHCONV=1 python deploy/go/remote_deploy.py \
  --binary dist/durlinks-server-linux-amd64 \
  --env-file secrets.env \
  --remote-dir /opt/durlinks-demo \
  --service durlinks-demo \
  --health http://127.0.0.1:8789/ \
  --health http://127.0.0.1:8788/
```

In PowerShell / cmd drop the `MSYS_NO_PATHCONV=1` prefix; in Git Bash it is mandatory, otherwise MSYS rewrites `/opt/durlinks-demo` into `D:/Program Files/.../opt/durlinks-demo`.

Script behavior:

- Remote `sha256` matches local → prints "already up to date", **no upload, no restart** (~0.5 s)
- Mismatch → backup → SFTP upload to `durlinks-server.new.<epoch>` → verify → atomic `mv` → `systemctl restart`
- Health probe after restart; any URL not 2xx/3xx → automatic rollback to the backup and restart
- The target path comes from `systemctl show durlinks-demo -p ExecStart`, never guessed from filenames

`--dry-run` only compares; `--force` re-pushes unconditionally (useful when validating the pipeline).

## Verification

```bash
sha256sum /opt/durlinks-demo/durlinks-server               # must match local dist
/opt/durlinks-demo/durlinks-server --version               # expected release, e.g. durlinks-server 1.8.34
systemctl is-active durlinks-demo                          # active
systemctl show -p ActiveEnterTimestamp --value durlinks-demo # start time later than the replacement time
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8789/
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8788/
curl -s http://127.0.0.1:8788/console/assets/admin.js | grep -c 'check-group-all'   # confirm the embedded assets are this build
```

Do not skip the last check: **a matching binary hash does not mean the browser received the new assets**. Confirm the embedded static files really are this build (whether `admin.css?v=N` / `admin.js?v=N` have been bumped).

## Rollback

```bash
ls -1t /opt/durlinks-demo/durlinks-server.bak.* | head -3
mv -f /opt/durlinks-demo/durlinks-server.bak.<timestamp> /opt/durlinks-demo/durlinks-server
chmod 755 /opt/durlinks-demo/durlinks-server
systemctl restart durlinks-demo
```

## Known pitfalls

| Symptom | Cause | Fix |
|---|---|---|
| Upload drops within seconds, `Socket is closed` | Piping large files through `exec cat >` | Use SFTP (the script already does) |
| `Text file busy` | Overwriting a running binary in place | Upload to a temp name first, then `mv` |
| Deployment "succeeds" but the page is unchanged | Remote filename is not the file `ExecStart` points to | The script prints "deploying to … (from ExecStart)" |
| `mv: cannot stat '...new'` | A fixed temp name consumed by another flow | Use a unique suffix |
| Paths become `D:/Program Files/...` in Git Bash | MSYS path conversion | `MSYS_NO_PATHCONV=1` |
| 502 after restart | New version fails to start | Check `journalctl -u durlinks-demo -n 100`, or roll back |

A full post-mortem of one failed deployment is in the skill `ssh-binary-deploy` at `references/incident-2026-11-29.md` (user-level skill directory `~/.workbuddy/skills/ssh-binary-deploy/`).
