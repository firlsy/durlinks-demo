package main

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

//go:embed web/templates/*.html web/static
var webAssets embed.FS

var indexTemplate = template.Must(template.New("index.html").Funcs(template.FuncMap{
	"short": shortURL,
	"head":  headStrings,
}).ParseFS(webAssets, "web/templates/index.html"))

// 用户端每页条数选项；第一个即默认值，改这里时记得同步 publicMaxPageSize。
var webPageSizes = []int{20, 50, 100, 200, 500, 1000}

func webPageSizeAllowed(n int) bool {
	for _, s := range webPageSizes {
		if s == n {
			return true
		}
	}
	return false
}

// shortURL 显示用截断，完整地址仍在 href 里。
func shortURL(u string) string {
	r := []rune(u)
	if len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return u
}

// headStrings 截断候选项：分组/平台可能有上千个，全塞进 datalist 会把首屏 HTML 撑大。
func headStrings(items []string, n int) []string {
	if n > 0 && len(items) > n {
		return items[:n]
	}
	return items
}

// linkView 是模板用的扁平结构：LinkDto 里大量 *string，直接进模板会输出指针地址。
type linkView struct {
	Title             string
	LinkType          string
	GroupName         string
	Platform          string
	Version           string
	Summary           string
	ExtractCode       string
	ExpireAt          string
	AllURLs           []string
	SubLinks          []SubLinkDto
	Tags              []string
	IsAI              bool
	ImportSourceLabel string
}

// webData 是用户端首页的渲染上下文。Link() 用来在保留当前筛选的前提下生成链接。
type webData struct {
	Q        string
	Group    string
	Tag      string
	Platform string
	Source   string

	Page       int
	Total      int
	TotalPages int
	MaxPage    int
	PrevPage   int
	NextPage   int
	PageSize   int
	PageSizes  []int

	Items      []linkView
	Filters    FilterOptionsDto
	Libraries  []LibraryDto
	SelLibrary int
	LibName    string

	base url.Values
}

// Link 生成带当前查询条件的 URL；传 ("libraryId", 0) 表示去掉该参数，page 默认清空后按需重设。
func (d webData) Link(kv ...any) string {
	v := url.Values{}
	for k, vals := range d.base {
		for _, x := range vals {
			v.Add(k, x)
		}
	}
	v.Del("page")
	for i := 0; i+1 < len(kv); i += 2 {
		k := fmt.Sprint(kv[i])
		val := fmt.Sprint(kv[i+1])
		if val == "" || val == "0" {
			v.Del(k)
			continue
		}
		v.Set(k, val)
	}
	if len(v) == 0 {
		return "/"
	}
	return "/?" + v.Encode()
}

func toLinkView(it LinkDto) linkView {
	v := linkView{
		Title: it.Title, LinkType: it.LinkType, GroupName: it.GroupName,
		Platform: ptrStr(it.Platform), Version: ptrStr(it.Version),
		Summary: ptrStr(it.Summary), ExtractCode: ptrStr(it.ExtractCode), ExpireAt: ptrStr(it.ExpireAt),
		SubLinks: it.SubLinks, Tags: it.Tags,
		IsAI:              it.ImportSource == ImportAI,
		ImportSourceLabel: it.ImportSourceLabel,
	}
	// 主 URL 与 LinkUrls 去重后一起展示
	seen := map[string]bool{}
	if strings.TrimSpace(it.URL) != "" {
		v.AllURLs = append(v.AllURLs, it.URL)
		seen[it.URL] = true
	}
	for _, u := range it.Urls {
		if u != "" && !seen[u] {
			v.AllURLs = append(v.AllURLs, u)
			seen[u] = true
		}
	}
	return v
}

// handleWebIndex GET / —— 服务端直出搜索页，交互靠普通表单与链接，不依赖任何前端框架。
func (a *App) handleWebIndex(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	page := queryInt(r, "page", 1)
	if page < 1 {
		page = 1
	}
	source := strings.TrimSpace(qs.Get("source"))

	// 每页条数：只接受白名单，其余（含瞎填、负数）回落到 20
	size := queryInt(r, "size", webPageSizes[0])
	if !webPageSizeAllowed(size) {
		size = webPageSizes[0]
	}

	lq := LinkQuery{
		Q:         strings.TrimSpace(qs.Get("q")),
		Group:     strings.TrimSpace(qs.Get("group")),
		Tag:       strings.TrimSpace(qs.Get("tag")),
		Platform:  strings.TrimSpace(qs.Get("platform")),
		Channel:   "web",
		Page:      page,
		PageSize:  size,
		LibraryID: queryIntPtr(r, "libraryId"),
	}
	if source == "0" || source == "1" {
		if n, err := strconv.Atoi(source); err == nil {
			s := ImportSource(n)
			lq.ImportSource = &s
		}
	}

	// 计数 → 夹页码 → 取数：越界页码直接落到最后一页，而不是先查空页再改显示
	items, total, page, size, err := a.db.queryLinksClamped(lq, true, publicMaxPageSize)
	if err != nil {
		// 对外只给固定文案：SQL 片段、表名、驱动信息不能出现在公网页面里
		writeInternalErr(w, err)
		return
	}
	lq.Page = page

	totalPages := 0
	if size > 0 {
		totalPages = (total + size - 1) / size
	}
	maxPage := totalPages
	if maxPage < 1 {
		maxPage = 1
	}

	libs, _ := a.publicLibraries("web")
	filters, _ := a.publicFilterOptions("web")

	data := webData{
		Q: lq.Q, Group: lq.Group, Tag: lq.Tag, Platform: lq.Platform, Source: source,
		Page: page, Total: total, TotalPages: totalPages, MaxPage: maxPage,
		PrevPage: page - 1, NextPage: page + 1,
		PageSize: size, PageSizes: webPageSizes,
		Filters: filters, Libraries: libs,
		base: qs,
	}
	if lq.LibraryID != nil {
		data.SelLibrary = *lq.LibraryID
		for _, l := range libs {
			if l.ID == *lq.LibraryID {
				data.LibName = l.Name
				break
			}
		}
	}
	for _, it := range items {
		data.Items = append(data.Items, toLinkView(it))
	}

	var buf bytes.Buffer
	if err := indexTemplate.Execute(&buf, data); err != nil {
		a.logf("渲染用户端首页失败：%v", err)
		writeErr(w, http.StatusInternalServerError, "页面渲染失败")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(buf.Bytes())
}

// handleWebAssets 提供 /assets/ 下的内嵌静态资源（css / favicon）。
func (a *App) handleWebAssets(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/assets/")
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" || strings.Contains(rel, "..") {
		http.NotFound(w, r)
		return
	}
	data, err := webAssets.ReadFile("web/static/" + rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentTypeFor(rel))
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("Content-Length", itoa(len(data)))
	_, _ = w.Write(data)
}
