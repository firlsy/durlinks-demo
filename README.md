# DurLinks-demo · Link Repository

[README_zh.md](README_zh.md)

DurLinks-demo collects links scattered across browser bookmarks, chat history, and Excel files into one self-hosted repository. The public site is read-only and needs no login; the admin console centralizes curation. Data stays in your own database. A single Go binary serves both the public port (`8789`) and the admin port (`8788`), backed by SQLite or PostgreSQL.

- Public: keyword, group, platform, tag, and source filters; card layout; mobile-friendly
- Admin: link CRUD, publishing libraries, category dictionaries, Excel / browser-bookmark / OPML import, OPML export (title/link/group only — use the data package for a full backup), AI enrichment, users, and MFA
- Memory points: each link can carry an admin-only one-line memory point / internal note (≤500 chars, searchable in the admin console, shown under the title in the publish list; AI recognition drafts one for review). It never appears on the public site, in RSS/OPML, or in the ordinary Excel export — only the whole-site data package includes it, so do not share data packages publicly
- Manual-ok mark: links a human can open but probes keep failing (bot challenges, login walls, region blocks) can be vouched for by an admin — the public page shows them as available, later probe verdicts no longer overwrite the mark (recorded in check history only), they are never auto-hidden, and marking an auto-hidden grey link brings it back (manual hides are untouched). Single/batch mark and clear, an edit-form switch, and changing the URL clears the mark; who/when is admin-only, the ordinary Excel export omits it, and the whole-site data package carries and restores it
- Featured channel: star links into a cross-library featured tab (count badge on the public tab and the admin sidebar, ⭐ badge on ordinary public cards), batch star/unstar from the publish list (idempotent — repeats never reshuffle the order), and hand-order the channel with up/down moves in the admin featured view (manual order wins; not-yet-ordered stars follow newest-first, new stars append after a manual order). The same order drives the public tab, the APIs and the featured RSS feed
- RSS: public feeds for latest / featured / hot links at `/rss.xml`, `/rss.xml?featured=1`, `/rss.xml?hot=1`
- One-click collect (bookmarklet): drag "⭐ Collect to DurLinks-demo" from the task center to the bookmarks bar; clicking it on any page opens a collect popup (prefilled title/URL, library picker, duplicate warning) that creates a recognition task — AI fills the fields and you confirm the import in the task center. Logged-out visits detour through login (incl. MFA) and return to the collect page
- Suspected-duplicate hints: imports (Excel/bookmarks/OPML/AI intake/recognition tasks/data package), link creation and submissions flag URL variants (http/https, www., trailing slash, utm/fbclid/gclid tracking params, default ports, fragment) of existing links as suspected duplicates in the report — hint only, never auto-skipped or blocked; exact duplicates keep the old skip/409 behavior
- History & audit: per-link validity-check history kept for 90 days (editor section + check-list rows), an admin audit log covering admin write operations (plus login success/failure), visible to super admins only and kept for 180 days, filterable by actor / action / date range, and a hot list ranked by all-time clicks (`?hot=1`) or this week's (`?hot=week`, last 7 days; the admin list shows each link's 7-day clicks next to its total)
- Themes & site branding: four themes (brand cream / classic blue-white / dark / mint fresh) — super admins set the site-wide theme and their own, ordinary admins only their own, personal wins over site-wide and empty personal follows the site; visitors only ever see the site theme. System settings are tabbed now, holding site info (name / short name / subtitle / contact / ICP filing / copyright, super-admin writable, built-in defaults until set) and personal settings as a sub-tab. Logo / favicon upload replaces the brand icon site-wide (public / admin / login / MFA) with one-click restore of the built-in icon; data export (Excel / OPML / whole-site package) is super-admin only — ordinary admins have no export entry
- Content-change monitoring: server checks also record the page title and landing domain; a drastically changed title, a jump to a new domain, or a parked page flags the link "content changed" (reason + time) in the admin console only — never on the public site. After verifying, an admin confirms "no problem" to re-baseline; auto-clearing needs positive recovery evidence (title similar to baseline again / domain back / parked markers gone), so one round that fails to read a title never clears the flag
- Undo: batch/single delete, hide, move, star, copy and group-rename offer a 30-second undo bar. Undo restores field-by-field (only what the operation changed); rows someone else edited meanwhile are skipped and counted, concurrent edits are never overwritten, and an approved submission can never be pushed back to pending
- Import dry-run: Excel / bookmarks / OPML / whole-site package / recognition-task imports can be previewed first — added / duplicate-skipped / failed report ("of which N can replace auto-hidden links" is a sub-item of skipped, confirmed separately after import). Dry-run writes nothing and no audit entry, and shares the exact classification pipeline with the real import
- Submission AI adoption: recognition results are adopted field-by-field with checkboxes (select all / none, long-field folding, overwrite / append modes); recognition can fill version / remarks / extraction code / expiry / sub-links (left empty unless the page states them — never invented); the recognition preview persists server-side across dialog closes; manual edits win over AI adoption. The LLM settings page has a one-click test that sends a real request to each provider's currently selected model
- Public collect box: visitors collect links into a browser-local box (localStorage, 200 max), export as text / browser-bookmark file, or mint a server short-code share page (stores link ids only and re-checks public visibility on every view, so links hidden or deleted after sharing disappear). Share minting is rate-limited per IP per day (default 10, super-admin adjustable, 0 = unlimited), the box has a master switch, and share-link lifetime is configurable (default 90 days)
- Public-site controls: super admins toggle submissions, the announcement bar, featured / hot tabs and RSS, and set page size, default sort and maintenance mode (maintenance returns the maintenance notice for public pages and APIs alike, click beacons stop counting, the admin console is unaffected). Hand-crafted parameters (`?sort=hot`, `/rss.xml?hot=1`) do not bypass a disabled switch
- Audit & featured management: the audit log has its own page (super admins only), filterable by actor / action / date with CSV export (the export file never contains the export action itself); a featured-management dialog centralizes starring / unstarring / ordering. Admin dialogs follow one rule: ESC or the close button closes them, clicking the backdrop does not — no losing a form to a stray click
- Feedback & notification matrix: visitors can report a broken link from the public site, and admins configure notifications as an event × channel matrix (which events go to DingTalk / email), instead of one switch per channel. Submission review lives on the "front-end admin" page
- Front-end languages: the public site switches between Simplified Chinese, English and Traditional Chinese; the super admin sets the site default and visitors can override it locally. Filter dropdowns are searchable, keyword search matches multiple words in any order, long titles expand in place, and cards offer copy-name / copy-link buttons
- API tokens & API reference: admins create API tokens for native clients (name / note / expiry incl. long-lived, read-only or read-write, permissions follow the owner's role, sensitive operations still require the password; only the hash is stored and the plaintext is shown once). The full HTTP API is documented in [docs/API.md](docs/API.md), including public `GET /api/site-info` and `GET /api/version` endpoints for clients and a client channel in click counting
- Review & marking in link lists: pending submissions in the publish / featured / group lists offer "go to review", opening the review dialog in place without leaving the page; the same lists offer mark-available / mark-invalid (the manual-ok mark) per row and in batch, with per-row results reflected exactly (skipped rows never flip in the UI)
- Batch tag / group input: in the link editor, tags, groups and platforms accept pasted multi-line text or `#`-separated values (`#tag1#tag2` works without spaces; `#` is stripped, new names join the category dictionary on save). A value containing an internal space is kept as-is and only flagged by name, never auto-modified
- Deployment: no runtime dependency; build one binary and run it on Linux or Windows
- Default admin account: `admin`; the initial password is generated on first start and written to `data/admin-initial-password.txt`

> Version v1.9.1 · Both ports are rendered directly by the Go server (`Web.Mode=go`, `Web.AdminMode=go`); no separate static site is required.
>
> Since v1.9.1 (unreleased, version still 1.9.1): four themes (site-wide / personal, personal wins), tabbed system settings with site info, Logo / favicon upload, data export restricted to super admins, content-change monitoring (title overhaul / new domain / parked page), 30-second undo for batch and single operations, import dry-run, field-by-field AI adoption for submissions (overwrite / append) with persisted recognition previews, LLM one-click test, public collect box with short-code share pages, public-site controls (submissions / announcement / featured & hot tabs / RSS switches, page size, default sort, maintenance mode), audit-log page with CSV export, featured-management dialog, and the ESC-to-close dialog rule; then visitor feedback with an event × channel notification matrix, front-end trilingual UI (zh-CN / en / zh-TW) with searchable filter dropdowns and multi-keyword search, API tokens with the [docs/API.md](docs/API.md) reference and public site-info / version endpoints for native clients, in-place "go to review" plus mark-available / mark-invalid (single and batch) in the publish / featured / group lists, and batch tag / group / platform paste input (multi-line or `#`-separated). See the feature list above.
>
> New in v1.9.0: a large consolidation release — featured channel and hot list with click statistics, whole-site show/hide for publishing libraries with full isolation, check-task target snapshots with duplicate-submission dedupe, grey-link bulk recheck, empty-category detection and cleanup for groups/tags/platforms/link types, submission-review editing, two-step MFA login, a new link-folder brand icon across public/admin/login/MFA, and admin list scroll preservation. Category usage counting now follows one rule (all undeleted links, including site-hidden libraries and pending submissions) shared by empty detection, deletion rechecks and case-duplicate merging.
>
> New in v1.8.35: the small icon in front of every link name is now the site's own favicon. Saving a link (create or edit) resolves the page's `<link rel="icon">` candidates in the background (vector and large sizes first) and falls back to `/favicon.ico`; a candidate only counts when its bytes really are an image, and the result is stored in the new `Links."IconUrl"` column. Existing rows are filled by the Fill icons button in Publish management (selected rows only when something is checked, otherwise the 200 least recently attempted links), and each host is fetched at most once per 30 minutes. Invalid URLs (magnet / ed2k / thunder included), refused fetches and a 6-second timeout never block the save or change existing behaviour: the list falls back to the original source letter badge. Editing a link clears the old icon only when the host changes, and a failed image load reveals the letter badge again. Rows whose check failed (broken / warn / unreachable / timeout) are now greyed out with a "check failed" tooltip, while blocked (401/403) and unchecked stay white.
>
> New in v1.8.34: the task center gained a link validity checker with three triggers — manual (all / selected / failed / single row, background job with progress), scheduled (6/12/24/72/168-hour interval), and AI-assisted (cause + fix suggestion, optionally automatic after a run). Results live on the link and are shown as ok / broken / blocked / warn / timeout / unreachable / unsupported / unchecked badges with filters; scheduled runs notify DingTalk / email when failures appear. The default task-center view shows one section per publishing library with total/failed/unchecked counts, an anomaly-first preview and a link into that library's paginated rows; a library filter and cross-group selection are available. Each row under Publish management also has a Check action and a dedicated check-status badge showing the stored status/error. Probes use HEAD first and fall back to a 2 KiB range GET only for 400/403/405/501, follow at most 5 redirects, and share a 12-second budget per link. HTTP 408/504 and network timeouts map to timeout; redirect/network failures do not trigger another GET, and stored errors omit the full request URL.
>
> New in v1.8.33: the submission ID is no longer the sequential `S000123` but `S{YYYYMMDD}` + 4 random digits (e.g. `S202612031842`), minted at submit time and stored in `Submissions."Code"`, so it no longer reveals how many submissions the site receives; legacy batches are backfilled once from their own `CreatedAt` and existing codes are never rewritten. The binary now reports its version: `durlinks-server --version` (same constant as the console footer badge).
>
> New in v1.8.32: links behind a security-verification / anti-bot page (Cloudflare, captcha) are no longer recognized from the challenge itself — the page is dropped and the model describes the site's purpose from its own knowledge (`summaryFrom=ai`); any echoed verification wording is scrubbed before storing (domain-title fallback, empty summary), and the no-LLM task path skips verification pages as well. Fields and the import flow are unchanged. Also fixed the submission-management tables: the stats cards' `display:grid` style leaked into the submission-batch / IP-stats tables and squeezed the content column to one character per line; the tables now use a dedicated `sub-batch` class.
>
> New in v1.8.31: the task center can dispatch its own tasks (paste links + pick a library, defaulting to the default publish library); a finished task has a row-level Import button, so the preview is no longer a mandatory step; each row gained a checkbox with select-all and batch import, importing every selected task into its own library.
>
> New in v1.8.30: recognition reads the page source first (`<title>`, `description`, `og:*`, keywords, first `<h1>`) and hands it to the model, so a bare domain now yields a real title and summary instead of an empty row. Recognition is a background task: submit and close the dialog, then track it in the new Task Center (next to Publish management) to preview, edit, delete, or import into a chosen library — the task defaults to the library the import was started from, and the preview reuses the New link editor.
>
> New in v1.8.29: a GitHub link's repository About is fetched before recognition and becomes the summary — also when the model fails, returns nothing, or no LLM is configured at all. A failed recognition now says why, per row (model timeout, unreachable host, bad key, rate limit, quota, upstream 5xx, empty output, invalid JSON, or a proxy's `HTTP 502/504`), each line bounded to 25 s so the proxy cannot cut the answer first. The link-type field is an editable dropdown again, and new link types / groups / platforms are written into the option dictionaries on save. See `docs/VERSION.md` for the full list, including the v1.8.28 review fixes folded into this release.

---

## 1. Quick start

### 1.1 Build

Go 1.27+ is required (see `go.mod`; the toolchain is downloaded automatically).

```bash
# Host platform: Linux/macOS -> run/durlinks-server, Windows -> run/durlinks-server.exe
bash deploy/go/build-local.sh
```

For a Linux server, cross-compile a static binary:

```bash
bash deploy/go/build-linux.sh          # amd64 -> dist/durlinks-server-linux-amd64
bash deploy/go/build-linux.sh arm64    # ARM servers
```

### 1.2 Configure (optional)

On first start, if `appsettings.json` is absent, the program creates one with a random 48-character JWT secret. Edit it only if you need custom ports or LAN access:

```json
{
  "Database": { "Provider": "sqlite", "Path": "data/durlinks.db" },
  "Kestrel": { "Host": "localhost" },
  "Ports": { "Public": 8789, "Admin": 8788 },
  "Web": { "Mode": "go", "AdminMode": "go" },
  "Jwt": { "Secret": "randomly generated on first start" }
}
```

- To set your own secret: `openssl rand -base64 48`; use at least 32 characters.
- The default bind is loopback (`localhost`) only. To listen publicly, explicitly set `Kestrel:Host` to `0.0.0.0`; binding locally behind a reverse proxy is preferred, and then `Security:BehindProxy` must be `true` (see 4.5).
- UTF-8 with BOM is accepted for configuration files.
- Every setting can be overridden by an environment variable (see section 3).
- `appsettings.example.json` is a reference only; it is not loaded.

### 1.3 Run

```bash
cd run
./durlinks-server          # Windows: durlinks-server.exe
```

Windows release package: unzip and double-click `start.bat`. The service starts in about one second and detaches from the console; closing the window does not stop it. Use `stop.bat` to stop it, or `start.bat fg` for foreground debugging.

- Public site: <http://localhost:8789> (no login)
- Admin console: <http://localhost:8788> — account `admin`, password in `data/admin-initial-password.txt`
- Database: `data/durlinks.db` (SQLite, created on first start)
- The generated `appsettings.json` contains the JWT secret; treat it as a key file.
- Set `DURLINKS_ADMIN_PASSWORD` to provide the initial password yourself; otherwise a random one is generated and written to disk.
- Windows background logs: `logs/server.log`

Once both ports are up, no additional runtime or static site directory is needed.

---

## 2. Repository layout

| Path | Purpose |
|---|---|
| `src/Durlinks.GoServer` | Complete Go server: single binary, server-rendered public site and admin console |
| `web/`, `webadmin/` | Embedded templates and static assets under `src/Durlinks.GoServer/` (`go:embed`) |
| `deploy/go/` | Build and local-start scripts |
| `deploy/windows/` | Windows start/stop scripts |
| `deploy/` | Dockerfile, Compose files, and systemd unit |
| `docs/` | Database notes, deployment notes, version history, and the API reference (`docs/API.md`, in Chinese) |

Stack: Go · `net/http` + `html/template` + `go:embed` · SQLite (modernc) / PostgreSQL (pgx) · JWT and password hashing.

---

## 3. Configuration

Configuration file: `appsettings.json` next to the binary. Environment variables take precedence.

| JSON key | Environment variable | Default | Purpose |
|---|---|---|---|
| `Database:Provider` | `DURLINKS_DB_PROVIDER` | `sqlite` | `sqlite` or `postgres` |
| `Database:Path` | `DURLINKS_DB_PATH` | `data/durlinks.db` | SQLite path relative to the base directory |
| `ConnectionStrings:Postgres` | `DURLINKS_POSTGRES` | — | PostgreSQL DSN; both `postgres://…` and `Host=x;Port=5432;…` forms are supported |
| `Kestrel:Host` | `DURLINKS_HOST` | `localhost` | Loopback by default; set to `0.0.0.0` only for explicit public binding |
| `Ports:Public` / `Ports:Admin` | `DURLINKS_PORT_PUBLIC` / `DURLINKS_PORT_ADMIN` | `8789` / `8788` | Public and admin ports |
| `Jwt:Secret` | `DURLINKS_JWT_SECRET` | random 48 chars | Use at least 32 random characters in production |
| `Web:Mode` / `Web:AdminMode` | — | `go` | `go` = server-rendered; `static` = legacy static site |
| `Security:BehindProxy` | `DURLINKS_BEHIND_PROXY` | `false` | Must be `true` behind a reverse proxy; trusts `X-Real-IP` / `X-Forwarded-For` / `X-Forwarded-Proto` from trusted proxies |
| `Security:TrustedProxies` | `DURLINKS_TRUSTED_PROXIES` | empty (loopback only) | Comma-separated proxy IPs / CIDRs allowed to rewrite client IP headers |
| `Security:CookieSecure` | `DURLINKS_COOKIE_SECURE` | auto | Force Secure cookie over HTTPS |
| `StaticFiles:UserDir` / `StaticFiles:AdminDir` | `DURLINKS_STATIC_USER` / `DURLINKS_STATIC_ADMIN` | `wwwroot-user` / `wwwroot-admin` | Legacy static-site directories for `Web.Mode=static` |
| `Database:SeedXlsx` | `DURLINKS_SEED_XLSX` | — | Optional xlsx seed file imported on first start |
| `DURLINKS_ADMIN_PASSWORD` | same | random on first start | Only used when the database is first created |
| `DURLINKS_GITHUB_TOKEN` | same | — | Optional GitHub token used when reading repository About pages; raises the API limit from 60 to 5000 requests/hour |

---

## 4. Deployment

### 4.1 Linux binary with systemd

```bash
# 1) Cross-compile on the development machine
bash deploy/go/build-linux.sh              # amd64
bash deploy/go/build-linux.sh arm64        # ARM

# 2) Service user and directories
sudo useradd -r -s /usr/sbin/nologin durlinks 2>/dev/null || true
sudo mkdir -p /opt/durlinks/app /opt/durlinks/data
sudo install -m 0755 dist/durlinks-server-linux-amd64 /opt/durlinks/app/durlinks-server
sudo chown -R durlinks:durlinks /opt/durlinks

# 3) Configuration
sudo tee /opt/durlinks/app/appsettings.json >/dev/null <<'EOF'
{
  "Database": { "Provider": "sqlite", "Path": "/opt/durlinks/data/durlinks.db" },
  "Kestrel": { "Host": "localhost" },
  "Ports": { "Public": 8789, "Admin": 8788 },
  "Web": { "Mode": "go", "AdminMode": "go" },
  "Security": { "BehindProxy": true },
  "Jwt": { "Secret": "paste-the-output-of-openssl-rand-base64-48" }
}
EOF
sudo chown durlinks:durlinks /opt/durlinks/app/appsettings.json
sudo chmod 600 /opt/durlinks/app/appsettings.json

# 4) systemd
sudo cp deploy/durlinks.service /etc/systemd/system/durlinks.service
sudo systemctl daemon-reload
sudo systemctl enable --now durlinks
sudo systemctl status durlinks --no-pager
```

Notes:

- JWT secret must be at least 32 characters; placeholder values containing `CHANGE_ME` or starting with `dev-` are rejected in production.
- For PostgreSQL, set `Database.Provider` to `postgres` and add `ConnectionStrings:Postgres`.
- The import template is embedded in the binary; no extra xlsx upload is needed.
- Upgrade = replace the binary and `sudo systemctl restart durlinks`; data stays under `/opt/durlinks/data/`.
- This repository is **durlinks-demo**: its test instance runs as `durlinks-demo.service` in `/opt/durlinks-demo`. The `durlinks` user/unit and `/opt/durlinks` paths above belong to a **separate project** on the same host — never restart or overwrite it (see `docs/DEPLOY-TEST.md` → "Naming").

Incremental deployment (build → SFTP → sha256 check → atomic replace → restart → health check → rollback) is documented in `docs/DEPLOY-TEST.md`.

```bash
bash deploy/go/build-linux.sh amd64 && python deploy/go/remote_deploy.py \
  --binary dist/durlinks-server-linux-amd64 --service durlinks-demo \
  --remote-dir /opt/durlinks-demo --health http://127.0.0.1:8789/
```

Credentials are read from root-level `secrets.env`, which is not committed. It holds
`SERVER_HOST` / `SERVER_SSH_PORT` / `SERVER_USER` / `SERVER_PASSWORD` and must also carry an
SSH trust anchor: `SERVER_HOST_KEY_SHA256=SHA256:<base64>` (pinned host-key fingerprint), or a
`known_hosts` entry for the server (path overridable via `SERVER_KNOWN_HOSTS`). Without one
the deploy scripts refuse to connect — there is no silent first-use trust. Source priority is
CLI flag > env file > process environment, so the env file is authoritative over residual
shell values; `--password` on the command line is refused. See `docs/DEPLOY-TEST.md`.

### 4.2 Windows one-click start

Scripts under `deploy/windows/` handle GBK encoding and port checks:

```
deploy\windows\start.bat             :: foreground, Ctrl+C to stop
deploy\windows\start-background.bat  :: background
deploy\windows\stop.bat              :: stop
```

Build `run/durlinks-server.exe`, double-click `start.bat`, then open <http://localhost:8788>.

### 4.3 Docker Compose

The repo ships a Go Dockerfile (`deploy/Dockerfile`, multi-stage; the final image is just the binary plus CA certificates). Run both Compose stacks **from the repository root** (that is the build context); the Go server renders both ports directly, so no nginx / static-site container is needed.

**SQLite single-host** (`deploy/docker-compose.yml`, service `durlinks`, includes its own build):

```bash
# JWT secret must be at least 32 chars; placeholders are rejected at startup
JWT_SECRET="$(openssl rand -base64 48)" \
  docker compose -f deploy/docker-compose.yml up -d --build
```

- Ports `8789` / `8788` bind all host interfaces — **never expose the admin port 8788 to the public internet**; for public deployment use the production stack plus a reverse proxy below, or change the mapping to `127.0.0.1:8788:8788` yourself.
- Data lives in `data/` at the repository root on the host (volume `../data:/app/data`, relative to `deploy/`); the database and the initial-password file are both there.
- Initial `admin` password: generated randomly on first start and written to `data/admin-initial-password.txt` on the host (**never to the container log**). To preset it, add `DURLINKS_ADMIN_PASSWORD: "<strong-password>"` to the compose `environment:` (first database creation only; exporting it in your shell does not pass it into the container).

**PostgreSQL production** (`deploy/docker-compose.prod.yml`, services `db` + `api`): it uses a prebuilt `durlinks-demo:latest` image and has **no build section** — build the image first, then configure `.env`, in that order:

```bash
# 1) Build the image (from the repository root)
docker build -f deploy/Dockerfile -t durlinks-demo:latest .

# 2) Configure: set PG_PASSWORD and JWT_SECRET (>=32 chars);
#    PG_DATABASE / PG_USER / API_IMAGE are optional
cp deploy/.env.example deploy/.env
# edit deploy/.env

# 3) Start (.env is read from deploy/)
docker compose -f deploy/docker-compose.prod.yml up -d
```

- Ports bind `127.0.0.1:8789` / `127.0.0.1:8788` only, so a **reverse proxy in front is mandatory** (nginx / Caddy / Lucky, see 4.5); the compose file already sets `DURLINKS_BEHIND_PROXY=true` and `DURLINKS_COOKIE_SECURE=true`, and the proxy must overwrite `X-Real-IP` / `X-Forwarded-For`.
- Data: PostgreSQL lives in the named volume `pgdata`; the app `data/` is `deploy/data/` on the host (volume `./data:/app/data`, relative to `deploy/`) — not the same directory as the SQLite stack's repo-root `data/`.
- Initial `admin` password: generated randomly on first start and written to `deploy/data/admin-initial-password.txt` on the host (**never to the container log**). To preset it, set `ADMIN_PASSWORD` in `deploy/.env` (first database creation only; changing it later does not change the existing password — use the admin console).

**Upgrade** (data stays in the volumes; swapping the image loses nothing):

```bash
git pull
# SQLite stack: rebuild and restart (keep the same JWT_SECRET)
JWT_SECRET="<the-same-secret-as-before>" docker compose -f deploy/docker-compose.yml up -d --build
# Production stack: rebuild the image, then up (deploy/.env untouched)
docker build -f deploy/Dockerfile -t durlinks-demo:latest .
docker compose -f deploy/docker-compose.prod.yml up -d
```

Keep the JWT secret identical across upgrades; changing it invalidates all login tokens (users just log in again; data is unaffected).

**Backup**:

```bash
# SQLite stack: stop, copy the database file (or the whole data/), start
docker compose -f deploy/docker-compose.yml stop
cp data/durlinks.db /backup/durlinks-$(date +%F).db
docker compose -f deploy/docker-compose.yml start

# Production stack: pg_dump (PG_USER / PG_DATABASE per deploy/.env, default durlinks_demo)
docker compose -f deploy/docker-compose.prod.yml exec db \
  pg_dump -U durlinks_demo -Fc durlinks_demo > durlinks-$(date +%F).dump
# Restore: cat durlinks-YYYY-MM-DD.dump | docker compose -f deploy/docker-compose.prod.yml exec -T db \
#   pg_restore -U durlinks_demo -d durlinks_demo --clean
```

Environment-variable configuration works as in 4.4.

### 4.4 Environment-only start

```bash
DURLINKS_DB_PROVIDER=postgres \
DURLINKS_POSTGRES="Host=db;Port=5432;Database=durlinks;Username=durlinks;Password=xxx" \
DURLINKS_HOST=0.0.0.0 \
DURLINKS_JWT_SECRET="<at-least-32-random-chars>" \
./durlinks-server
```

For SQLite, no variables are required; a `data/` directory next to the binary is enough.

### 4.5 Reverse proxy and HTTPS

Point two hostnames at the two ports:

```nginx
server {
    listen 443 ssl http2;
    server_name links.example.com;
    location / {
        proxy_pass http://127.0.0.1:8789;
        proxy_set_header Host $host;
        # Override with $remote_addr; never append with $proxy_add_x_forwarded_for.
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $remote_addr;
    }
}
server {
    listen 443 ssl http2;
    server_name links-admin.example.com;
    location / {
        proxy_pass http://127.0.0.1:8788;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $remote_addr;
    }
}
```

Single hostname: proxy `/` to 8789 and `/console/` to 8788. Behind a reverse proxy you must set `Security:BehindProxy=true` (keep `Kestrel:Host=localhost` so only the proxy can reach the app); without it the app never trusts proxy headers, so submission IPs are recorded as `127.0.0.1` and per-IP rate limits break. The proxy must overwrite `X-Real-IP` and `X-Forwarded-For`; otherwise clients can spoof the IP used for submission rate limits.

---

## 5. Database

- SQLite (default): zero dependencies; back up by copying `durlinks.db`.
- PostgreSQL (multi-user): set `Database:Provider=postgres` and `ConnectionStrings:Postgres`.

```sql
CREATE USER durlinks WITH PASSWORD '<strong-password>';
CREATE DATABASE durlinks OWNER durlinks;
```

Switching providers does not migrate data automatically; use the admin export/import features. Schema upgrades are idempotent. See `docs/DATABASE.md`.

---

## 6. Backup and restore

```bash
# SQLite
cp /opt/durlinks/data/durlinks.db /backup/durlinks-$(date +%F).db

# PostgreSQL
pg_dump -U durlinks -Fc durlinks > durlinks-$(date +%F).dump

# Keep the configuration as well
cp /opt/durlinks/app/appsettings.json /backup/
```

Restore by putting the database back (or `pg_restore`) and replacing `appsettings.json`, then restart the service. The admin package export produces a zip with links, libraries, and statistics for cross-machine migration.

Note on pending submissions in the data package: pending submissions in site-visible libraries are exported with the package (the count is stated in the package README.txt and stats.json as `pendingSubmissions`), and restoring the package publishes them directly without review — check them before restoring. Pending submissions in site-hidden libraries are not exported (`siteHiddenPendingSubmissions`). A `libraries.json` that fails validation no longer rejects the whole package: library creation is skipped with a warning and the links restore into the chosen library; individual over-limit link rows are likewise skipped and reported.

---

## 7. Excel import

Download the template from the admin console's **Import Excel** dialog. The template is embedded in the binary; place a custom `templates/<import-template>.xlsx` next to the binary to override it.

Template columns (14): sequence / link type / category / title / URL / extraction code / netdisk expiry / platform / version / sub-links / tags / remarks / AI summary / memory point (import matches by header name, order may vary). The ordinary Excel export has 14 columns (sequence / link type / category / title / URL / sub-links / extraction code / netdisk expiry / platform / version / remarks / AI summary / tags / added time, no memory point); the data-package export appends memory point, manual-ok (mark time) and marked-by as columns 15-17.

- Sequence and AI summary are generated automatically.
- Memory point is the admin-only internal note (≤500 chars; the template header also accepts the internal-note alias): importing fills it, the ordinary Excel export omits it, and only the data package carries it. Older templates without the column still import.
- Manual-ok / marked-by are data-package columns: import recognizes the manual-ok column (mark time, or a hand-written yes marks at import time) and restores the mark with its available status; older packages without the columns import unmarked, and an exact-duplicate skip never touches the existing row's mark.
- Added time is written by the server; it is not part of the template.
- Extraction code and expiry apply only to netdisk links.
- Direct-download links require a platform.
- Large imports run in the background and keep progress after closing the dialog.

---

## 8. Security checklist

1. Change the `admin` password immediately and delete `data/admin-initial-password.txt`.
2. Replace the generated JWT secret with your own strong value.
3. Use a strong database password and bind the database to localhost or a private network.
4. Do not expose port 8788 directly to the public internet; use proxy authentication or an IP allowlist.
5. Enable MFA for `admin`.
6. Never commit `secrets.env`, `appsettings.json`, or database files.
7. Ensure the reverse proxy overwrites `X-Real-IP` / `X-Forwarded-For` so rate limits work.
8. DingTalk webhooks and SMTP passwords are stored in the database; treat backups as sensitive data.

---

## 9. FAQ

**Port already in use** — the service is already running or another process owns 8788/8789. On Windows use `stop.bat`, or `start.bat -force` to stop only this project.

**CSS/JS changes not visible** — assets are embedded via `go:embed`; rebuild with `bash deploy/go/build-local.sh` and restart.

**Admin login works but API returns 401** — the token expired or the binary is out of date; log in again, then rebuild/redeploy if it persists.

**Blank admin login page** — do not use the old static site directory; both pages are rendered by Go.

**Excel time format error** — current builds parse Excel time as +08:00 and store UTC; re-import old files.

---

## 10. Development and release

```bash
cd src/Durlinks.GoServer
go vet ./...                          # static checks
go build -trimpath -ldflags "-s -w" . # local build
bash ../../deploy/go/build-local.sh   # full local build and deploy to run/
```

Version history: `docs/VERSION.md`. Before committing, check `git status` for `secrets.env`, database files, bookmark exports, or `.workbuddy/` memory files.

## License

Licensed under the [Apache License 2.0](LICENSE). The DurLinks / DurLinks-demo names and brand icon are not granted by this license; see Section 6 (Trademarks) of the license.
