# Dual-Database Configuration (Go Edition)

The Go server switches between SQLite and PostgreSQL via the `Database:Provider` config key. The table schema is upgraded idempotently at server startup; no manual SQL is required.

## 1. SQLite (default, zero dependencies)

`appsettings.json` defaults to:

```json
{
  "Database": { "Provider": "sqlite", "Path": "data/durlinks.db" },
  "Web": { "Mode": "go", "AdminMode": "go" }
}
```

- The database file is resolved relative to the program's working directory; the directory and tables are created automatically on first startup.
- Suitable for personal / home / single-machine use — backing up is just copying `durlinks.db`.

## 2. PostgreSQL (server / multi-user)

Config file form:

```json
{
  "Database": { "Provider": "postgres" },
  "ConnectionStrings": {
    "Postgres": "Host=127.0.0.1;Port=5432;Database=durlinks;Username=durlinks;Password=CHANGE_ME"
  },
  "Kestrel": { "Host": "0.0.0.0" }
}
```

For Docker / config-less scenarios use environment variables (Go supports both `DURLINKS_*` and `Section__Key` forms):

```bash
DURLINKS_DB_PROVIDER=postgres
DURLINKS_POSTGRES="Host=db;Port=5432;Database=durlinks;Username=durlinks;Password=xxx"
DURLINKS_HOST=0.0.0.0
```

Initialize PostgreSQL:

```sql
CREATE USER durlinks WITH PASSWORD 'CHANGE_ME';
CREATE DATABASE durlinks OWNER durlinks;
```

On first startup the program creates the tables and writes the `admin` account automatically: the initial password is randomly generated, printed in the startup log, and written to `data/admin-initial-password.txt` (it can be preset via `DURLINKS_ADMIN_PASSWORD`).

## 3. Notes

- After switching providers the data lives in **two independent stores**; there is no automatic migration. To move SQLite → PostgreSQL, use the admin console's "export data package / export Excel" and re-import.
- Be sure to change the default admin's initial password right after the first login.
- Set `Jwt:Secret` to a random long string at deploy time (`openssl rand -base64 48`), otherwise tokens can be forged.
- The Go server renders both the public site and the admin console directly; the `StaticFiles` static site directories are not needed — they are only used by the `Web.Mode=static` fallback mode.
