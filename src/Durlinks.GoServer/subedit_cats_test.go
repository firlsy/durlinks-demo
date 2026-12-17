package main

import (
	"net/http"
	"strings"
	"testing"
)

// The shared link edit dialog is rendered on every console view and its
// group/platform/tag/type pickers read the Cats datalists. The submissions
// view never loaded Cats, so 编辑投稿链接 showed 「暂无可选项」 for every
// picker (AI-prefilled chips rendered, but nothing existing could be
// picked). Cats now load once for all views; guard every view here.
func TestConsoleViewsCarryCategoryDatalists(t *testing.T) {
	a := newTestApp(t)
	for table, name := range map[string]string{
		"Groups": "AI工具", "Platforms": "Web", "Tags": "开源",
	} {
		if _, err := a.db.sql.Exec(`INSERT INTO "`+table+`" ("Name") VALUES (?)`, name); err != nil {
			t.Fatalf("seed %s: %v", table, err)
		}
	}
	// LinkTypes are seeded by Init (普通网址 etc.).
	for _, view := range []string{"submissions", "publish", "featured", "tasks", "categories", "dashboard", "account", "users", "llm"} {
		rec := consoleGet(t, a, "/console?view="+view)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET view=%s 状态码 = %d, want 200: %s", view, rec.Code, rec.Body.String())
		}
		html := rec.Body.String()
		for _, want := range []string{
			`id="cat-group-list"`, `<option value="AI工具">`,
			`id="cat-platform-list"`, `<option value="Web">`,
			`id="cat-tag-list"`, `<option value="开源">`,
			`id="cat-linktype-list"`, `<option value="普通网址">`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("view=%s 应含 %q（编辑弹窗分类选择器数据源）", view, want)
			}
		}
	}
}
