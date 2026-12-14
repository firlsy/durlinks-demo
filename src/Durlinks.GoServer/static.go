package main

import (
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var contentTypes = map[string]string{
	".html":        "text/html; charset=utf-8",
	".htm":         "text/html; charset=utf-8",
	".js":          "application/javascript",
	".mjs":         "application/javascript",
	".css":         "text/css",
	".wasm":        "application/wasm",
	".json":        "application/json",
	".webmanifest": "application/manifest+json",
	".dat":         "application/octet-stream",
	".png":         "image/png",
	".jpg":         "image/jpeg",
	".jpeg":        "image/jpeg",
	".gif":         "image/gif",
	".svg":         "image/svg+xml",
	".ico":         "image/x-icon",
	".woff":        "font/woff",
	".woff2":       "font/woff2",
	".ttf":         "font/ttf",
	".map":         "application/json",
	".txt":         "text/plain; charset=utf-8",
}

func contentTypeFor(name string) string {
	if ct, ok := contentTypes[strings.ToLower(filepath.Ext(name))]; ok {
		return ct
	}
	return "application/octet-stream"
}

// serveEmbedded serves one file out of an embedded tree. The admin console and the public
// site differ only in their mount prefix and embed root, so both go through here — a
// hardening fix (traversal, cache headers) then cannot land on just one of them.
func serveEmbedded(w http.ResponseWriter, r *http.Request, fsys fs.FS, root, prefix string) {
	rel := strings.TrimPrefix(r.URL.Path, prefix)
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" || strings.Contains(rel, "..") {
		http.NotFound(w, r)
		return
	}
	serveEmbeddedFile(w, r, fsys, root, rel)
}

// serveEmbeddedFile serves one named file out of an embedded tree; the root
// /favicon.ico and /apple-touch-icon.png routes (conventional locations that
// clients fetch without parsing HTML) go through here with a fixed name.
func serveEmbeddedFile(w http.ResponseWriter, r *http.Request, fsys fs.FS, root, name string) {
	data, err := fs.ReadFile(fsys, root+"/"+name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentTypeFor(name))
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

// serveStatic replicates the static hosting from the original Program.cs: per-port site
// selection, console prefix, pre-compression, caching policy, SPA fallback.
func (a *App) serveStatic(w http.ResponseWriter, r *http.Request, root string, isPublic bool) bool {
	path := r.URL.Path
	if path == "" {
		path = "/"
	}

	// Admin root and login page: serve the plain static login page directly
	if !isPublic && (path == "/" || path == "/login.html") {
		login := filepath.Join(root, "login.html")
		if fileExists(login) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			serveFileMaybeCompressed(w, r, login)
			return true
		}
	}

	rel := strings.TrimPrefix(path, "/")
	if !isPublic {
		if strings.HasPrefix(strings.ToLower(rel), "console/") {
			rel = rel[len("console/"):]
		} else if strings.EqualFold(rel, "console") {
			rel = ""
		}
	}
	if rel != "" && !strings.HasSuffix(rel, "/") {
		candidate := filepath.Join(root, filepath.FromSlash(rel))
		// Anti path traversal: compare via Rel so the prefix "/a/b" cannot falsely match "/a/bxxx"
		if absRoot, err1 := filepath.Abs(root); err1 == nil {
			if absCand, err2 := filepath.Abs(candidate); err2 == nil {
				relPath, err3 := filepath.Rel(absRoot, absCand)
				if err3 != nil || filepath.IsAbs(relPath) || relPath == ".." ||
					strings.HasPrefix(relPath, ".."+string(filepath.Separator)) {
					return false
				}
			}
		}
		// Anti symlink escape: resolve the real path and confirm it is still inside root
		if absRoot, err1 := filepath.Abs(root); err1 == nil {
			if realRoot, err := filepath.EvalSymlinks(absRoot); err == nil {
				if realCand, err := filepath.EvalSymlinks(candidate); err == nil {
					relPath, err := filepath.Rel(realRoot, realCand)
					if err != nil || filepath.IsAbs(relPath) || relPath == ".." ||
						strings.HasPrefix(relPath, ".."+string(filepath.Separator)) {
						return false
					}
				} else if !os.IsNotExist(err) {
					// A broken symlink or unreachable target is always rejected
					return false
				}
			}
		}
		if fileExists(candidate) {
			w.Header().Set("Content-Type", contentTypeFor(candidate))
			w.Header().Set("Vary", "Accept-Encoding")
			if strings.HasPrefix(strings.ToLower(rel), "_framework/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else if strings.EqualFold(filepath.Ext(candidate), ".html") || strings.EqualFold(filepath.Ext(candidate), ".css") {
				w.Header().Set("Cache-Control", "no-cache")
			} else {
				w.Header().Set("Cache-Control", "public, max-age=86400")
			}
			serveFileMaybeCompressed(w, r, candidate)
			return true
		}
	}

	index := filepath.Join(root, "index.html")
	if fileExists(index) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		serveFileMaybeCompressed(w, r, index)
		return true
	}
	return false
}

func serveFileMaybeCompressed(w http.ResponseWriter, r *http.Request, name string) {
	accept := r.Header.Get("Accept-Encoding")
	target := name
	if strings.Contains(accept, "br") && fileExists(name+".br") {
		target = name + ".br"
		w.Header().Set("Content-Encoding", "br")
	} else if strings.Contains(accept, "gzip") && fileExists(name+".gz") {
		target = name + ".gz"
		w.Header().Set("Content-Encoding", "gzip")
	}
	if target != name {
		w.Header().Set("Vary", "Accept-Encoding")
		f, err := os.Open(target)
		if err != nil {
			http.Error(w, "file error", http.StatusInternalServerError)
			return
		}
		defer f.Close()
		if st, err := f.Stat(); err == nil {
			w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
		}
		_, _ = io.Copy(w, f)
		return
	}
	f, err := os.Open(name)
	if err != nil {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.Error(w, "file error", http.StatusInternalServerError)
		return
	}
	http.ServeContent(w, r, name, st.ModTime(), f)
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}
