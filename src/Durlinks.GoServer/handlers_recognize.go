package main

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// importLinkPattern matches the link forms the paste import accepts: http(s), ftp,
// thunder, magnet (BitTorrent) and ed2k (eDonkey). Plain text lines are dropped
// before recognition so the model only ever sees real links.
var importLinkPattern = regexp.MustCompile(`(?i)(?:https?|ftp|thunder)://[^\s"'<>）】\]]+|magnet:\?[^\s"'<>）】\]]+|ed2k://\|[^\s"'<>）】\]]+`)

// linkInfo is the LLM's recognition result for one line of text.
type linkInfo struct {
	Title     string
	LinkType  string
	GroupName string
	Platform  string
	Summary   string
	Tags      []string
	// MemoryPoint is the AI draft of the admin-only memory hint (JSON
	// memoryPoint). Model output only: the GitHub About / page-meta
	// fallbacks never fabricate one, so a failed recognition leaves it
	// empty rather than echoing the summary into it.
	MemoryPoint string
	Recognized  bool
	SummaryFrom string // "github" when the summary came from the repo About, not the model
	Reason      string // why the model call failed, shown to the admin instead of a bare "识别失败"
}

// recognizeLink asks the model to extract a block of text into structured
// fields, with the synchronous model timeout (the caller may be behind a
// reverse proxy that cuts at ~30s).
func (a *App) recognizeLink(ctx context.Context, cfg *LlmConfig, rawText string) linkInfo {
	return a.recognizeLinkWithModelTimeout(ctx, cfg, rawText, llmRecognizeTimeout)
}

// recognizeLinkWithModelTimeout is recognizeLink with an explicit model-call
// budget: background recognition tasks pass llmBackgroundRecognizeTimeout
// (60s — no browser/proxy is waiting), synchronous paths keep 25s.
func (a *App) recognizeLinkWithModelTimeout(ctx context.Context, cfg *LlmConfig, rawText string, modelTimeout time.Duration) linkInfo {
	// One pasted line is bounded before it reaches page fetch / prompt.
	rawText = clampRunes(rawText, maxTaskRawTextRunes)
	// A pasted GitHub link is often just a URL: without the repo About the model
	// cannot tell what the project does and the summary comes back empty or generic.
	about := a.githubAboutFor(ctx, extractURL(rawText))
	// Every other site is described by its own source: <title>, description and
	// keywords. Reading the page before calling the model is what turns a bare
	// "https://www.kuakeq.com" into a real title and summary instead of a blank row.
	var page *pageMeta
	verificationBlocked := false
	// urlInference: the page gave nothing usable (download-trigger page,
	// binary direct link, fetch failure, magnet/ed2k), so the model must
	// infer from the URL itself — domain, path and query parameters often
	// encode the product, platform and build (dv=win, build=stable).
	urlInference := false
	downloadPage := false
	if about == nil {
		page = a.pageMetaFor(ctx, rawText)
		if page.isSecurityVerification() {
			// The fetched "page" is an anti-bot challenge (Cloudflare 拦截、
			// 验证码页): its title/summary would teach the model to describe
			// the verification instead of the site — the screenshot case where
			// the title came back as "安全验证". Drop the page and let the model
			// answer from its own knowledge of what the site does.
			a.logf("页面触发安全验证，改用 AI 站点知识识别：%s", extractURL(rawText))
			page = nil
			verificationBlocked = true
		} else if page.isDownloadInterstitial() {
			// A download-trigger page ("Thanks for downloading…") describes
			// the act of downloading, not the file. Drop it like a challenge
			// page; the URL parameters are the real information.
			a.logf("下载触发页无有用信息，改用 URL 推断识别：%s", extractURL(rawText))
			page = nil
			urlInference = true
			downloadPage = true
		} else if page == nil {
			// Fetch failed, non-HTML (binary direct link), or a scheme with
			// no page at all (magnet/ed2k/thunder): same URL-inference path.
			urlInference = true
		}
	}
	blurbFromSource := func() (string, string) {
		if about != nil {
			return githubRepoBlurb(about), "github"
		}
		if b := pageMetaBlurb(page); b != "" {
			return b, "page"
		}
		return "", ""
	}
	// Deterministic URL inference for download thank-you pages / direct
	// links, computed up front but only used when the model cannot answer:
	// a working model still wins, a dead upstream no longer turns a
	// perfectly inferable dv=win link into a failed row. It is gated on
	// having no better source: a fetched page with normal content (an
	// ordinary /download landing page) or a GitHub About always outranks
	// URL guessing, and a challenge page is not evidence of a download.
	var local linkInfo
	hasLocal := false
	if about == nil && !verificationBlocked && (downloadPage || page == nil || !page.usable()) {
		local, hasLocal = localDownloadInference(rawText, downloadPage)
	}
	// A failed model call still knows the repository name / page title and About;
	// returning them turns "github.com" with no summary into a usable row.
	failed := func(reason string) linkInfo {
		if hasLocal {
			local.Reason = localInferenceReason(reason)
			return clampLinkInfo(local)
		}
		summary, from := blurbFromSource()
		title := ""
		if about != nil {
			title = about.RepoName()
		} else if page != nil {
			title = page.Title
		}
		return clampLinkInfo(linkInfo{Title: title, Summary: summary, SummaryFrom: from, Reason: reason})
	}
	if cfg == nil {
		return failed("未配置可用模型")
	}
	schema := `{"title":"标题","linkType":"下载直链|普通网址|网盘|磁力","groupName":"分类","platform":"平台(Windows/Android/iOS/Mac/Linux/Web/跨平台等,不确定留空)","tags":["标签1","标签2"],"summary":"一句话摘要","memoryPoint":"一句话记忆点"}`
	prompt := "你是链接信息整理助手。根据下面的文本，输出 JSON（只输出 JSON，不要解释）：\n" +
		schema + "\n" + githubAboutContext(about) + pageMetaContext(page) + "\n文本：\n" + rawText +
		"\n规则：无法确定的字段留空字符串，tags 最多 5 个。若文本里没有任何可判断信息，title 用完整 URL。" +
		"memoryPoint 是面向管理员的一句话记忆提示（不超过40字），说明什么时候会用到这条链接（如「适合查 X 时用」），不要复述 title 或 summary；判断不出用途时留空。" +
		"提供了 GitHub 仓库信息时，summary 必须优先采用其中的 About（可译成中文），不得写「无法确认」「未知」。" +
		"提供了网页源码信息时，title 必须优先采用页面标题（去掉站点后缀），summary 必须采用页面简介（可浓缩成一句话），" +
		"并据此推断 linkType、groupName 与 tags；不得写「无法确认」「未知」「无法获取内容」。"
	if verificationBlocked {
		// No page source exists here, so the model must rely on what it already
		// knows about the site; the wording "用途/功能" keeps the answer about
		// the site itself instead of the unreachable page.
		prompt += "该链接的页面启用了安全验证/反爬，无法提供网页源码信息。请根据你对该网站的了解说明它的用途/功能：" +
			"认识这个站点时必须给出真实的 title 与 summary；确实不了解时 title 用完整 URL、其余字段留空，" +
			"不得编造细节，也不得把 title/summary/memoryPoint 写成「安全验证」「验证码」这类验证页内容。"
	}
	if urlInference {
		// The page said nothing (or there is no page): the URL itself is the
		// information. Without this the model either echoes the thank-you
		// page or gives up with the bare URL as the title.
		prompt += "该链接的页面没有提供有用信息（下载直链、下载触发页或页面无法抓取）。请根据 URL 本身推断：" +
			"解析域名、路径与查询参数的语义（例如 dv=win 表示 Windows 版、build=stable 表示稳定版、文件名中的版本号与架构、magnet 的 dn 参数），" +
			"结合你对该站点/产品的了解给出 title、linkType、groupName、platform、tags 与 summary。" +
			"若是下载直链或点击即触发下载的链接，linkType 填「下载直链」，title 写成可辨识的名称（产品名 + 平台/版本，如「Visual Studio Code Windows 版安装包」），" +
			"platform 按参数推断，summary 说明点击后会下载什么；magnet 链接 linkType 填「磁力」，ed2k 填「电驴」。" +
			"不得把 title 写成「Thanks for downloading」「感谢下载」这类感谢页文案；不得编造 URL 里没有的版本号等细节；" +
			"不认识该站点时 groupName 与 platform 留空，不要猜；确实推断不出时 title 用完整 URL、其余字段留空。"
	}

	modelCtx, modelCancel := context.WithTimeout(ctx, modelTimeout)
	text, err := a.callChat(modelCtx, cfg, "你是信息抽取助手，只输出合法 JSON。", prompt, 700)
	modelCancel()
	if err != nil {
		reason := describeLLMError(err, modelTimeout)
		a.logf("链接识别失败（%s）：%v", reason, err)
		return failed(reason)
	}
	var parsed struct {
		Title       string   `json:"title"`
		LinkType    string   `json:"linkType"`
		GroupName   string   `json:"groupName"`
		Platform    string   `json:"platform"`
		Summary     string   `json:"summary"`
		Tags        []string `json:"tags"`
		MemoryPoint string   `json:"memoryPoint"`
	}
	if err := json.Unmarshal([]byte(extractJSONBlock(text)), &parsed); err != nil {
		reason := "模型输出不是合法 JSON（可能被截断，或接口不支持 JSON 模式）"
		a.logf("识别结果解析失败（%s）：%v；原始输出：%s", reason, err, sanitizeUpstreamText(text, 200))
		return failed(reason)
	}

	out := linkInfo{
		Title:       strings.TrimSpace(parsed.Title),
		LinkType:    strings.TrimSpace(parsed.LinkType),
		GroupName:   strings.TrimSpace(parsed.GroupName),
		Platform:    strings.TrimSpace(parsed.Platform),
		Summary:     strings.TrimSpace(parsed.Summary),
		MemoryPoint: parsed.MemoryPoint,
		Recognized:  true,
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
	// Even with the challenge page dropped, the model can still echo it
	// ("安全验证" as the title); the same holds for a thank-you page. That
	// wording must never reach a stored row. Both guards run whenever the
	// page was dropped — a page can be both a challenge and a thank-you
	// page, and the branch taken must not decide which echo survives.
	if verificationBlocked || urlInference {
		if looksLikeVerificationText(out.Title) || looksLikeInterstitialText(out.Title, false) {
			out.Title = ""
		}
		if looksLikeVerificationText(out.Summary) || looksLikeInterstitialText(out.Summary, true) {
			out.Summary = ""
		}
		if out.Summary != "" {
			out.SummaryFrom = "ai" // 来自模型自身知识/URL 推断，而非页面抓取
		}
	}
	// A model that answered but left the download row blank (or echoed the
	// thank-you page, blanked above) still loses to the deterministic URL
	// draft for the empty fields; non-empty model fields always win.
	if hasLocal && out.Title == "" {
		out.Title = local.Title
		if out.LinkType == "" {
			out.LinkType = local.LinkType
		}
		if out.GroupName == "" {
			out.GroupName = local.GroupName
		}
		if out.Platform == "" {
			out.Platform = local.Platform
		}
		if out.Summary == "" {
			out.Summary = local.Summary
			out.SummaryFrom = "local"
		}
		// Keep the local provenance visible through every merge layer,
		// even when the summary itself came from the model.
		if out.Reason == "" {
			out.Reason = localInferenceReason("")
		}
	}
	// Bounded tag scan (model output is untrusted): examine at most
	// maxTaskTagsInput raw tags, keep maxRecognizeTags deduped.
	rawTags := parsed.Tags
	if len(rawTags) > maxTaskTagsInput {
		rawTags = rawTags[:maxTaskTagsInput]
	}
	out.Tags = dedupeFoldStrings(rawTags, maxRecognizeTags)
	return clampLinkInfo(out)
}

// clampLinkInfo applies the task-row clamp (clampTaskItemCaps with the
// recognition caps) to a recognition result, so the synchronous
// recognize endpoint and the task center bound model/page output
// identically: title/linkType/group/platform/summary/tag lengths and
// counts, group/platform atom counts. The memory-point draft is bounded
// the same way and then echo-guarded against the final (clamped,
// fallback-replaced) title and summary — this is the single exit every
// recognition result passes, model success and source fallback alike.
func clampLinkInfo(info linkInfo) linkInfo {
	it := TaskItem{
		Title: info.Title, LinkType: info.LinkType, GroupName: info.GroupName,
		Platform: info.Platform, Summary: info.Summary, Tags: info.Tags,
		MemoryPoint: info.MemoryPoint, Reason: info.Reason,
	}
	clampTaskItem(&it)
	info.Title, info.LinkType, info.GroupName = it.Title, it.LinkType, it.GroupName
	info.Platform, info.Summary, info.Tags, info.Reason = it.Platform, it.Summary, it.Tags, it.Reason
	info.MemoryPoint = cleanMemoryPointDraft(it.MemoryPoint, info.Title, info.Summary)
	return info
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
	// Local download inference in the fallback row is a no-model safety
	// net only. With a model configured, recognition goes through
	// recognizeLink alone — it already decides (page/GitHub first, local
	// inference only when the model cannot answer), and a second,
	// ungated inference here would resurrect rows the model path
	// deliberately left unrecognized.
	fallback := func(i int, allowLocal bool) map[string]any {
		raw := clampRunes(cleaned[i], maxTaskRawTextRunes)
		urlText := extractURL(raw)
		if urlText == "" {
			urlText = raw
		}
		title := clampRunes(fallbackTitle(urlText), linkCapTitle)
		item := map[string]any{
			"rawText": raw, "title": title, "linkType": "普通网址",
			"groupName": "未分类", "platform": "", "summary": "",
			"tags": []string{}, "recognized": false, "memoryPoint": "",
		}
		// Download thank-you / direct links are inferable from the URL
		// alone; without a model they still land as recognized drafts
		// instead of bare-URL rows.
		if local, ok := localDownloadInference(raw, false); allowLocal && ok {
			item["title"] = local.Title
			item["linkType"] = local.LinkType
			item["groupName"] = local.GroupName
			item["platform"] = local.Platform
			item["summary"] = local.Summary
			item["tags"] = local.Tags
			item["memoryPoint"] = local.MemoryPoint
			item["recognized"] = true
			item["summaryFrom"] = "local"
			item["reason"] = localInferenceReason("未配置可用模型")
		}
		return item
	}

	if cfg == nil {
		// No usable LLM: return everything as unrecognized so the user can still confirm the import
		for i := range cleaned {
			out[i] = fallback(i, true)
		}
		writeOK(w, out)
		return
	}

	// The serial version takes several minutes for 100 lines; run 4 concurrent workers and refill in original order
	// L1 (global logic 2026-12-10): the whole request is bounded by the same
	// total budget as the submission recognizer — without it, 100 slow lines
	// take ~15 minutes behind a proxy that cuts at ~30s. Unfinished lines
	// fall back, the request itself still returns 200.
	totalCtx, totalCancel := context.WithTimeout(r.Context(), recognizeTotalBudget)
	defer totalCancel()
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
			ctx, cancel := context.WithTimeout(totalCtx, recognizeBudget)
			defer cancel()
			results[i] = a.recognizeLink(ctx, cfg, cleaned[i])
		}(i)
	}
	wg.Wait()

	for i := range cleaned {
		info := results[i]
		item := fallback(i, false)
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
		// The memory-point draft only exists on model success (the source
		// fallbacks never fabricate one), so this is "" whenever the model
		// failed or echoed the title/summary.
		item["memoryPoint"] = info.MemoryPoint
		// Provenance survives the merge verbatim: a local-inference row
		// from recognizeLink keeps its summaryFrom/reason annotation, and
		// a plain model row never inherits one from the fallback.
		if info.SummaryFrom != "" {
			item["summaryFrom"] = info.SummaryFrom
		} else {
			delete(item, "summaryFrom")
		}
		if info.Reason != "" {
			item["reason"] = info.Reason
		} else {
			delete(item, "reason")
		}
		out[i] = item
	}
	writeOK(w, out)
}
