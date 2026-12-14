package main

// PostgreSQL DSN normalization (id7 stage 1): pure function, moved verbatim
// from db.go; same package, no signature changes.

import (
	"net/url"
	"strings"
)

// normalizePostgresDSN accepts two connection string forms:
//   - the recommended URL form: postgres://user:pass@host:5432/db?sslmode=disable
//   - semicolon-separated keyword=value form: Host=x;Port=5432;Database=y;Username=u;Password=p
//
// pgx only understands URLs and "space-separated keyword=value". Feeding the semicolon
// form to pgx does not error — it silently falls back to host=localhost, database="".
// At deploy time this shows up as "cannot connect to localhost" and completely derails
// troubleshooting (deploy/docker-compose.prod.yml uses exactly that form).
func normalizePostgresDSN(dsn string) string {
	s := strings.TrimSpace(dsn)
	if s == "" || !strings.Contains(s, ";") {
		return s
	}
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "postgres://") || strings.HasPrefix(low, "postgresql://") {
		// URL form may contain semicolons (in the password); do not treat them as separators
		return s
	}

	kv := map[string]string{}
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return s // not a well-formed k=v; let pgx decide
		}
		kv[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	get := func(keys ...string) string {
		for _, k := range keys {
			if v := kv[k]; v != "" {
				return v
			}
		}
		return ""
	}
	host := get("host", "server", "hostaddr", "data source")
	if host == "" || strings.ContainsAny(host, "/,") {
		// Multi-host or unix-socket style values cannot be assembled into a URL; pass through
		return s
	}
	port := get("port")
	if port == "" {
		port = "5432"
	}
	db := get("database", "dbname", "initial catalog")
	user := get("username", "user", "user id", "uid")
	pwd := get("password", "pwd")

	u := &url.URL{Scheme: "postgres", Host: host + ":" + port, Path: "/" + db}
	if user != "" {
		u.User = url.UserPassword(user, pwd)
	}
	// Remaining keys (sslmode, connect_timeout, etc.) are carried over to the query string as-is
	extra := url.Values{}
	for k, v := range kv {
		switch k {
		case "host", "server", "hostaddr", "data source",
			"port", "database", "dbname", "initial catalog",
			"username", "user", "user id", "uid", "password", "pwd":
			continue
		}
		extra.Set(k, v)
	}
	u.RawQuery = extra.Encode()
	return u.String()
}
