# Durlinks Go Server

This is the Go server for the Durlinks link repository. One process listens on two ports:

- Public `:8789` — read-only; only public search GET endpoints are allowed
- Admin `:8788` — full access; every endpoint except login/captcha requires JWT

See the repository root [README](../../README.md) for installation and deployment guides.

## Build

```bash
cd src/Durlinks.GoServer
go build -trimpath -ldflags "-s -w" -o durlinks-server.exe .
```

Dependencies: `modernc.org/sqlite` (pure Go, no CGO), `github.com/jackc/pgx/v5`, and `github.com/xuri/excelize/v2`.

## Run

```bash
# Local development (a temporary secret is generated if none is configured)
DURLINKS_ENV=development ./durlinks-server.exe -base ./run

# Production
DURLINKS_JWT_SECRET="<at-least-32-random-chars>" ./durlinks-server.exe -base /opt/durlinks
```

On first start the server creates the database, the `admin` account (random initial password written to `data/admin-initial-password.txt`, or preset via `DURLINKS_ADMIN_PASSWORD`), a default publishing library, and a placeholder LLM config.

### Base directory layout

```
appsettings.json      configuration (config.json is also accepted)
data/durlinks.db      SQLite database (unused with provider=postgres)
templates/import-template.xlsx
wwwroot-user/         optional legacy static site for mode=static
wwwroot-admin/        optional legacy static admin site for adminMode=static
```

## Configuration

The JSON keys are case-insensitive:

```json
{
  "Database": { "Provider": "sqlite", "Path": "data/durlinks.db" },
  "ConnectionStrings": { "Postgres": "Host=...;Database=durlinks;Username=...;Password=..." },
  "Kestrel": { "Host": "localhost" },
  "Ports": { "Public": 8789, "Admin": 8788 },
  "StaticFiles": { "UserDir": "wwwroot-user", "AdminDir": "wwwroot-admin" },
  "Web": { "Mode": "go", "AdminMode": "go" },
  "Jwt": { "Secret": "at-least-32-random-chars" }
}
```

`Web.Mode` and `Web.AdminMode` control page rendering:

| Key | Value | Behavior | Dependency |
|---|---|---|---|
| `Web.Mode` | `go` (default) | Go renders the public site with `html/template`; templates and CSS are embedded | no frontend build |
| | `static` | Serve a legacy static site from `wwwroot-user` | external assets required |
| `Web.AdminMode` | `go` (default) | Go renders `/console`; login state uses an HttpOnly cookie | no frontend build |
| | `static` | Serve a legacy static admin site from `wwwroot-admin` | external assets required |

Navigation uses ordinary GET forms and links (filters, pagination, and library selection are reflected in the URL). Row actions and editing call the existing API via a small amount of inline JavaScript.

Environment variables take precedence: `DURLINKS_DB_PROVIDER`, `DURLINKS_DB_PATH`, `DURLINKS_POSTGRES`, `DURLINKS_PORT_PUBLIC`, `DURLINKS_PORT_ADMIN`, `DURLINKS_JWT_SECRET`, `DURLINKS_HOST`, `DURLINKS_STATIC_USER`, `DURLINKS_STATIC_ADMIN`, `DURLINKS_ADMIN_PASSWORD`, `DURLINKS_ENV`, `DURLINKS_BEHIND_PROXY`, `DURLINKS_TRUSTED_PROXIES`.

## Implemented modules

| Module | Main endpoints |
|---|---|
| Dashboard | `GET /api/admin/stats` |
| Links | `GET/POST/PUT/DELETE /api/admin/links*`, batch hide/delete/move/copy/dedupe |
| Submissions | `POST /api/submit`, `GET /api/admin/submissions*`, batch approve/reject |
| Publishing libraries | CRUD, channel toggles, drag ordering |
| Categories | groups, platforms, tags, link types |
| Users and MFA | `GET/POST /api/auth/users`, MFA setup/verify/disable |
| LLM | provider CRUD, default provider, model discovery, connectivity test |
| Import/export | Excel import with progress/cancel, xlsx template, data package export |
| Link checks | `GET /api/admin/checks*`, `POST /api/admin/checks/run`, settings, cancel and AI analysis |
| Notifications | DingTalk webhook and SMTP configuration/test |

Link probes keep the existing public-IP-only egress policy. They use HEAD first and a 2 KiB range GET only for 400/403/405/501, follow at most five redirects, and share a 12-second deadline per link. Network, timeout, and redirect errors are classified without another GET; 408/504 count as timeouts. Stored error text unwraps `url.Error` so URL credentials and query strings are not retained. The list API preserves `items` and adds `groups`; `grouped=1` returns every publishing library with aggregate counts and an anomaly-first preview, while `libraryId` selects the normal paginated detail. Admin link rows also carry the latest `CheckStatus`/error for the 发布管理 检测 column; public responses omit those fields.

## Security notes

- The public port is read-only except for `POST /api/submit`.
- Admin write endpoints require a Bearer token; cookies are only used for read-only page navigation.
- JWTs are checked against `Users.TokenVersion` on every request, so password changes and logout revoke old tokens.
- The admin logout endpoint is registered only on port 8788; `GET /console/logout` only redirects.
- Proxy headers are trusted only when `Security.BehindProxy` is enabled and the peer is an allowed proxy.
- Webhook URLs must be public HTTPS; redirects are revalidated and downgrades are rejected.

## Tests

```bash
go vet ./...
go test ./...
```

Static assets are embedded with `go:embed`; rebuild the binary after changing templates, CSS, or JavaScript.
