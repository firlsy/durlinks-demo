# Deploying to the Test Server (Go Single Binary)

The test server runs `durlinks-demo.service` — a statically linked single binary with all frontend templates, CSS, JS and import templates `go:embed`-ed into the binary. **Replacing one file + restarting the service** is all it takes: no static asset uploads, no Node or any other runtime.

> This document records no host addresses, domains or passwords. Connection details live in a
> `secrets.env` file (`SERVER_HOST` / `SERVER_SSH_PORT` / `SERVER_USER` / `SERVER_PASSWORD`,
> plus the SSH trust anchor below); it is git-ignored and may live **outside the repo** — pass
> its path with `--env-file`.
> In this workspace it is the "服务器信息.txt" file next to the GitHub key material, not a
> file inside the repository, so do not expect `./secrets.env` to exist.

## Naming: this project is `durlinks-demo`

This repository is **durlinks-demo**. On the shared test host there is a second, unrelated
project whose unit is `durlinks.service`, and the two must never be confused:

| | durlinks-demo (this project) | durlinks (another project) |
|---|---|---|
| systemd unit | `durlinks-demo.service` | `durlinks.service` |
| Directory | `/opt/durlinks-demo` | `/opt/durlinks/app` |
| Service user | `root` | `durlinks` |
| Env file | `/opt/durlinks-demo/durlinks.env` | `appsettings.json` in place |
| Deploy with | this document / `deploy/go/remote_deploy.py` | out of scope here |

- **Never** `systemctl restart durlinks`, `systemctl stop durlinks`, or `mv` anything into
  `/opt/durlinks/app` from this repo: that is the other project, and taking it down has
  nothing to do with durlinks-demo.
- `deploy/durlinks.service` and `deploy/go/build-release.sh` in this repo describe that
  standalone install (`/opt/durlinks`, user `durlinks`); they are **not** used for the demo
  host. The demo host only ever gets `/opt/durlinks-demo/durlinks-server` replaced.
- The unit name `durlinks-go` appears in older notes; it no longer exists — ignore it.

## SSH trust anchor (required)

The deploy scripts never trust a host key silently (no `AutoAddPolicy`). Every SSH connection
needs a trust anchor, one of:

- `SERVER_HOST_KEY_SHA256=SHA256:<base64>` in `secrets.env` — the pinned host-key fingerprint
  (server console: `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`), or `--host-key-sha256`; or
- a `known_hosts` entry for the server (`~/.ssh/known_hosts` by default; point elsewhere with
  `SERVER_KNOWN_HOSTS` in `secrets.env` or `--known-hosts`).

Without one, the scripts refuse to connect and print the first-trust steps (verify the
fingerprint out of band, `mkdir -p ~/.ssh && chmod 700 ~/.ssh`, `ssh-keyscan -t ed25519 ...`,
compare with `ssh-keygen -lf`). A changed host key is a separate, louder refusal: verify out of
band before deleting the old entry with `ssh-keygen -R` — it may be a man-in-the-middle.

Source priority for every connection setting (host / user / port / password / pin /
known_hosts) is **CLI flag > env file > process environment**: an explicit `--env-file` is
authoritative, so a residual `SERVER_PASSWORD` / `SERVER_HOST_KEY_SHA256` in the shell can
never override the file (it only fills keys the file lacks). A whitespace-only pin or
known_hosts value from any source is a configuration error, not "unset". `--password` on the
command line is refused; the password lives in the env file or the environment only.

`deploy/go/deploy-demo.sh` checks the anchor (`remote_deploy.py --preflight-host-key`) before
its gofmt/vet/test gate, so a missing pin/entry fails in seconds. It passes `--host` /
`--ssh-port` / `--user` / `--key-file` / `--known-hosts` / `--host-key-sha256` through to both
Python scripts.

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

### No Go toolchain on the dev machine? Build in Docker on the server

The frontend is `go:embed`-ed, so **any** UI change needs a rebuild; without a local Go you
can hand the source to the server and compile it there (this is how the 2026-12-07 chip fix
was shipped):

```bash
# 1) tar src/Durlinks.GoServer, SFTP it to /tmp/dl-build-<ts> on the host
# 2) build inside a golang image, then replace + restart + probe
docker run --rm -v /tmp/dl-build-<ts>:/src -w /src -v /tmp/dl-build-<ts>/out:/out \
  golang:1.27 sh -c 'export PATH=/usr/local/go/bin:$PATH GOPROXY=https://goproxy.cn,direct; \
    gofmt -l . && go vet ./... && go test ./... && \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w" -o /out/durlinks-server .'
```

Two traps, both learned the hard way:

- Use `sh -c`, **not** `sh -lc`: the login shell drops `/usr/local/go/bin` from `PATH` and every
  command fails with `gofmt: not found` / `go: not found`.
- Pin `golang:1.27` (matches `go.mod`); only `golang:1.27` and `golang:1.26-alpine` are present
  on the host, and `docker pull` of anything else is painfully slow there.

Then finish exactly like the one-click flow: verify `<out>/durlinks-server --version`, back up
`durlinks-server` with a timestamp, `install -m 755` + atomic `mv`, `systemctl restart
durlinks-demo`, probe 8789/8788/login, and roll the backup back on any failure.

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
