package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Site info defaults, persistence, validation and the super-admin gate.
func TestSiteInfoSaveLoadAndGate(t *testing.T) {
	a := setupAuditApp(t)
	if got := a.loadSiteInfo(); got != (siteInfo{}) {
		t.Fatalf("默认站点信息应为空（内置品牌），得到 %+v", got)
	}
	if d := a.loadSiteInfo().withDefaults(); d.Name != defaultSiteName || d.Subtitle != defaultSiteSubtitle {
		t.Fatalf("默认填充=%+v", d)
	}
	put := superAdminOnly(a.handleSaveSiteInfo)
	rec := httptest.NewRecorder()
	put(rec, auditClaimsReq("PUT", "/api/admin/site-info",
		`{"name":"我的链接站","shortName":"ML","subtitle":"精选导航","contact":"微信 wx_1","icp":"京ICP备123号","copyright":"© 2026 测试"}`,
		"boss", "SuperAdmin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("保存站点信息状态码=%d body=%s", rec.Code, rec.Body.String())
	}
	got := a.loadSiteInfo()
	if got.Name != "我的链接站" || got.Icp != "京ICP备123号" || got.Contact != "微信 wx_1" {
		t.Fatalf("保存后站点信息=%+v", got)
	}
	// Themes sharing the SiteSettings row must not be clobbered.
	if err := a.saveThemes(siteThemes{AdminTheme: themeDark, PublicTheme: themeMint}); err != nil {
		t.Fatal(err)
	}
	if got := a.loadSiteInfo(); got.Name != "我的链接站" {
		t.Fatalf("保存主题不应清站点信息，得到 %+v", got)
	}
	// Newline / overlong rejected, previous value kept.
	for _, body := range []string{
		`{"name":"坏\n名字"}`,
		`{"name":"` + strings.Repeat("长", 61) + `"}`,
	} {
		rec = httptest.NewRecorder()
		put(rec, auditClaimsReq("PUT", "/api/admin/site-info", body, "boss", "SuperAdmin"))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("非法站点信息状态码=%d，期望 400 body=%s", rec.Code, rec.Body.String())
		}
	}
	if got := a.loadSiteInfo(); got.Name != "我的链接站" {
		t.Fatalf("非法保存不应改站点信息，得到 %+v", got)
	}
	// Ordinary admin: write 403, read allowed.
	rec = httptest.NewRecorder()
	put(rec, auditClaimsReq("PUT", "/api/admin/site-info", `{"name":"篡改"}`, "alice", "Admin"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("普通管理员改站点信息状态码=%d，期望 403", rec.Code)
	}
	rec = httptest.NewRecorder()
	a.handleGetSiteInfo(rec, auditClaimsReq("GET", "/api/admin/site-info", "", "alice", "Admin"))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "我的链接站") {
		t.Fatalf("普通管理员读站点信息=%d %s", rec.Code, rec.Body.String())
	}
}

// Configured site info renders on the public front (header/title/
// footer) and the admin console (sidebar/title); empty keeps defaults.
func TestSiteInfoRendersFrontAndAdmin(t *testing.T) {
	a := setupAuditApp(t)
	if err := a.saveSiteInfo(siteInfo{
		Name: "我的链接站", Subtitle: "精选导航", Contact: "微信 wx_1",
		Icp: "京ICP备123号", Copyright: "© 2026 测试",
	}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	a.handleWebIndex(rec, httptest.NewRequest("GET", "/", nil))
	html := rec.Body.String()
	for _, want := range []string{
		"<title>我的链接站 精选导航 · 搜索</title>",
		`class="brand-name">我的链接站<span>精选导航</span>`,
		"京ICP备123号", "© 2026 测试", "联系方式：微信 wx_1",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("前台缺少 %q", want)
		}
	}
	var buf bytes.Buffer
	data := adminData{View: "account", Title: "系统设置", SettingsTab: "site",
		Site: a.loadSiteInfo().withDefaults(), IsSuperAdmin: true}
	if err := adminTemplate.Execute(&buf, data); err != nil {
		t.Fatal(err)
	}
	html = buf.String()
	for _, want := range []string{
		"<title>我的链接站 · 管理控制台</title>",
		`class="side-name">我的链接站</div>`,
		"站点信息", "外观主题", "通知", "数据与备份", "个人设置",
		"恢复默认", "保存设置", `id="siteName"`, `id="notifyPanel"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("系统设置页缺少 %q", want)
		}
	}
	// 个人设置 is a tab inside 系统设置 now (no sidebar entry, no own view):
	// the super-admin account page carries it alongside the site-wide tabs.
	for _, want := range []string{`data-stab-btn="profile"`, `data-stab-pane="profile"`,
		"账号信息", "我的主题", "修改密码", "两步验证（MFA）", `id="myThemeSel"`} {
		if !strings.Contains(html, want) {
			t.Fatalf("系统设置个人标签缺少 %q", want)
		}
	}
	if strings.Contains(html, `view=profile`) {
		t.Fatal("不应再有 view=profile 入口")
	}
	// Ordinary admin on system settings: only the 个人设置 tab renders.
	buf.Reset()
	data = adminData{View: "account", Title: "系统设置", SettingsTab: "profile",
		User: "op", Role: "Admin",
		Site: a.loadSiteInfo().withDefaults(), IsSuperAdmin: false}
	if err := adminTemplate.Execute(&buf, data); err != nil {
		t.Fatal(err)
	}
	html = buf.String()
	for _, want := range []string{`data-stab-btn="profile"`, "账号信息", `id="myThemeSel"`} {
		if !strings.Contains(html, want) {
			t.Fatalf("普通管理员个人标签缺少 %q", want)
		}
	}
	for _, banned := range []string{`data-stab-btn="site"`, `data-stab-btn="notify"`,
		`id="siteName"`, `id="notifyPanel"`, `id="exportPwd"`} {
		if strings.Contains(html, banned) {
			t.Fatalf("普通管理员不应渲染全站标签 %q", banned)
		}
	}
}

// Static login/MFA brand stamping escapes the configured name.
func TestStampSiteName(t *testing.T) {
	page := []byte(`<title>DurLinks-demo · 管理登录</title><div class="brand-name">DurLinks-demo</div><div>DurLinks-demo · Go 版</div>`)
	out := string(stampSiteName(page, `A<B>&"C"`))
	if strings.Contains(out, "DurLinks-demo") {
		t.Fatalf("品牌名未全部替换: %s", out)
	}
	if !strings.Contains(out, "A&lt;B&gt;&amp;&#34;C&#34;") {
		t.Fatalf("站点名未转义: %s", out)
	}
	if got := stampSiteName(page, ""); string(got) != string(page) {
		t.Fatal("空名称应原样返回")
	}
}
