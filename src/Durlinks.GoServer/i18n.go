package main

// Front-site i18n （全站语言）: the public pages render in 简体中文
// (zh-CN), English (en) or 繁體中文 (zh-TW). Resolution order for
// pages: the visitor's cookie choice > the super-admin site default
// (SiteSettings.DefaultLanguage, 系统设置 → 站点信息） > zh-CN.
// Public API error messages additionally honour Accept-Language when
// no cookie is set. The admin console stays Chinese (English admin
// is a later todo); link content itself (titles, summaries, group
// names) is data and never translated.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strings"
)

const (
	langZhCN = "zh-CN"
	langEn   = "en"
	langZhTW = "zh-TW"

	langCookieName = "durlinks_lang"
)

// normalizeLang maps loose input ("en-US", "zh_TW", "tw", ...) onto
// the three supported languages; "" when unrecognized.
func normalizeLang(s string) string {
	s = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), "_", "-"))
	switch {
	case s == "zh-cn" || s == "zh" || s == "cn" || strings.HasPrefix(s, "zh-hans"):
		return langZhCN
	case s == "zh-tw" || s == "zh-hk" || s == "zh-mo" || s == "tw" || strings.HasPrefix(s, "zh-hant"):
		return langZhTW
	case s == "en" || strings.HasPrefix(s, "en-"):
		return langEn
	}
	return ""
}

func validLang(s string) bool {
	return s == langZhCN || s == langEn || s == langZhTW
}

// loadDefaultLanguage reads the site-wide default; any failure or an
// unset/invalid value degrades to zh-CN (pre-migration databases and
// untouched installs render exactly as before).
func (a *App) loadDefaultLanguage() string {
	if a == nil || a.db == nil || a.db.sql == nil {
		return langZhCN
	}
	var v sql.NullString
	err := a.db.sql.QueryRow(`SELECT "DefaultLanguage" FROM "SiteSettings" WHERE "Id" = 1`).Scan(&v)
	if err != nil {
		return langZhCN
	}
	if lang := normalizeLang(v.String); lang != "" {
		return lang
	}
	return langZhCN
}

func (a *App) saveDefaultLanguage(lang string) error {
	res, err := a.db.sql.Exec(a.db.Rebind(
		`UPDATE "SiteSettings" SET "DefaultLanguage" = ?, "UpdatedAt" = ? WHERE "Id" = 1`),
		lang, a.db.now())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = a.db.sql.Exec(a.db.Rebind(
		`INSERT INTO "SiteSettings" ("Id","DefaultLanguage","UpdatedAt") VALUES (1, ?, ?)`),
		lang, a.db.now())
	return err
}

// pageLang resolves the language for a public HTML page: the
// visitor's cookie choice wins over the site default.
func (a *App) pageLang(r *http.Request) string {
	if c, err := r.Cookie(langCookieName); err == nil {
		if lang := normalizeLang(c.Value); lang != "" {
			return lang
		}
	}
	return a.loadDefaultLanguage()
}

// apiLang resolves the language for public API error messages:
// cookie > Accept-Language > site default.
func (a *App) apiLang(r *http.Request) string {
	if c, err := r.Cookie(langCookieName); err == nil {
		if lang := normalizeLang(c.Value); lang != "" {
			return lang
		}
	}
	for _, part := range strings.Split(r.Header.Get("Accept-Language"), ",") {
		tag := strings.TrimSpace(strings.SplitN(part, ";", 2)[0])
		if lang := normalizeLang(tag); lang != "" {
			return lang
		}
	}
	return a.loadDefaultLanguage()
}

// tr looks up key in lang, falling back to zh-CN, then to the key
// itself so a missing entry is visible instead of blank.
func tr(lang, key string) string {
	if m, ok := i18nMessages[key]; ok {
		switch lang {
		case langEn:
			if m.en != "" {
				return m.en
			}
		case langZhTW:
			if m.tw != "" {
				return m.tw
			}
		}
		return m.zh
	}
	return key
}

// trf is tr with fmt.Sprintf arguments.
func trf(lang, key string, args ...any) string {
	return fmt.Sprintf(tr(lang, key), args...)
}

// i18nJSON renders the full message table for one language as a JS
// object literal, injected into public pages so inline scripts use
// exactly the same wording as the server-rendered template.
func i18nJSON(lang string) template.JS {
	m := make(map[string]string, len(i18nMessages))
	for k := range i18nMessages {
		m[k] = tr(lang, k)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return template.JS("{}")
	}
	return template.JS(b)
}

// checkStatusLabelLang localizes a check status for public pages;
// the admin console keeps checkStatusLabel (Chinese).
func checkStatusLabelLang(lang, status string) string {
	key := map[string]string{
		"":               "statusUnchecked",
		checkOK:          "statusOK",
		checkBroken:      "statusBroken",
		checkBlocked:     "statusBlocked",
		checkWarn:        "statusWarn",
		checkUnreachable: "statusUnreachable",
		checkTimeout:     "statusTimeout",
		checkUnsupported: "statusUnsupported",
	}[status]
	if key == "" {
		return status
	}
	return tr(lang, key)
}

// localizeSiteSubtitle swaps the built-in default subtitle for the
// page language; a custom subtitle is admin content and stays.
func localizeSiteSubtitle(lang string, s siteInfo) siteInfo {
	if s.Subtitle == defaultSiteSubtitle {
		s.Subtitle = tr(lang, "subtitleDefault")
	}
	return s
}

type i18nMsg struct{ zh, en, tw string }

// i18nMessages is the front-site message table. zh is the source
// wording (identical to the pre-i18n templates); tw follows Taiwan
// usage （搜尋/連結/回饋/匯出） rather than a mechanical conversion.
var i18nMessages = map[string]i18nMsg{
	"subtitleDefault": {"链接仓库", "Link Repository", "連結倉庫"},
	"langSwitchAria":  {"切换语言", "Switch language", "切換語言"},

	// Home page chrome
	"titleSearch":        {"搜索", "Search", "搜尋"},
	"rssLatest":          {"最新收录", "Latest", "最新收錄"},
	"rssFeatured":        {"精选", "Featured", "精選"},
	"rssHot":             {"热门", "Hot", "熱門"},
	"rssHotWeek":         {"近7天热门", "Hot this week", "近7天熱門"},
	"tagline":            {"搜索、筛选 —— 所有链接一目了然", "Search and filter — every link at a glance", "搜尋、篩選 —— 所有連結一目了然"},
	"searchPlaceholder":  {"搜索名称、链接、摘要…（回车）", "Search names, links, summaries… (Enter)", "搜尋名稱、連結、摘要…（Enter）"},
	"searchAria":         {"搜索关键词", "Search keywords", "搜尋關鍵字"},
	"group":              {"分组", "Group", "分組"},
	"allGroups":          {"全部分组", "All groups", "全部分組"},
	"tag":                {"标签", "Tag", "標籤"},
	"allTags":            {"全部标签", "All tags", "全部標籤"},
	"platform":           {"平台", "Platform", "平台"},
	"allPlatforms":       {"全部平台", "All platforms", "全部平台"},
	"search":             {"搜索", "Search", "搜尋"},
	"clearFilters":       {"清空筛选", "Clear filters", "清空篩選"},
	"filterSearchPh":     {"搜索选项…", "Search options…", "搜尋選項…"},
	"filterNoMatch":      {"没有匹配的选项", "No matching options", "沒有符合的選項"},
	"submitBtn":          {"投稿", "Submit", "投稿"},
	"feedbackBtn":        {"问题反馈", "Feedback", "問題回饋"},
	"countLine":          {"共 <b>%d</b> 条结果 · 第 %d/%d 页", "<b>%d</b> results · page %d/%d", "共 <b>%d</b> 筆結果 · 第 %d/%d 頁"},
	"featured":           {"精选", "Featured", "精選"},
	"hot":                {"热门", "Hot", "熱門"},
	"hotWeek":            {"近7天热门", "Hot (7 days)", "近7天熱門"},
	"hotAll":             {"累计热门", "Hot (all time)", "累計熱門"},
	"keywordFmt":         {"关键词「%s」", "Keyword \"%s\"", "關鍵字「%s」"},
	"library":            {"发布库", "Libraries", "發布庫"},
	"allLinks":           {"全部链接", "All links", "全部連結"},
	"featuredCountTitle": {"精选链接 %d 条", "%d featured links", "精選連結 %d 筆"},
	"hotRangeAria":       {"热门榜单范围", "Hot list range", "熱門榜單範圍"},

	// Link cards
	"featuredBadgeTitle": {"精选链接", "Featured link", "精選連結"},
	"checkDeadTitle":     {"最近一次检测未通过，该链接可能已失效", "The last check failed; this link may be dead", "最近一次檢測未通過，該連結可能已失效"},
	"checkDead":          {"已失效", "Dead", "已失效"},
	"checkOk":            {"检测可用", "Available", "檢測可用"},
	"checkOkTitle":       {"最近一次检测可用", "Available at last check", "最近一次檢測可用"},
	"checkOtherTitle":    {"最近一次检测：%s", "Last check: %s", "最近一次檢測：%s"},
	"statusUnchecked":    {"未检测", "Unchecked", "未檢測"},
	"statusOK":           {"有效", "OK", "有效"},
	"statusBroken":       {"失效", "Broken", "失效"},
	"statusBlocked":      {"受限", "Restricted", "受限"},
	"statusWarn":         {"异常", "Warning", "異常"},
	"statusUnreachable":  {"无法访问", "Unreachable", "無法存取"},
	"statusTimeout":      {"超时", "Timeout", "逾時"},
	"statusUnsupported":  {"不支持", "Unsupported", "不支援"},
	"open":               {"打开", "Open", "開啟"},
	"extractCode":        {"提取码", "Code", "提取碼"},
	"copy":               {"复制", "Copy", "複製"},
	"copied":             {"已复制", "Copied", "已複製"},
	"copyName":           {"复制名称", "Copy name", "複製名稱"},
	"copyLink":           {"复制链接", "Copy link", "複製連結"},
	"copyFail":           {"复制失败", "Copy failed", "複製失敗"},
	"expandTitle":        {"展开", "Expand", "展開"},
	"collapseTitle":      {"收起", "Collapse", "收起"},
	"validUntil":         {"有效期至", "Valid until", "有效期至"},
	"subLinks":           {"附属链接：", "Attached links: ", "附屬連結："},
	"boxAdd":             {"＋ 收纳", "＋ Collect", "＋ 收納"},
	"boxAddTitle":        {"加入收纳箱，可导出或分享给好友", "Add to the collection box to export or share", "加入收納箱，可匯出或分享給好友"},
	"emptyFeatured":      {"还没有精选链接，管理员可以在管理端给链接加星。", "No featured links yet. An admin can star links in the console.", "還沒有精選連結，管理員可以在管理端為連結加星。"},
	"emptyHotWeek":       {"近 7 天还没有链接被点击过，近7天热门榜会按近 7 天点击量自动生成。", "No links were clicked in the last 7 days yet; this list is generated from recent clicks.", "近 7 天還沒有連結被點擊過，近7天熱門榜會依近 7 天點擊量自動產生。"},
	"emptyHot":           {"还没有链接被点击过，热门榜会按点击量自动生成。", "No links have been clicked yet; the hot list is generated from click counts.", "還沒有連結被點擊過，熱門榜會依點擊量自動產生。"},
	"emptyNone":          {"没有匹配的链接，换个关键词试试。", "No matching links. Try another keyword.", "沒有符合的連結，換個關鍵字試試。"},
	"prevPage":           {"上一页", "Previous", "上一頁"},
	"nextPage":           {"下一页", "Next", "下一頁"},
	"perPage":            {"每页", "Per page", "每頁"},
	"perPageAria":        {"每页显示条数", "Items per page", "每頁顯示筆數"},
	"itemsFmt":           {"%d 条", "%d", "%d 筆"},
	"contactLabel":       {"联系方式：", "Contact: ", "聯絡方式："},

	// Collection box
	"boxFab":             {"收纳箱", "Box", "收納箱"},
	"boxFabTitle":        {"打开收纳箱", "Open collection box", "開啟收納箱"},
	"boxTitle":           {"📦 我的收纳箱", "📦 My collection box", "📦 我的收納箱"},
	"boxSubFmt":          {"收纳上限 200 条；分享链接每 IP 每天可生成 %d 次，%d 天后过期。", "Up to 200 links; share links can be created %d times per IP per day and expire after %d days.", "收納上限 200 筆；分享連結每 IP 每天可產生 %d 次，%d 天後過期。"},
	"boxSubUnlimitedFmt": {"收纳上限 200 条；分享链接每天生成次数不限，%d 天后过期。", "Up to 200 links; unlimited share links per day, expiring after %d days.", "收納上限 200 筆；分享連結每天產生次數不限，%d 天後過期。"},
	"boxCloseAria":       {"关闭收纳箱", "Close collection box", "關閉收納箱"},
	"boxEmpty":           {"收纳箱还是空的，点卡片右下角的「＋ 收纳」把链接放进来。", "Your box is empty. Tap \"＋ Collect\" on a card to add links.", "收納箱還是空的，點卡片右下角的「＋ 收納」把連結放進來。"},
	"shareLinkLabelFmt":  {"分享链接（%d 天内有效）", "Share link (valid for %d days)", "分享連結（%d 天內有效）"},
	"boxClear":           {"清空", "Clear", "清空"},
	"exportTxt":          {"导出文本", "Export text", "匯出文字"},
	"exportBookmarks":    {"导出书签", "Export bookmarks", "匯出書籤"},
	"genShare":           {"生成分享链接", "Create share link", "產生分享連結"},
	"genShareBusy":       {"生成中…", "Creating…", "產生中…"},
	"boxCollected":       {"✓ 已收纳", "✓ Collected", "✓ 已收納"},
	"remove":             {"移除", "Remove", "移除"},
	"boxCountFmt":        {"共 %d 条", "%d links", "共 %d 筆"},
	"boxFullFmt":         {"收纳箱最多放 %d 条，先导出或清空一些吧。", "The box holds up to %d links. Export or clear some first.", "收納箱最多放 %d 筆，先匯出或清空一些吧。"},
	"boxClearConfirmFmt": {"清空收纳箱里的 %d 条链接？", "Clear all %d links in the box?", "清空收納箱裡的 %d 筆連結？"},
	"boxFileName":        {"收纳箱", "collection-box", "收納箱"},
	"shareNoteFmt":       {"已生成，包含 %d 条链接，链接已复制，发给好友即可。", "Created with %d links. The share link is copied — send it to a friend.", "已產生，包含 %d 筆連結，連結已複製，傳給好友即可。"},
	"shareNoteHiddenFmt": {"有 %d 条已不可见，未包含在分享里。", "%d link(s) are no longer visible and were left out.", "有 %d 筆已不可見，未包含在分享裡。"},
	"genShareFail":       {"生成失败，请稍后再试", "Failed to create. Please try again later.", "產生失敗，請稍後再試"},
	"networkErr":         {"网络异常，请稍后再试", "Network error. Please try again later.", "網路異常，請稍後再試"},
	"submitFail":         {"提交失败，请稍后再试", "Submission failed. Please try again later.", "提交失敗，請稍後再試"},

	// Submission dialog
	"submitTitle":         {"投稿链接", "Submit links", "投稿連結"},
	"submitSubQuick":      {"一次最多 10 条。每行粘贴一个链接，链接后可跟一段介绍；分组、平台、标签由管理员审核时分类。", "Up to 10 at a time. Paste one link per line, optionally followed by a short intro; group, platform and tags are set during review.", "一次最多 10 筆。每行貼上一個連結，連結後可跟一段介紹；分組、平台、標籤由管理員審核時分類。"},
	"submitSubDraft":      {"一次最多 10 条。每行一条，字段与「新建链接」一致，输入框可以换行。", "Up to 10 at a time, one per line, with the same fields as New link; inputs can wrap.", "一次最多 10 筆。每行一筆，欄位與「新增連結」一致，輸入框可以換行。"},
	"submitWarn":          {"请勿投稿违法或侵权内容", "Please do not submit illegal or infringing content", "請勿投稿違法或侵權內容"},
	"quickToggleDraft":    {"更多字段：逐条填写", "More fields: fill in each row", "更多欄位：逐筆填寫"},
	"quickToggleQuick":    {"只想写链接，点击这里", "Just paste links? Click here", "只想寫連結，點這裡"},
	"submitCloseAria":     {"关闭投稿窗口", "Close submission dialog", "關閉投稿視窗"},
	"quickLabel":          {"粘贴链接，每行一条（最多 10 条）", "Paste links, one per line (max 10)", "貼上連結，每行一筆（最多 10 筆）"},
	"quickPlaceholder":    {"https://example.com/share/abc  资源介绍可写在链接后面\nhttps://example.com/share/def\n\n每行一个链接，链接后可跟一段介绍；分组/平台/标签由管理员审核时设置。", "https://example.com/share/abc  a short intro can follow the link\nhttps://example.com/share/def\n\nOne link per line, optionally followed by an intro; group/platform/tags are set during review.", "https://example.com/share/abc  資源介紹可寫在連結後面\nhttps://example.com/share/def\n\n每行一個連結，連結後可跟一段介紹；分組/平台/標籤由管理員審核時設定。"},
	"quickHint":           {"自动识别 http / https 链接；不带介绍的条目将用链接本身作为名称。", "http/https links are detected automatically; entries without an intro use the link itself as the name.", "自動識別 http / https 連結；不帶介紹的項目將用連結本身作為名稱。"},
	"quickCountItems":     {"条", "items", "筆"},
	"quickCountChars":     {"字符", "characters", "字元"},
	"addDraft":            {"＋ 再加一条", "＋ Add another", "＋ 再加一筆"},
	"cloneHint":           {"先点「克隆」复制上一行，再改链接和名称更快", "Clone the previous row first, then edit the link and name — it's faster.", "先點「複製」複製上一列，再改連結和名稱更快"},
	"linkType":            {"链接形式", "Link type", "連結形式"},
	"name":                {"名称", "Name", "名稱"},
	"version":             {"版本", "Version", "版本"},
	"remark":              {"备注", "Remark", "備註"},
	"actions":             {"操作", "Actions", "操作"},
	"publishTo":           {"发布到", "Publish to", "發布到"},
	"honeypot":            {"网站", "Website", "網站"},
	"submitNote":          {"提交后由管理员审核，通过即出现在列表里", "Reviewed by an admin; approved links appear in the list", "提交後由管理員審核，通過即出現在列表裡"},
	"cancel":              {"取消", "Cancel", "取消"},
	"submitSubmit":        {"提交投稿", "Submit", "提交投稿"},
	"submitting":          {"提交中…", "Submitting…", "提交中…"},
	"doneTitle":           {"投稿已提交", "Submission received", "投稿已提交"},
	"doneSub":             {"管理员审核通过后，它会出现在列表里。感谢分享。", "It will appear in the list once approved. Thanks for sharing.", "管理員審核通過後，它會出現在列表裡。感謝分享。"},
	"again":               {"再投一个", "Submit another", "再投一個"},
	"finish":              {"完成", "Done", "完成"},
	"clone":               {"克隆", "Clone", "複製"},
	"cloneTitle":          {"复制这一行", "Clone this row", "複製這一列"},
	"delRowTitle":         {"删除这一行", "Delete this row", "刪除這一列"},
	"subLinksLabel":       {"附属链接", "Attached links", "附屬連結"},
	"subLinksPh":          {"多个用换行或逗号分隔", "Separate multiple with line breaks or commas", "多個用換行或逗號分隔"},
	"chooseType":          {"选择形式", "Choose type", "選擇形式"},
	"menuAddFmt":          {"按回车添加「%s」", "Press Enter to add \"%s\"", "按 Enter 新增「%s」"},
	"menuNone":            {"暂无可选项，直接输入后回车", "No options yet — type and press Enter", "暫無可選項，直接輸入後按 Enter"},
	"errBadRowsFmt":       {"第 %s 行 URL 无效，请修改或删除这些行后重新提交；其余内容已保留。", "Row(s) %s have invalid URLs. Fix or delete them and resubmit; everything else is kept.", "第 %s 列 URL 無效，請修改或刪除這些列後重新提交；其餘內容已保留。"},
	"errReturned":         {"上次提交因链接无效被退回，内容已保留，请检查后重新提交。", "Your last submission was returned for invalid links. Content is kept — please check and resubmit.", "上次提交因連結無效被退回，內容已保留，請檢查後重新提交。"},
	"errBadRows2Fmt":      {"第 %s 行无有效链接，请修改或删除这些行后重新提交；其余链接已保留。", "Row(s) %s have no valid link. Fix or delete them and resubmit; the other links are kept.", "第 %s 列無有效連結，請修改或刪除這些列後重新提交；其餘連結已保留。"},
	"errReturned2":        {"上次提交因链接无效被退回，原文已保留，请检查后重新提交。", "Your last submission was returned for invalid links. The original text is kept — please check and resubmit.", "上次提交因連結無效被退回，原文已保留，請檢查後重新提交。"},
	"errTooManyFmt":       {"一次最多提交 %d 条，当前识别到 %d 条，请删减后再提交", "Submit at most %d at a time; %d detected. Please trim and resubmit.", "一次最多提交 %d 筆，目前識別到 %d 筆，請刪減後再提交"},
	"errTooManySimpleFmt": {"一次最多提交 %d 条", "Submit at most %d at a time", "一次最多提交 %d 筆"},
	"errRowNameFmt":       {"第 %d 行还没填名称", "Row %d has no name yet", "第 %d 列還沒填名稱"},
	"doneSubFmt":          {"投稿ID %s，已提交 %d 条。", "Submission ID %s — %d link(s) submitted.", "投稿ID %s，已提交 %d 筆。"},
	"doneSkippedFmt":      {"有 %d 条重复或已存在，已跳过。", "%d duplicate/existing link(s) were skipped.", "有 %d 筆重複或已存在，已略過。"},
	"doneApproved":        {"管理员审核通过后会出现在列表里。", "They will appear in the list once approved.", "管理員審核通過後會出現在列表裡。"},
	"listSep":             {"、", ", ", "、"},

	// Feedback dialog
	"fbTitle":          {"问题反馈", "Feedback", "問題回饋"},
	"fbSub":            {"链接打不开、内容不对，或有功能建议，都可以告诉管理员。", "Broken link, wrong content, or a feature idea — tell the admin.", "連結打不開、內容不對，或有功能建議，都可以告訴管理員。"},
	"fbCloseAria":      {"关闭问题反馈窗口", "Close feedback dialog", "關閉問題回饋視窗"},
	"fbTypeLabel":      {"反馈类型", "Type", "回饋類型"},
	"fbTypeBroken":     {"链接失效", "Broken link", "連結失效"},
	"fbTypeContent":    {"内容错误", "Wrong content", "內容錯誤"},
	"fbTypeSuggestion": {"功能建议", "Feature suggestion", "功能建議"},
	"fbTypeOther":      {"其他", "Other", "其他"},
	"fbContentLabel":   {"反馈内容", "Details", "回饋內容"},
	"fbContentPh":      {"请描述问题，例如：哪个链接打不开、哪里写错了…", "Describe the problem, e.g. which link is broken or what's wrong…", "請描述問題，例如：哪個連結打不開、哪裡寫錯了…"},
	"fbContactLabel":   {"联系方式（选填）", "Contact (optional)", "聯絡方式（選填）"},
	"fbContactPh":      {"邮箱 / 微信等，方便管理员回复你", "Email or WeChat so the admin can reply", "電子郵件 / 微信等，方便管理員回覆你"},
	"fbNote":           {"提交后管理员会在后台看到", "The admin will see it after you submit", "提交後管理員會在後台看到"},
	"fbSubmit":         {"提交反馈", "Send feedback", "提交回饋"},
	"fbDoneTitle":      {"反馈已提交", "Feedback received", "回饋已提交"},
	"fbDoneSub":        {"感谢反馈，管理员会尽快处理。", "Thanks for the feedback — the admin will look into it soon.", "感謝回饋，管理員會盡快處理。"},
	"fbErrEmpty":       {"请填写反馈内容", "Please describe the problem", "請填寫回饋內容"},

	// Share page
	"shareTitleSuffix":    {"收纳箱分享", "Shared collection", "收納箱分享"},
	"shareTaglineMissing": {"📦 收纳箱分享", "📦 Shared collection", "📦 收納箱分享"},
	"shareTaglineFmt":     {"📦 有人分享了 %d 条链接给你", "📦 Someone shared %d links with you", "📦 有人分享了 %d 筆連結給你"},
	"shareExpiredTitle":   {"这个分享链接已过期", "This share link has expired", "這個分享連結已過期"},
	"shareMissingTitle":   {"这个分享链接不存在", "This share link does not exist", "這個分享連結不存在"},
	"shareExpiredBodyFmt": {"收纳箱分享链接有效期为 %d 天，请让分享人重新生成。", "Share links are valid for %d days. Ask the sender to create a new one.", "收納箱分享連結有效期為 %d 天，請讓分享人重新產生。"},
	"shareMissingBody":    {"链接可能输错了，或者分享已被清理。", "The link may be mistyped, or the share has been cleaned up.", "連結可能輸入錯誤，或者分享已被清理。"},
	"shareGoHome":         {"去首页看看全部链接", "Browse all links", "去首頁看看全部連結"},
	"shareExportHtmlBtn":  {"导出书签文件", "Export bookmark file", "匯出書籤檔案"},
	"shareExportTxtBtn":   {"导出文本清单", "Export text list", "匯出文字清單"},
	"shareFootNoteFmt":    {"这是 %s 的收纳箱分享页 · ", "Shared collection from %s · ", "這是 %s 的收納箱分享頁 · "},
	"shareOpenAll":        {"打开全部链接", "Open all links", "開啟全部連結"},
	"shareGoneTitle":      {"分享的链接已不可见", "The shared links are no longer visible", "分享的連結已不可見"},
	"shareGoneBody":       {"这些链接可能已被隐藏或删除。", "They may have been hidden or deleted.", "這些連結可能已被隱藏或刪除。"},
	"shareFolderName":     {"收纳箱分享", "Shared collection", "收納箱分享"},

	// Collect page (bookmarklet landing)
	"collectTitleSuffix":  {"收藏链接", "Collect link", "收藏連結"},
	"collectBrandSub":     {"一键收藏", "One-click collect", "一鍵收藏"},
	"collectH1":           {"收藏链接", "Collect link", "收藏連結"},
	"collectLead":         {"提交后生成识别任务，AI 自动补全标题、分组与标签；到任务中心预览确认后再导入，不会直接入库。", "Submitting creates a recognition task; AI fills in title, group and tags. Preview and confirm in the task center before importing — nothing is stored directly.", "提交後產生識別任務，AI 自動補全標題、分組與標籤；到任務中心預覽確認後再匯入，不會直接入庫。"},
	"collectDupIntro":     {"仓库里疑似已有这条链接（仍可继续收藏）：", "This link may already be in the repository (you can still collect it):", "倉庫裡疑似已有這條連結（仍可繼續收藏）："},
	"collectDupExact":     {"已存在", "Already exists", "已存在"},
	"collectDupVariant":   {"疑似重复（URL 变体）", "Possible duplicate (URL variant)", "疑似重複（URL 變體）"},
	"collectTitleLabel":   {"标题", "Title", "標題"},
	"collectTitlePh":      {"页面标题（可改）", "Page title (editable)", "頁面標題（可改）"},
	"collectUrlLabel":     {"链接", "Link", "連結"},
	"collectLibLabel":     {"导入到发布库", "Import into library", "匯入到發布庫"},
	"collectNoLib":        {"没有可用的发布库（全部已全站隐藏），请先在管理端恢复一个发布库。", "No library is available (all are site-hidden). Restore one in the admin console first.", "沒有可用的發布庫（全部已全站隱藏），請先在管理端恢復一個發布庫。"},
	"collectCreate":       {"创建识别任务", "Create recognition task", "建立識別任務"},
	"collectCreating":     {"创建中…", "Creating…", "建立中…"},
	"collectErrUrl":       {"请填写链接地址", "Please enter the link URL", "請填寫連結地址"},
	"collectErrLib":       {"请选择发布库", "Please choose a library", "請選擇發布庫"},
	"collectErrLogin":     {"登录已失效，正在跳转登录…", "Session expired, redirecting to login…", "登入已失效，正在跳轉登入…"},
	"collectErrCreateFmt": {"创建失败（HTTP %d）", "Creation failed (HTTP %d)", "建立失敗（HTTP %d）"},
	"collectDoneFmt":      {"识别任务 #%d 已创建，正在打开任务中心…", "Recognition task #%d created, opening the task center…", "識別任務 #%d 已建立，正在開啟任務中心…"},
	"collectErrFail":      {"创建失败", "Creation failed", "建立失敗"},
	"collectErrTooLong":   {"链接过长", "Link is too long", "連結過長"},
	"collectErrBadFormat": {"链接格式不正确，请检查一下", "Invalid link format, please check", "連結格式不正確，請檢查一下"},
	"collectErrScheme":    {"只支持 http / https / ftp 链接", "Only http / https / ftp links are supported", "只支援 http / https / ftp 連結"},
	"collectErrCred":      {"链接不能包含用户名或密码", "Links must not contain a username or password", "連結不能包含使用者名稱或密碼"},

	// Maintenance page
	"maintTitleSuffix": {"维护中", "Under maintenance", "維護中"},
	"maintHeadingFmt":  {"🔧 %s 维护中", "🔧 %s is under maintenance", "🔧 %s 維護中"},
	"maintDefaultText": {"站点维护中，请稍后再来。", "The site is under maintenance. Please come back later.", "站點維護中，請稍後再來。"},

	// Public API errors (submission / feedback)
	"apiMaintSubmit":       {"站点维护中，暂停投稿", "Under maintenance — submissions are paused", "站點維護中，暫停投稿"},
	"apiSubmitOff":         {"投稿功能已关闭", "Submissions are disabled", "投稿功能已關閉"},
	"apiBadFormat":         {"请求格式不正确", "Invalid request format", "請求格式不正確"},
	"apiUnparsable":        {"提交内容无法解析", "Could not parse the submission", "提交內容無法解析"},
	"apiNeedOne":           {"请至少填写一条链接", "Please provide at least one link", "請至少填寫一條連結"},
	"apiTooMany":           {"一次最多提交 10 条链接", "Submit at most 10 links at a time", "一次最多提交 10 筆連結"},
	"apiIPBlocked":         {"当前 IP 已被限制投稿", "Your IP is blocked from submitting", "目前 IP 已被限制投稿"},
	"apiNoLibrary":         {"暂时没有可投稿的发布库", "No library is available for submissions right now", "暫時沒有可投稿的發布庫"},
	"apiLibraryMissing":    {"发布库不存在", "Library does not exist", "發布庫不存在"},
	"apiRowFmt":            {"第 %d 条：%s", "Item %d: %s", "第 %d 筆：%s"},
	"apiNameTooLongFmt":    {"名称太长，请控制在 %d 字以内", "Name is too long (max %d characters)", "名稱太長，請控制在 %d 字以內"},
	"apiRemarkTooLongFmt":  {"备注太长，请控制在 %d 字以内", "Remark is too long (max %d characters)", "備註太長，請控制在 %d 字以內"},
	"apiVersionTooLongFmt": {"版本太长，请控制在 %d 字以内", "Version is too long (max %d characters)", "版本太長，請控制在 %d 字以內"},
	"apiExtractTooLongFmt": {"提取码太长，请控制在 %d 字以内", "Code is too long (max %d characters)", "提取碼太長，請控制在 %d 字以內"},
	"apiExpireTooLongFmt":  {"有效期太长，请控制在 %d 字以内", "Expiry is too long (max %d characters)", "有效期太長，請控制在 %d 字以內"},
	"apiAllExist":          {"这些链接都已经在仓库里了", "All of these links are already in the repository", "這些連結都已經在倉庫裡了"},
	"apiRateSubmit":        {"同一个 IP 每小时最多提交 10 次，请稍后再试", "At most 10 submissions per IP per hour. Please try again later.", "同一個 IP 每小時最多提交 10 次，請稍後再試"},
	"apiDupInBatch":        {"本次提交里重复", "Duplicate within this submission", "本次提交裡重複"},
	"apiDupExists":         {"仓库里已经有了", "Already in the repository", "倉庫裡已經有了"},
	"apiDupAutoHidden":     {"该链接因多次检测失效已被自动隐藏，可联系管理员恢复", "This link was auto-hidden after repeated check failures; contact the admin to restore it", "該連結因多次檢測失效已被自動隱藏，可聯絡管理員恢復"},
	"apiUrlScheme":         {"只支持 http / https 链接", "Only http / https links are supported", "只支援 http / https 連結"},
	"apiUrlSchemeFmt":      {"不允许的链接协议：%s:", "Link scheme not allowed: %s:", "不允許的連結協定：%s:"},
	"apiUrlPrivate":        {"链接不能指向本机或内网地址", "Links must not point to localhost or private addresses", "連結不能指向本機或內網地址"},
	"apiMultiTooLongFmt":   {"单个分组/平台不能超过 %d 个字符", "Each group/platform must be at most %d characters", "單個分組/平台不能超過 %d 個字元"},
	"apiTagTooLongFmt":     {"单个标签不能超过 %d 个字符", "Each tag must be at most %d characters", "單個標籤不能超過 %d 個字元"},
	"apiMaintFeedback":     {"站点维护中，暂停问题反馈", "Under maintenance — feedback is paused", "站點維護中，暫停問題回饋"},
	"apiFeedbackOff":       {"问题反馈功能已关闭", "Feedback is disabled", "問題回饋功能已關閉"},
	"apiFbType":            {"请选择反馈类型", "Please choose a feedback type", "請選擇回饋類型"},
	"apiFbContentLongFmt":  {"反馈内容太长，请控制在 %d 字以内", "Feedback is too long (max %d characters)", "回饋內容太長，請控制在 %d 字以內"},
	"apiFbContactLongFmt":  {"联系方式太长，请控制在 %d 字以内", "Contact is too long (max %d characters)", "聯絡方式太長，請控制在 %d 字以內"},
	"apiControlChars":      {"内容不能包含控制字符", "Content must not contain control characters", "內容不能包含控制字元"},
	"apiFbRateFmt":         {"同一个 IP 每小时最多反馈 %d 次，请稍后再试", "At most %d feedback submissions per IP per hour. Please try again later.", "同一個 IP 每小時最多回饋 %d 次，請稍後再試"},
	"pageRenderFail":       {"页面渲染失败", "Page failed to render", "頁面渲染失敗"},
	"apiMaintGeneric":      {"站点维护中，请稍后再来", "Under maintenance. Please come back later.", "站點維護中，請稍後再來"},
	"apiMaintShare":        {"站点维护中，暂停生成分享链接", "Under maintenance — share links are paused", "站點維護中，暫停產生分享連結"},
	"apiShareOff":          {"收纳箱分享功能已关闭", "Collection box sharing is disabled", "收納箱分享功能已關閉"},
	"apiShareBurst":        {"分享链接生成过于频繁，请稍后再试", "Too many share links created. Please try again later.", "分享連結產生過於頻繁，請稍後再試"},
	"apiShareDailyFmt":     {"今天生成分享链接已达上限（每天 %d 次），明天再试", "Daily share-link limit reached (%d per day). Try again tomorrow.", "今天產生分享連結已達上限（每天 %d 次），明天再試"},
	"apiShareEmpty":        {"收纳箱是空的，先收纳几条链接", "Your box is empty. Collect a few links first.", "收納箱是空的，先收納幾條連結"},
	"apiShareTooMany":      {"一次最多分享 200 条链接", "Share at most 200 links at a time", "一次最多分享 200 筆連結"},
	"apiShareNoneVisible":  {"这些链接当前都不可见，无法生成分享链接", "None of these links are currently visible, so no share link can be created", "這些連結目前都不可見，無法產生分享連結"},
}

// langOptions renders the switcher choices in fixed order.
var langOptions = []struct{ Code, Label string }{
	{langZhCN, "简"},
	{langEn, "EN"},
	{langZhTW, "繁"},
}
