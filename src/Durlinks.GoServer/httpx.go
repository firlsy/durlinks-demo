package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

func nowTime() time.Time { return time.Now().UTC() }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if v == nil {
		return
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, APIError{Message: msg})
}

func writeOK(w http.ResponseWriter, v any) { writeJSON(w, http.StatusOK, v) }

// decodeJSON caps the request body size to guard against malicious oversized JSON.
func decodeJSON(r *http.Request, dst any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = 8 << 20
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > maxBytes {
		return errors.New("请求体过大")
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	return json.Unmarshal(body, dst)
}

func queryInt(r *http.Request, key string, def int) int {
	if v := r.URL.Query().Get(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func queryIntPtr(r *http.Request, key string) *int {
	if v := r.URL.Query().Get(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return &n
		}
	}
	return nil
}

// queryStrings supports both groups=a&groups=b and groups=a,b.
func queryStrings(r *http.Request, key string) []string {
	raw := r.URL.Query()[key]
	var out []string
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// queryLink builds the query string behind a filter link: the current base parameters,
// minus drop, with the given key/value pairs applied afterwards (empty or "0" removes the
// key). The console and the public site differ only in their path and default, so the
// merge rule lives here once. drop is applied before kv on purpose — pagination passes
// "page" explicitly and must win over the incoming value.
func queryLink(base map[string][]string, drop []string, kv ...any) url.Values {
	v := url.Values{}
	for k, vals := range base {
		for _, x := range vals {
			v.Add(k, x)
		}
	}
	for _, k := range drop {
		v.Del(k)
	}
	for i := 0; i+1 < len(kv); i += 2 {
		k := fmt.Sprint(kv[i])
		val := fmt.Sprint(kv[i+1])
		if val == "" || val == "0" {
			v.Del(k)
			continue
		}
		v.Set(k, val)
	}
	return v
}

func parseLinkQuery(r *http.Request) LinkQuery {
	q := LinkQuery{
		// ID fetches a single row by primary key for the edit dialog: without it, ?id=xx
		// would be ignored and the query would return the first row of the current list,
		// so the edit dialog would show the wrong record.
		ID:       queryInt(r, "id", 0),
		Q:        strings.TrimSpace(r.URL.Query().Get("q")),
		Group:    strings.TrimSpace(r.URL.Query().Get("group")),
		Tag:      strings.TrimSpace(r.URL.Query().Get("tag")),
		Platform: strings.TrimSpace(r.URL.Query().Get("platform")),
		LinkType: strings.TrimSpace(r.URL.Query().Get("linkType")),
		Channel:  strings.ToLower(strings.TrimSpace(r.URL.Query().Get("channel"))),
		Page:     queryInt(r, "page", 1),
		PageSize: queryInt(r, "pageSize", 20),
	}
	if v := r.URL.Query().Get("importSource"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			src := ImportSource(n)
			q.ImportSource = &src
		}
	}
	if v := r.URL.Query().Get("libraryId"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			q.LibraryID = &n
		}
	}
	q.Groups = queryStrings(r, "groups")
	q.Tags = queryStrings(r, "tags")
	q.Platforms = queryStrings(r, "platforms")
	for _, v := range queryStrings(r, "importSources") {
		if n, err := strconv.Atoi(v); err == nil {
			q.ImportSources = append(q.ImportSources, ImportSource(n))
		}
	}
	return q
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// pathID reads the {id} path parameter.
func pathID(r *http.Request, name string) (int, bool) {
	v := r.PathValue(name)
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// truncateUTF8 truncates by a byte limit without splitting multi-byte characters.
// A naive b[:max] could cut a CJK character or emoji in half, producing invalid UTF-8
// stored in the database.
func truncateUTF8(b []byte, max int) []byte {
	if max <= 0 || len(b) <= max {
		return b
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(b[cut]) {
		cut--
	}
	return b[:cut]
}

func strPtr(s string) *string { return &s }

func nz(s string, alt string) string {
	if strings.TrimSpace(s) == "" {
		return alt
	}
	return s
}

func nptr(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}
