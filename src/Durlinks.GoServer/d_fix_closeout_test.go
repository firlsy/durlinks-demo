package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// D close-out regressions: locked library re-checks on apply-default and
// public submit, unified foldKey, linear tag dedup/nesting.

// foldKey is the single EqualFold canonicalization (the import path's
// foldCanonicalKey was folded into it): keys must agree exactly when
// strings.EqualFold does, including the cases ToLower gets wrong, and
// distinct invalid UTF-8 must never collide.
func TestFoldKeyEqualFoldIdentity(t *testing.T) {
	equal := [][2]string{
		{"Web", "web"},
		{"ſ", "s"}, // long s folds with s
		{"K", "k"}, // Kelvin sign folds with k
		{"Σ", "ς"}, // final sigma folds with sigma
		{"", ""},
	}
	for _, tc := range equal {
		if foldKey(tc[0]) != foldKey(tc[1]) {
			t.Errorf("foldKey(%q) != foldKey(%q), want equal keys", tc[0], tc[1])
		}
		if !strings.EqualFold(tc[0], tc[1]) {
			t.Fatalf("test premise broken: EqualFold(%q, %q) is false", tc[0], tc[1])
		}
	}
	distinct := [][2]string{
		{"İ", "i"},         // U+0130: ToLower merges, EqualFold does not
		{"\xff", "\xfe"},   // distinct invalid bytes stay distinct
		{"\xffa", "\xfea"}, //
		{"a\xffb", "a\xfeb"},
		{"Web", "Web "}, // foldKey does not trim; callers trim first
	}
	for _, tc := range distinct {
		if foldKey(tc[0]) == foldKey(tc[1]) {
			t.Errorf("foldKey(%q) == foldKey(%q), want distinct keys", tc[0], tc[1])
		}
	}
	// foldSet (import path) keys on the same implementation.
	s := newFoldSet(2)
	if !s.add("Web") || s.add("web") || !s.has("WEB") || s.has("İ") {
		t.Errorf("foldSet identity broken")
	}
}

// normalizeTags nesting via the prefix set must match the old pairwise
// semantics, including multi-level nesting and fold variants.
func TestNormalizeTagsLinearNesting(t *testing.T) {
	got := normalizeTags([]string{"AlmaLinux", "AlmaLinux Server", "AlmaLinux Server Pro", "Debian", "debian", "Debian Server"}, 0)
	want := []string{"AlmaLinux Server Pro", "Debian Server"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("normalizeTags nesting = %v, want %v", got, want)
	}
	// A tag that is only a non-space-boundary prefix survives.
	got = normalizeTags([]string{"Go", "Golang"}, 0)
	if fmt.Sprint(got) != "[Go Golang]" {
		t.Errorf("non-boundary prefix = %v, want [Go Golang]", got)
	}
	// Large input stays correct (and linear): 5000 distinct + duplicates.
	raw := make([]string, 0, 10000)
	for i := 0; i < 5000; i++ {
		raw = append(raw, fmt.Sprintf("Tag%d", i), fmt.Sprintf("tag%d", i))
	}
	if got := normalizeTags(raw, 0); len(got) != 5000 {
		t.Errorf("large normalizeTags len = %d, want 5000", len(got))
	}
}

// replaceTags dedups by fold identity in linear time, reusing the
// dictionary spelling for case variants.
func TestReplaceTagsFoldDedup(t *testing.T) {
	a := newTestApp(t)
	libID := shInsertLib(t, a, "标签库", 90, false)
	linkID := shInsertLink(t, a, "tagdedup", &libID, SubmissionApproved)
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := a.replaceTags(tx, linkID, []string{"Web", "web", " WEB ", "ſerver", "server", "工具"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT t."Name" FROM "LinkTags" lt JOIN "Tags" t ON t."Id" = lt."TagId" WHERE lt."LinkId" = ? ORDER BY t."Name"`), linkID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	if len(names) != 3 {
		t.Errorf("replaceTags stored %v, want 3 fold-distinct tags", names)
	}
}

// apply-default-library must refuse a site-hidden target (400) and move
// nothing; the locked in-transaction re-check shares this outcome with
// the pre-check, and the chunked exclude path still retargets in one tx.
func TestApplyDefaultLibraryHiddenTarget(t *testing.T) {
	a := newTestApp(t)
	lib1 := shInsertLib(t, a, "来源库", 91, false)
	hidden := shInsertLib(t, a, "隐藏目标库", 92, true)
	visible := shInsertLib(t, a, "可见目标库", 93, false)
	task := insertTestTask(t, a, lib1, taskReady, "https://example.com/x", `[]`, "识别完成")
	keep := insertTestTask(t, a, lib1, taskReady, "https://example.com/y", `[]`, "识别完成")

	req := httptestNewJSON(t, http.MethodPost, "/api/admin/import/tasks/apply-default-library",
		`{"libraryId":`+itoa(hidden)+`}`)
	if rec := httptestRecord(a.handleApplyTaskDefaultLibrary, req); rec.Code != http.StatusBadRequest {
		t.Fatalf("hidden target status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if got, err := a.loadTask(task); err != nil || got.LibraryID != lib1 {
		t.Fatalf("task moved despite hidden target: %+v err=%v", got, err)
	}

	req = httptestNewJSON(t, http.MethodPost, "/api/admin/import/tasks/apply-default-library",
		`{"libraryId":`+itoa(visible)+`,"excludeIds":[`+itoa(keep)+`]}`)
	rec := httptestRecord(a.handleApplyTaskDefaultLibrary, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("visible target status = %d: %s", rec.Code, rec.Body.String())
	}
	if got, _ := a.loadTask(task); got.LibraryID != visible {
		t.Errorf("task libraryId = %d, want %d", got.LibraryID, visible)
	}
	if got, _ := a.loadTask(keep); got.LibraryID != lib1 {
		t.Errorf("excluded task libraryId = %d, want %d", got.LibraryID, lib1)
	}
}

// Public submission into a site-hidden (or off-web) library is 400 and
// writes no link/submission rows.
func TestSubmitHiddenLibraryRejected(t *testing.T) {
	a := newTestApp(t)
	hidden := shInsertLib(t, a, "投稿隐藏库", 94, true)
	body := `{"libraryId":` + itoa(hidden) + `,"items":[{"title":"x","url":"https://example.com/sub-hidden"}]}`
	req := httptest.NewRequest("POST", "/api/submit", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.handleSubmitLink(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("hidden-library submit status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	var n int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "LibraryId" = ?`), hidden).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("hidden library received %d submission rows, want 0", n)
	}
}
