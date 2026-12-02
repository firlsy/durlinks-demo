package main

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"sync"
)

// importLinkPattern matches the link forms the paste import accepts: http(s), ftp,
// thunder, magnet (BitTorrent) and ed2k (eDonkey). Plain text lines are dropped
// before recognition so the model only ever sees real links.
var importLinkPattern = regexp.MustCompile(`(?i)(?:https?|ftp|thunder)://[^\s"'<>）】\]]+|magnet:\?[^\s"'<>）】\]]+|ed2k://\|[^\s"'<>）】\]]+`)

// linkInfo is the LLM's recognition result for one line of text.
type linkInfo struct {
	Title       string
	LinkType    string
	GroupName   string
	Platform    string
	Summary     string
	Tags        []string
	Recognized  bool
	SummaryFrom string // "github" when the summary came from the repo About, not the model
	Reason      string // why the model call failed, shown to the admin instead of a bare "识别失败"
}

// recognizeLink asks the model to extract a block of text into structured fields.
func (a *App) recognizeLink(ctx context.Context, cfg *LlmConfig, rawText string) linkInfo {
	// A pasted GitHub link is often just a URL: without the repo About the model
	// cannot tell what the project does and the summary comes back empty or generic.
	about := a.githubAboutFor(ctx, extractURL(rawText))
	// Every other site is described by its own source: <title>, description and
	// keywords. Reading the page before calling the model is what turns a bare
	// "https://www.kuakeq.com" into a real title and summary instead of a blank row.
	var page *pageMeta
	if about == nil {
		page = a.pageMetaFor(ctx, rawText)
	}
	blurbFromSource := func() (string, string) {
		if about != nil {
			return githubRepoBlurb(about), "github"
		}
		return pageMetaBlurb(page), "page"
	}
	// A failed model call still knows the repository name / page title and About;
	// returning them turns "github.com" with no summary into a usable row.
	failed := func(reason string) linkInfo {
		summary, from := blurbFromSource()
		title := ""
		if about != nil {
			title = about.RepoName()
		} else if page != nil {
			title = page.Title
		}
		return linkInfo{Title: title, Summary: summary, SummaryFrom: from, Reason: reason}
	}
	schema := `{"title":"标题","linkType":"下载直链|普通网址|网盘|磁力","groupName":"分类","platform":"平台(Windows/Android/iOS/Mac/Linux/Web/跨平台等,不确定留空)","tags":["标签1","标签2"],"summary":"一句话摘要"}`
	prompt := "你是链接信息整理助手。根据下面的文本，输出 JSON（只输出 JSON，不要解释）：\n" +
		schema + "\n" + githubAboutContext(about) + pageMetaContext(page) + "\n文本：\n" + rawText +
		"\n规则：无法确定的字段留空字符串，tags 最多 5 个。若文本里没有任何可判断信息，title 用 URL 域名。" +
		"提供了 GitHub 仓库信息时，summary 必须优先采用其中的 About（可译成中文），不得写「无法确认」「未知」。" +
		"提供了网页源码信息时，title 必须优先采用页面标题（去掉站点后缀），summary 必须采用页面简介（可浓缩成一句话），" +
		"并据此推断 linkType、groupName 与 tags；不得写「无法确认」「未知」「无法获取内容」。"

	text, err := a.callChat(ctx, cfg, "你是信息抽取助手，只输出合法 JSON。", prompt, 700)
	if err != nil {
		reason := describeLLMError(err, llmRecognizeTimeout)
		a.logf("链接识别失败（%s）：%v", reason, err)
		return failed(reason)
	}
	var parsed struct {
		Title     string   `json:"title"`
		LinkType  string   `json:"linkType"`
		GroupName string   `json:"groupName"`
		Platform  string   `json:"platform"`
		Summary   string   `json:"summary"`
		Tags      []string `json:"tags"`
	}
	if err := json.Unmarshal([]byte(extractJSONBlock(text)), &parsed); err != nil {
		reason := "模型输出不是合法 JSON（可能被截断，或接口不支持 JSON 模式）"
		a.logf("识别结果解析失败（%s）：%v；原始输出：%s", reason, err, truncate(text, 200))
		return failed(reason)
	}

	out := linkInfo{
		Title:      strings.TrimSpace(parsed.Title),
		LinkType:   strings.TrimSpace(parsed.LinkType),
		GroupName:  strings.TrimSpace(parsed.GroupName),
		Platform:   strings.TrimSpace(parsed.Platform),
		Summary:    strings.TrimSpace(parsed.Summary),
		Recognized: true,
	}
	if about != nil && (out.Summary == "" || weakSummary(out.Summary)) {
		out.Summary = githubRepoBlurb(about)
		out.SummaryFrom = "github"
	}
	// The model occasionally answers "无法确认/未知" when it only had a domain.
	// The page's own description is authoritative there, so prefer it.
	if page != nil && (out.Summary == "" || weakSummary(out.Summary)) {
		if b := pageMetaBlurb(page); b != "" {
			out.Summary = b
			out.SummaryFrom = "page"
		}
	}
	// A bare domain ("kuakeq.com") is not a title when the page declares one.
	if page != nil && page.Title != "" && weakTitle(out.Title, rawText) {
		out.Title = page.Title
	}
	seen := map[string]bool{}
	for _, t := range parsed.Tags {
		name := strings.TrimSpace(t)
		if name == "" || seen[strings.ToLower(name)] {
			continue
		}
		seen[strings.ToLower(name)] = true
		out.Tags = append(out.Tags, name)
		if len(out.Tags) >= 5 {
			break
		}
	}
	return out
}

// handleParseLinks POST /api/admin/import/links/parse
// Recognizes pasted content line by line, preview only, nothing persisted. Without an
// LLM configured, returns as unrecognized (the frontend can still confirm the import).
func (a *App) handleParseLinks(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
	}
	if err := decodeJSON(r, &req, 4<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	lines := strings.FieldsFunc(req.Text, func(c rune) bool { return c == '\n' || c == '\r' })
	cleaned := make([]string, 0, len(lines))
	for _, l := range lines {
		if s := strings.TrimSpace(l); s != "" {
			cleaned = append(cleaned, s)
		}
	}
	if len(cleaned) == 0 {
		writeErr(w, http.StatusBadRequest, "请先粘贴链接")
		return
	}
	// Keep only lines that actually carry a link (http/https/ftp/thunder/magnet/ed2k);
	// free-form text lines are skipped so they never reach the model or the import.
	links := make([]string, 0, len(cleaned))
	for _, l := range cleaned {
		if importLinkPattern.MatchString(l) {
			links = append(links, l)
		}
	}
	if len(links) == 0 {
		writeErr(w, http.StatusBadRequest, "没有识别到链接：仅支持 http/https/ftp/magnet/ed2k/thunder 链接")
		return
	}
	cleaned = links
	// One model call per line; cap the count to prevent draining the quota
	if len(cleaned) > 100 {
		writeErr(w, http.StatusBadRequest, "单次最多识别 100 行")
		return
	}

	cfg, err := a.defaultLLMConfig()
	if err != nil {
		writeInternalErr(w, err)
		return
	}

	out := make([]map[string]any, len(cleaned))
	fallback := func(i int) map[string]any {
		raw := cleaned[i]
		urlText := extractURL(raw)
		if urlText == "" {
			urlText = raw
		}
		title := extractDomain(urlText)
		if title == "" {
			title = raw
		}
		return map[string]any{
			"rawText": raw, "title": title, "linkType": "普通网址",
			"groupName": "未分类", "platform": "", "summary": "",
			"tags": []string{}, "recognized": false,
		}
	}

	if cfg == nil {
		// No usable LLM: return everything as unrecognized so the user can still confirm the import
		for i := range cleaned {
			out[i] = fallback(i)
		}
		writeOK(w, out)
		return
	}

	// The serial version takes several minutes for 100 lines; run 4 concurrent workers and refill in original order
	const workers = 4
	sem := make(chan struct{}, workers)
	results := make([]linkInfo, len(cleaned))
	var wg sync.WaitGroup
	for i := range cleaned {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			// Bound each line: the reverse proxy in front drops the connection at
			// ~30s, so an unbounded call would surface as a bare proxy error with
			// no reason at all. Timing out here still lets the reason travel back.
			ctx, cancel := context.WithTimeout(r.Context(), recognizeBudget)
			defer cancel()
			results[i] = a.recognizeLink(ctx, cfg, cleaned[i])
		}(i)
	}
	wg.Wait()

	for i := range cleaned {
		info := results[i]
		item := fallback(i)
		// The repository name is known even when the model failed, so apply the title
		// outside the recognized block (it beats the bare domain fallback).
		if info.Title != "" {
			item["title"] = info.Title
		}
		if info.Recognized {
			item["recognized"] = true
			if info.LinkType != "" {
				item["linkType"] = info.LinkType
			}
			if info.GroupName != "" {
				item["groupName"] = info.GroupName
			}
			item["platform"] = info.Platform
			item["summary"] = info.Summary
			item["tags"] = info.Tags
			if item["tags"] == nil {
				item["tags"] = []string{}
			}
		}
		// The GitHub About is valid even when the model failed, so keep it either way.
		if s, _ := item["summary"].(string); s == "" && info.Summary != "" {
			item["summary"] = info.Summary
		}
		if info.SummaryFrom != "" {
			item["summaryFrom"] = info.SummaryFrom
		}
		if info.Reason != "" {
			item["reason"] = info.Reason
		}
		out[i] = item
	}
	writeOK(w, out)
}
