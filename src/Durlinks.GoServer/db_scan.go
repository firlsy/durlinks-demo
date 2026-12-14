package main

// Value scanning helpers (id7 stage 1): pure functions that read database
// values back into Go types across the SQLite / PostgreSQL dialects.
// Moved verbatim from db.go; same package, no signature changes.
// NOTE: isoTime returns the current time for a zero value (not an empty
// string) — that behaviour is intentional, do not "fix" it here.

import (
	"database/sql"
	"strings"
	"time"
)

// ---------- Value scanning helpers ----------

func scanBool(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case int64:
		return t != 0
	case int:
		return t != 0
	case []byte:
		s := strings.ToLower(string(t))
		return s == "1" || s == "true" || s == "t"
	case string:
		s := strings.ToLower(t)
		return s == "1" || s == "true" || s == "t"
	}
	return false
}

var timeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02T15:04:05.9999999",
	"2006-01-02 15:04:05.9999999",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05",
	// Bound as a time.Time instead of a string, the SQLite driver falls back to Go's default
	// "2006-01-02 15:04:05 -0700 MST" form (and an RFC3339-ish variant with a numeric
	// offset); neither is matched by the layouts above.
	"2006-01-02 15:04:05.999999999 -0700 MST",
	"2006-01-02 15:04:05 -0700 MST",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02",
}

// scanTime parses timestamps written by EF (SQLite TEXT / PG timestamptz).
func scanTime(v any) time.Time {
	switch t := v.(type) {
	case time.Time:
		return t.UTC()
	case []byte:
		return parseTimeString(string(t))
	case string:
		return parseTimeString(t)
	case int64:
		return time.Unix(t, 0).UTC()
	}
	return time.Time{}
}

func parseTimeString(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if strings.HasSuffix(s, "Z") {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC()
		}
	}
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// isoTime emits ISO8601 (UTC, millisecond precision) that the frontend can parse with new Date().
func isoTime(t time.Time) string {
	if t.IsZero() {
		return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

func nullableString(v sql.NullString) *string {
	if v.Valid {
		s := v.String
		return &s
	}
	return nil
}

func nullableInt(v sql.NullInt64) *int {
	if v.Valid {
		n := int(v.Int64)
		return &n
	}
	return nil
}
