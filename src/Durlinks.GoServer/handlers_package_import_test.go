package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Import-backup-package tests: the mirror of the export package.
// The package zip is built in memory with buildLinksXLSX, the same builder
// the export uses, so the tests exercise the real export format.

func makePackageZip(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	list := make([]struct {
		name string
		data []byte
	}, 0, len(entries))
	for name, data := range entries {
		list = append(list, struct {
			name string
			data []byte
		}{name, data})
	}
	return makePackageZipList(t, list)
}

// makePackageZipList is makePackageZip with an ordered list, so a test can
// build a zip with two entries of the same name (a map cannot).
func makePackageZipList(t *testing.T, entries []struct {
	name string
	data []byte
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		f, err := zw.Create(e.name)
		if err != nil {
			t.Fatalf("创建 zip 条目 %s 失败: %v", e.name, err)
		}
		if _, err := f.Write(e.data); err != nil {
			t.Fatalf("写入 zip 条目 %s 失败: %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("关闭 zip 失败: %v", err)
	}
	return buf.Bytes()
}

func packageLinksXLSX(t *testing.T, a *App) []byte {
	t.Helper()
	items := []LinkDto{
		{SortOrder: 1, LinkType: "普通网址", GroupName: "开发工具", Title: "工具 Alpha", URL: "https://example.com/alpha",
			Platform: strPtr("Web"), Remark: strPtr("备注甲"), Summary: strPtr("AI 摘要甲"), CreatedAt: "2026-12-01T10:00:00.000Z"},
		{SortOrder: 2, LinkType: "网盘", GroupName: "资源下载", Title: "网盘 Gamma", URL: "https://pan.example.com/gamma",
			ExtractCode: strPtr("abcd"), ExpireAt: strPtr("2027-01-01"), Platform: strPtr("百度网盘"), CreatedAt: "2026-12-03T12:00:00.000Z"},
		{SortOrder: 3, LinkType: "普通网址", GroupName: "开发工具", Title: "带附属 Theta", URL: "https://example.com/theta",
			SubLinks: []SubLinkDto{{URL: "https://example.com/theta-mirror"}}, Tags: []string{"效率", "开源"}, CreatedAt: "2026-12-08T17:00:00.000Z"},
	}
	blob, err := a.buildLinksXLSX(items)
	if err != nil {
		t.Fatalf("生成 links.xlsx 失败: %v", err)
	}
	return blob
}

func packageLibrariesJSON(t *testing.T, libs []LibraryDto) []byte {
	t.Helper()
	blob, err := json.Marshal(libs)
	if err != nil {
		t.Fatalf("生成 libraries.json 失败: %v", err)
	}
	return blob
}

// newImportPackageRequest builds a multipart POST for handleImportPackage.
// username/role set the JWT claims; password is the form password field.
func newImportPackageRequest(t *testing.T, zipBytes []byte, username, role, password string, libraryID string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "durlinks-demo-export.zip")
	if err != nil {
		t.Fatalf("创建 file 字段失败: %v", err)
	}
	if _, err := fw.Write(zipBytes); err != nil {
		t.Fatalf("写入 file 字段失败: %v", err)
	}
	if err := mw.WriteField("password", password); err != nil {
		t.Fatalf("写入 password 字段失败: %v", err)
	}
	if libraryID != "" {
		if err := mw.WriteField("libraryId", libraryID); err != nil {
			t.Fatalf("写入 libraryId 字段失败: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("关闭 multipart 失败: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/admin/import/package", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req = req.WithContext(context.WithValue(req.Context(), claimsKey, &JWTClaims{UniqueName: username, Role: role}))
	return req
}

type importPackageResult struct {
	Imported         int    `json:"imported"`
	Skipped          int    `json:"skipped"`
	Failed           int    `json:"failed"`
	LibrariesCreated int    `json:"librariesCreated"`
	Message          string `json:"message"`
}

func callImportPackage(t *testing.T, a *App, req *http.Request) (int, importPackageResult, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	a.handleImportPackage(rec, req)
	var res importPackageResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	var errMsg struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &errMsg)
	return rec.Code, res, errMsg.Message
}

func countLinks(t *testing.T, a *App) int {
	t.Helper()
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Links" WHERE "IsDeleted" = ` + a.db.False()).Scan(&n); err != nil {
		t.Fatalf("查链接数失败: %v", err)
	}
	return n
}

func libraryExists(t *testing.T, a *App, name string) bool {
	t.Helper()
	var n int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "PublishLibraries" WHERE "IsDeleted" = `+a.db.False()+` AND "Name" = ?`), name).Scan(&n); err != nil {
		t.Fatalf("查发布库 %s 失败: %v", name, err)
	}
	return n > 0
}

// Happy path: 3 links restored, 1 missing library recreated, tags /
// sub-links / extract code / original CreatedAt preserved, source = manual.
func TestImportPackageHappyPath(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "super2", RoleSuperAdmin)
	defLib, err := a.db.resolveLibraryID(nil)
	if err != nil || defLib == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}

	zipBytes := makePackageZip(t, map[string][]byte{
		"links.xlsx":     packageLinksXLSX(t, a),
		"libraries.json": packageLibrariesJSON(t, []LibraryDto{{Name: "默认发布库"}, {Name: "AI 工具", Description: strPtr("AI 导航"), VisibleOnWeb: true, VisibleOnClient: true, SortOrder: 1}}),
		"stats.json":     []byte(`{"total":3}`),
		"README.txt":     []byte("DurLinks-demo 数据导出包"),
	})
	req := newImportPackageRequest(t, zipBytes, "super2", "SuperAdmin", "long-enough-123", "")
	code, res, _ := callImportPackage(t, a, req)
	if code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d：%s", code, res.Message)
	}
	if res.Imported != 3 || res.Skipped != 0 || res.Failed != 0 || res.LibrariesCreated != 1 {
		t.Fatalf("导入结果错误：%+v", res)
	}
	if n := countLinks(t, a); n != 3 {
		t.Fatalf("库中应有 3 条链接，实际 %d", n)
	}
	if !libraryExists(t, a, "AI 工具") {
		t.Fatal("应新建发布库 AI 工具")
	}
	// Netdisk row keeps its extract code; tagged row keeps tags + sub-link.
	var code2 string
	if err := a.db.sql.QueryRow(`SELECT "ExtractCode" FROM "Links" WHERE "Url" = 'https://pan.example.com/gamma'`).Scan(&code2); err != nil || code2 != "abcd" {
		t.Fatalf("网盘提取码应保留 abcd，实际 %q（err %v）", code2, err)
	}
	var tagN, subN int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "LinkTags" WHERE "LinkId" = (SELECT "Id" FROM "Links" WHERE "Url" = 'https://example.com/theta')`).Scan(&tagN); err != nil || tagN != 2 {
		t.Fatalf("Theta 应有 2 个标签，实际 %d（err %v）", tagN, err)
	}
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "LinkSubLinks" WHERE "LinkId" = (SELECT "Id" FROM "Links" WHERE "Url" = 'https://example.com/theta')`).Scan(&subN); err != nil || subN != 1 {
		t.Fatalf("Theta 应有 1 条附属链接，实际 %d（err %v）", subN, err)
	}
	// Original CreatedAt round-trips through the 添加时间 column.
	var created string
	if err := a.db.sql.QueryRow(`SELECT "CreatedAt" FROM "Links" WHERE "Url" = 'https://example.com/alpha'`).Scan(&created); err != nil || !strings.HasPrefix(created, "2026-12-01T10:00:00") {
		t.Fatalf("Alpha 添加时间应保留 2026-12-01T10:00:00，实际 %q（err %v）", created, err)
	}
	// Restored links are ImportManual: the export does not carry the source.
	var src int
	if err := a.db.sql.QueryRow(`SELECT "ImportSource" FROM "Links" WHERE "Url" = 'https://example.com/alpha'`).Scan(&src); err != nil || src != int(ImportManual) {
		t.Fatalf("恢复链接来源应为 ImportManual(0)，实际 %d（err %v）", src, err)
	}
	// All restored links went to the chosen (default) library.
	var libID int
	if err := a.db.sql.QueryRow(`SELECT "LibraryId" FROM "Links" WHERE "Url" = 'https://example.com/alpha'`).Scan(&libID); err != nil || libID != *defLib {
		t.Fatalf("恢复链接应在默认库 %d，实际 %d（err %v）", *defLib, libID, err)
	}
}

// Re-importing the same package imports nothing and skips everything.
func TestImportPackageReimportSkips(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "super2", RoleSuperAdmin)
	zipBytes := makePackageZip(t, map[string][]byte{
		"links.xlsx":     packageLinksXLSX(t, a),
		"libraries.json": packageLibrariesJSON(t, []LibraryDto{{Name: "默认发布库"}}),
	})
	req := newImportPackageRequest(t, zipBytes, "super2", "SuperAdmin", "long-enough-123", "")
	if code, res, _ := callImportPackage(t, a, req); code != http.StatusOK || res.Imported != 3 {
		t.Fatalf("首次导入应成功导入 3 条，实际 code=%d %+v", code, res)
	}
	req2 := newImportPackageRequest(t, zipBytes, "super2", "SuperAdmin", "long-enough-123", "")
	code, res, _ := callImportPackage(t, a, req2)
	if code != http.StatusOK {
		t.Fatalf("二次导入状态码应为 200，实际 %d", code)
	}
	if res.Imported != 0 || res.Skipped != 3 || res.Failed != 0 || res.LibrariesCreated != 0 {
		t.Fatalf("二次导入应为 导入 0 / 跳过 3 / 新建库 0，实际 %+v", res)
	}
	if n := countLinks(t, a); n != 3 {
		t.Fatalf("二次导入后库中仍应只有 3 条链接，实际 %d", n)
	}
}

// A URL that already lives in ANOTHER library is skipped, not duplicated
// into the target library (global dedupe, not target-only).
// M4 (global logic 2026-12-10): backup restore dedup is per-library —
// a link that lives in ANOTHER library must be restored into the target
// library, not skipped. (This test used to assert the old global
// pre-filter: Alpha in "AI 工具" was skipped when restoring into the
// default library.)
func TestImportPackageRestoreIsPerLibrary(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "super2", RoleSuperAdmin)
	// Second library + a link with the same URL as the package's first row.
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","SortOrder","IsDeleted","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"AI 工具", nil, a.db.BoolValue(true), a.db.BoolValue(true), 1, a.db.BoolValue(false), a.db.now()); err != nil {
		t.Fatalf("建第二库失败: %v", err)
	}
	var lib2 int
	if err := a.db.sql.QueryRow(`SELECT "Id" FROM "PublishLibraries" WHERE "Name" = 'AI 工具'`).Scan(&lib2); err != nil {
		t.Fatalf("查第二库失败: %v", err)
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.insertLink(tx, &Link{SortOrder: 1, LinkType: "普通网址", GroupName: "开发工具", Title: "已在别库的 Alpha",
		URL: "https://example.com/alpha", ImportSource: ImportManual, LibraryID: &lib2, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("在别库插链接失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交失败: %v", err)
	}

	zipBytes := makePackageZip(t, map[string][]byte{
		"links.xlsx": packageLinksXLSX(t, a),
	})
	defLib, _ := a.db.resolveLibraryID(nil)
	req := newImportPackageRequest(t, zipBytes, "super2", "SuperAdmin", "long-enough-123", itoa(*defLib))
	code, res, _ := callImportPackage(t, a, req)
	if code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d：%s", code, res.Message)
	}
	// Alpha already lives in AI 工具 but the restore target is the default
	// library → all three rows are imported; Alpha now exists in both.
	if res.Imported != 3 || res.Skipped != 0 || res.Failed != 0 {
		t.Fatalf("应为 导入 3 / 跳过 0 / 失败 0，实际 %+v", res)
	}
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "Links" WHERE "Url" = 'https://example.com/alpha' AND "IsDeleted" = ` + a.db.False()).Scan(&n); err != nil || n != 2 {
		t.Fatalf("Alpha 全库应有 2 条（两个库各一），实际 %d（err %v）", n, err)
	}
	var inTarget int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" WHERE "Url" = 'https://example.com/alpha' AND "LibraryId" = ? AND "IsDeleted" = `+a.db.False()), *defLib).Scan(&inTarget); err != nil || inTarget != 1 {
		t.Fatalf("Alpha 在目标库应有 1 条，实际 %d（err %v）", inTarget, err)
	}
}

// Bad packages are all rejected with 400 and import nothing.
func TestImportPackageBadPackages(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "super2", RoleSuperAdmin)
	good := makePackageZip(t, map[string][]byte{
		"links.xlsx": packageLinksXLSX(t, a),
	})
	cases := map[string][]byte{
		"未知条目":  makePackageZip(t, map[string][]byte{"links.xlsx": packageLinksXLSX(t, a), "evil.txt": []byte("x")}),
		"路径穿越":  makePackageZip(t, map[string][]byte{"links.xlsx": packageLinksXLSX(t, a), "../evil.txt": []byte("x")}),
		"绝对路径":  makePackageZip(t, map[string][]byte{"links.xlsx": packageLinksXLSX(t, a), "/etc/passwd": []byte("x")}),
		"反斜杠路径": makePackageZip(t, map[string][]byte{"links.xlsx": packageLinksXLSX(t, a), `..\evil.txt`: []byte("x")}),
		"重复条目": makePackageZipList(t, []struct {
			name string
			data []byte
		}{
			{"links.xlsx", packageLinksXLSX(t, a)},
			{"links.xlsx", packageLinksXLSX(t, a)},
		}),
		"缺少 links.xlsx": makePackageZip(t, map[string][]byte{"libraries.json": []byte(`[]`)}),
		"损坏的 zip":       []byte("not a zip at all"),
		"libraries.json 损坏": makePackageZip(t, map[string][]byte{
			"links.xlsx": packageLinksXLSX(t, a), "libraries.json": []byte(`{bad json`),
		}),
		"库名为空": makePackageZip(t, map[string][]byte{
			"links.xlsx": packageLinksXLSX(t, a), "libraries.json": []byte(`[{"name":""}]`),
		}),
		"空包": good[:0],
	}
	for name, zb := range cases {
		req := newImportPackageRequest(t, zb, "super2", "SuperAdmin", "long-enough-123", "")
		code, _, msg := callImportPackage(t, a, req)
		if code != http.StatusBadRequest {
			t.Fatalf("[%s] 状态码应为 400，实际 %d", name, code)
		}
		if msg == "" {
			t.Fatalf("[%s] 400 应带错误信息", name)
		}
	}
	if n := countLinks(t, a); n != 0 {
		t.Fatalf("坏包全部拒绝后库中应为 0 条链接，实际 %d", n)
	}
	if libraryExists(t, a, "AI 工具") {
		t.Fatal("坏包不应新建任何发布库")
	}
}

// A library that only differs by case is not recreated.
func TestImportPackageLibraryCaseInsensitive(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "super2", RoleSuperAdmin)
	if _, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "PublishLibraries" ("Name","Description","VisibleOnWeb","VisibleOnClient","SortOrder","IsDeleted","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"ai 工具", nil, a.db.BoolValue(true), a.db.BoolValue(true), 1, a.db.BoolValue(false), a.db.now()); err != nil {
		t.Fatalf("建小写库失败: %v", err)
	}
	zipBytes := makePackageZip(t, map[string][]byte{
		"links.xlsx":     packageLinksXLSX(t, a),
		"libraries.json": packageLibrariesJSON(t, []LibraryDto{{Name: "AI 工具"}}),
	})
	req := newImportPackageRequest(t, zipBytes, "super2", "SuperAdmin", "long-enough-123", "")
	code, res, _ := callImportPackage(t, a, req)
	if code != http.StatusOK || res.LibrariesCreated != 0 {
		t.Fatalf("大小写重复库不应新建，实际 code=%d %+v", code, res)
	}
	var n int
	if err := a.db.sql.QueryRow(`SELECT COUNT(*) FROM "PublishLibraries" WHERE "IsDeleted" = ` + a.db.False() + ` AND LOWER("Name") = 'ai 工具'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("全库应只有 1 个 ai 工具库，实际 %d（err %v）", n, err)
	}
}

// Auth: only SuperAdmin, and only with the right password.
func TestImportPackageAuth(t *testing.T) {
	a := newTestApp(t)
	insertTestUser(t, a, "super2", RoleSuperAdmin)
	insertTestUser(t, a, "admin2", RoleAdmin)
	zipBytes := makePackageZip(t, map[string][]byte{
		"links.xlsx": packageLinksXLSX(t, a),
	})

	// Ordinary admin is refused by the superAdminOnly wrapper (403).
	req := newImportPackageRequest(t, zipBytes, "admin2", "Admin", "long-enough-123", "")
	rec := httptest.NewRecorder()
	superAdminOnly(a.handleImportPackage)(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("普通管理员应为 403，实际 %d", rec.Code)
	}

	// SuperAdmin with the wrong password (400, same as export).
	req = newImportPackageRequest(t, zipBytes, "super2", "SuperAdmin", "wrong-password", "")
	code, _, msg := callImportPackage(t, a, req)
	if code != http.StatusBadRequest || !strings.Contains(msg, "密码错误") {
		t.Fatalf("密码错误应为 400 + 密码错误，实际 %d %q", code, msg)
	}

	// Unknown target library (400).
	req = newImportPackageRequest(t, zipBytes, "super2", "SuperAdmin", "long-enough-123", "99999")
	code, _, msg = callImportPackage(t, a, req)
	if code != http.StatusBadRequest {
		t.Fatalf("不存在的发布库应为 400，实际 %d %q", code, msg)
	}
	if n := countLinks(t, a); n != 0 {
		t.Fatalf("鉴权失败后库中应为 0 条链接，实际 %d", n)
	}
}
