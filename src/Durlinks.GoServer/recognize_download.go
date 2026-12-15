package main

import (
	"net/url"
	"path"
	"regexp"
	"strings"
	"unicode"
)

// Deterministic recognition for download-trigger pages and direct download
// links. The model remains the first choice; this is only the safety net
// when no model is configured or the model call fails. A thank-you page
// itself says almost nothing, but its URL usually encodes the product,
// platform/package format and release channel (dv=win, build=stable), so a
// usable editable draft can be produced without guessing beyond the URL.

type downloadVariant struct {
	label    string
	platform string
}

var downloadVariantByToken = map[string]downloadVariant{
	"win":             {"Windows 版", "Windows"},
	"windows":         {"Windows 版", "Windows"},
	"win32":           {"Windows 32 位版", "Windows"},
	"win64":           {"Windows 64 位版", "Windows"},
	"windows32":       {"Windows 32 位版", "Windows"},
	"windows64":       {"Windows 64 位版", "Windows"},
	"windowsx64":      {"Windows x64 版", "Windows"},
	"windowsarm64":    {"Windows ARM64 版", "Windows"},
	"winarm64":        {"Windows ARM64 版", "Windows"},
	"win32x64":        {"Windows x64 版", "Windows"},
	"win32arm64":      {"Windows ARM64 版", "Windows"},
	"win32user":       {"Windows 用户版", "Windows"},
	"win64user":       {"Windows 用户版", "Windows"},
	"win32x64user":    {"Windows x64 用户版", "Windows"},
	"win32arm64user":  {"Windows ARM64 用户版", "Windows"},
	"linux":           {"Linux 版", "Linux"},
	"linux64":         {"Linux 64 位版", "Linux"},
	"linuxx64":        {"Linux x64 版", "Linux"},
	"linuxarm64":      {"Linux ARM64 版", "Linux"},
	"linuxarmhf":      {"Linux ARMHF 版", "Linux"},
	"deb":             {"Linux .deb 版", "Linux"},
	"linuxdeb":        {"Linux .deb 版", "Linux"},
	"linux64deb":      {"Linux .deb 版", "Linux"},
	"rpm":             {"Linux .rpm 版", "Linux"},
	"linuxrpm":        {"Linux .rpm 版", "Linux"},
	"linux64rpm":      {"Linux .rpm 版", "Linux"},
	"darwin":          {"macOS 版", "Mac"},
	"darwinx64":       {"macOS Intel 版", "Mac"},
	"darwinarm64":     {"macOS Apple Silicon 版", "Mac"},
	"darwinuniversal": {"macOS Universal 版", "Mac"},
	"mac":             {"macOS 版", "Mac"},
	"macos":           {"macOS 版", "Mac"},
	"macosx64":        {"macOS Intel 版", "Mac"},
	"macosarm64":      {"macOS Apple Silicon 版", "Mac"},
	"osx":             {"macOS 版", "Mac"},
	"android":         {"Android 版", "Android"},
	"apk":             {"Android 版", "Android"},
	"ios":             {"iOS 版", "iOS"},
	"portable":        {"便携版", ""},
	"windowsportable": {"Windows 便携版", "Windows"},
	"winportable":     {"Windows 便携版", "Windows"},
	"linuxportable":   {"Linux 便携版", "Linux"},
	"macportable":     {"macOS 便携版", "Mac"},
}

var downloadFileExtensions = map[string]bool{
	".exe": true, ".msi": true, ".msix": true, ".appx": true,
	".dmg": true, ".pkg": true, ".deb": true, ".rpm": true,
	".appimage": true, ".apk": true, ".ipa": true,
	".zip": true, ".tar": true, ".tgz": true, ".gz": true,
	".xz": true, ".bz2": true, ".7z": true, ".rar": true,
	".iso": true, ".img": true,
}

// thanksPathSegments alone are weak evidence: /newsletter/thanks is a
// subscription confirmation, not a download. They only trigger local
// inference together with a variant, a file extension, a download segment
// or a download host (see localDownloadInference).
var thanksPathSegments = map[string]bool{
	"thank-you": true, "thankyou": true, "thanks": true,
}

var downloadPathSegments = map[string]bool{
	"download": true, "downloads": true, "downloading": true,
	"get-download": true, "download-now": true, "direct-download": true,
}

var genericHostLabels = map[string]bool{
	"www": true, "download": true, "downloads": true, "dl": true,
	"cdn": true, "static": true, "api": true, "app": true,
	"apps": true, "get": true, "files": true, "file": true,
	"release": true, "releases": true, "update": true, "updates": true,
}

var versionTokenRe = regexp.MustCompile(`(?i)^v?\d+(?:[._-]\d+)+(?:[-._]?(?:alpha|beta|rc|preview|stable|insider|nightly)\d*)?$`)

// localDownloadInference returns a recognized draft when rawText is a
// download thank-you page or a direct download link. downloadPage is set by
// the caller when the fetched page itself was a download interstitial, which
// covers vendor-specific paths that carry no download wording in the URL.
func localDownloadInference(rawText string, downloadPage bool) (linkInfo, bool) {
	rawURL := extractURL(rawText)
	if rawURL == "" {
		return linkInfo{}, false
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return linkInfo{}, false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" && scheme != "ftp" {
		return linkInfo{}, false
	}

	segments := pathSegments(u.Path)
	ext := strings.ToLower(path.Ext(u.Path))
	// .tar.gz / .tar.xz style compound archive names.
	lowerPath := strings.ToLower(u.Path)
	for _, compound := range []string{".tar.gz", ".tar.xz", ".tar.bz2", ".tar.zst"} {
		if strings.HasSuffix(lowerPath, compound) {
			ext = compound
			break
		}
	}
	variant, hasVariant := downloadVariantFromURL(u, segments)
	channel := downloadChannel(u, segments)
	hasDownloadSegment, hasThanksSegment := false, false
	for _, segment := range segments {
		hasDownloadSegment = hasDownloadSegment || downloadPathSegments[segment]
		hasThanksSegment = hasThanksSegment || thanksPathSegments[segment]
	}
	// Trigger evidence, tightened after review: a bare /download landing
	// page or a lone /thanks segment is not enough — both are ordinary
	// content pages until a variant, a file extension, a product slug in
	// front of the download wording, or a download host corroborates them.
	// downloadPage (the fetched page itself was a download interstitial)
	// and a direct file extension remain sufficient on their own.
	downloadHost := hasDownloadHostLabel(u.Hostname())
	productSlug := downloadProductSlug(segments) != ""
	knownVSCode := strings.EqualFold(u.Hostname(), "code.visualstudio.com")
	trigger := downloadPage || downloadFileExtensions[ext] ||
		(hasDownloadSegment && (hasVariant || productSlug || downloadHost)) ||
		(hasThanksSegment && (hasVariant || hasDownloadSegment || downloadHost)) ||
		(knownVSCode && hasVariant)
	if !trigger {
		return linkInfo{}, false
	}

	product, group, tags, official := downloadProduct(u, segments, ext)
	if product == "" {
		return linkInfo{}, false
	}

	label := ""
	platform := ""
	if hasVariant {
		label = variant.label
		platform = variant.platform
	}
	// Extension is a reliable package-format signal when the query did not
	// carry a variant (setup.deb, app.dmg, installer.msi, ...).
	if label == "" {
		switch ext {
		case ".deb":
			label, platform = "Linux .deb 版", "Linux"
		case ".rpm":
			label, platform = "Linux .rpm 版", "Linux"
		case ".dmg", ".pkg":
			label, platform = "macOS 版", "Mac"
		case ".exe", ".msi", ".msix", ".appx":
			label, platform = "Windows 版", "Windows"
		case ".apk":
			label, platform = "Android 版", "Android"
		case ".ipa":
			label, platform = "iOS 版", "iOS"
		case ".appimage":
			label, platform = "Linux 版", "Linux"
		}
	}
	if channel.label != "" {
		if label == "" {
			label = channel.label + "版"
		} else if channel.inTitle {
			label = strings.TrimSpace(strings.TrimSuffix(label, "版")) + " " + channel.label + " 版"
		}
	}

	title := product
	if label != "" {
		title += "（" + label + "）"
	}
	summary := downloadSummary(product, label, channel, official)
	if platform != "" && !containsFold(tags, platform) {
		tags = append(tags, platform)
	}
	if !containsFold(tags, "下载") {
		tags = append(tags, "下载")
	}

	return clampLinkInfo(linkInfo{
		Title:       title,
		LinkType:    "下载直链",
		GroupName:   group,
		Platform:    platform,
		Summary:     summary,
		Tags:        tags,
		MemoryPoint: "需要安装或更新 " + product + " 时用",
		Recognized:  true,
		SummaryFrom: "local",
	}), true
}

func pathSegments(p string) []string {
	parts := strings.FieldsFunc(p, func(r rune) bool { return r == '/' })
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if decoded, err := url.PathUnescape(part); err == nil {
			part = decoded
		}
		out = append(out, strings.ToLower(strings.TrimSpace(part)))
	}
	return out
}

func normalizeDownloadToken(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func downloadVariantFromURL(u *url.URL, segments []string) (downloadVariant, bool) {
	query := u.Query()
	for _, key := range []string{"dv", "os", "platform", "arch", "target", "format", "type", "variant"} {
		for _, value := range query[key] {
			if variant, ok := downloadVariantByToken[normalizeDownloadToken(value)]; ok {
				return variant, true
			}
		}
	}
	// Filename/path tokens: app-linux64_deb, setup-win64.exe, tool-darwin-arm64.
	for _, segment := range segments {
		for _, token := range strings.FieldsFunc(segment, func(r rune) bool {
			return r == '-' || r == '_' || r == '.' || r == '+'
		}) {
			if variant, ok := downloadVariantByToken[normalizeDownloadToken(token)]; ok {
				return variant, true
			}
		}
		// Compound tokens split above (linux64 + deb) also need the joined
		// form checked before falling back to a bare package format.
		if variant, ok := downloadVariantByToken[normalizeDownloadToken(segment)]; ok {
			return variant, true
		}
	}
	return downloadVariant{}, false
}

type downloadChannelInfo struct {
	label   string
	inTitle bool
}

func downloadChannel(u *url.URL, segments []string) downloadChannelInfo {
	values := []string{}
	for _, key := range []string{"build", "channel", "release", "version", "branch"} {
		values = append(values, u.Query()[key]...)
	}
	values = append(values, segments...)
	for _, value := range values {
		switch normalizeDownloadToken(value) {
		case "stable", "release":
			return downloadChannelInfo{label: "稳定"}
		case "insider", "insiders":
			return downloadChannelInfo{label: "Insider", inTitle: true}
		case "nightly":
			return downloadChannelInfo{label: "Nightly", inTitle: true}
		case "beta":
			return downloadChannelInfo{label: "Beta", inTitle: true}
		case "alpha":
			return downloadChannelInfo{label: "Alpha", inTitle: true}
		case "preview":
			return downloadChannelInfo{label: "Preview", inTitle: true}
		}
	}
	return downloadChannelInfo{}
}

func downloadProduct(u *url.URL, segments []string, ext string) (product, group string, tags []string, official bool) {
	host := strings.ToLower(u.Hostname())
	if host == "code.visualstudio.com" {
		return "Visual Studio Code", "开发工具", []string{"VS Code", "代码编辑器"}, true
	}

	// A meaningful path segment before the download wording is usually the
	// product slug: /widget-pro/thank-you, /products/widget/download.
	if name := downloadProductSlug(segments); name != "" {
		return name, "软件下载", []string{name}, false
	}

	// Direct file links carry the product in the filename stem.
	if downloadFileExtensions[ext] && len(segments) > 0 {
		stem := strings.TrimSuffix(segments[len(segments)-1], ext)
		if name := prettifyProductSlug(stem); name != "" {
			return name, "软件下载", []string{name}, false
		}
	}

	if name := hostProductName(host); name != "" {
		return name, "软件下载", []string{name}, false
	}
	return "", "", nil, false
}

// downloadProductSlug returns the prettified product slug sitting before
// the first download/thanks segment, or "" when only generic path words
// precede it (/products/download, /newsletter/thanks).
func downloadProductSlug(segments []string) string {
	for i, segment := range segments {
		if !downloadPathSegments[segment] && !thanksPathSegments[segment] {
			continue
		}
		for j := i - 1; j >= 0; j-- {
			if name := prettifyProductSlug(segments[j]); name != "" {
				return name
			}
		}
		return ""
	}
	return ""
}

// hasDownloadHostLabel reports a download-ish subdomain (downloads./dl./
// get.), which corroborates a thanks segment as a download page.
func hasDownloadHostLabel(host string) bool {
	labels := strings.Split(strings.ToLower(host), ".")
	for _, label := range labels[:max(0, len(labels)-2)] {
		switch label {
		case "download", "downloads", "dl", "get":
			return true
		}
	}
	return false
}

// secondaryPublicSuffixes are two-label public suffixes where the
// registrable label sits one position further left: widget.co.uk and
// widget.com.cn are "Widget", never "Co"/"Com".
var secondaryPublicSuffixes = map[string]bool{
	"co.uk": true, "org.uk": true, "ac.uk": true, "gov.uk": true,
	"com.cn": true, "net.cn": true, "org.cn": true, "gov.cn": true,
	"edu.cn": true, "ac.cn": true, "com.tw": true, "com.hk": true,
	"com.au": true, "net.au": true, "org.au": true, "co.nz": true,
	"co.jp": true, "co.kr": true, "co.in": true, "com.in": true,
	"com.br": true, "com.mx": true, "com.sg": true, "com.tr": true,
	"com.ar": true, "com.co": true, "com.pl": true, "com.vn": true,
	"com.my": true, "com.ph": true, "com.pk": true, "com.bd": true,
	"co.za": true, "com.ng": true, "com.eg": true, "com.sa": true,
	"com.ua": true, "co.id": true, "co.th": true, "com.pe": true,
	"com.ve": true, "com.cl": true, "com.ec": true, "com.gt": true,
}

// sectionHostLabels name a site section, not the product: docs.widget.com
// and blog.widget.co.uk are still "Widget".
var sectionHostLabels = map[string]bool{
	"docs": true, "doc": true, "blog": true, "support": true,
	"help": true, "community": true, "forum": true, "wiki": true,
	"news": true, "shop": true, "store": true, "account": true,
	"login": true, "auth": true, "mail": true, "m": true,
	"mobile": true, "en": true, "zh": true, "cn": true, "us": true,
	"global": true, "intl": true, "developers": true, "developer": true,
	"dev": true, "open": true, "cloud": true, "portal": true,
}

// hostProductName derives the product from the hostname, honouring
// two-label public suffixes and skipping generic/section subdomains:
// widget.example.com and docs.widget.com are "Widget", as are
// widget.co.uk and downloads.widget.com.cn.
func hostProductName(host string) string {
	labels := strings.Split(strings.ToLower(strings.TrimSpace(host)), ".")
	if len(labels) < 2 {
		return ""
	}
	// IP literals carry no product name.
	numeric := true
	for _, label := range labels {
		if label == "" {
			return ""
		}
		for _, r := range label {
			if r < '0' || r > '9' {
				numeric = false
			}
		}
	}
	if numeric {
		return ""
	}
	if len(labels) == 2 && secondaryPublicSuffixes[labels[0]+"."+labels[1]] {
		return "" // bare co.uk / com.cn carries no product
	}
	suffixLen := 1
	if len(labels) >= 3 && secondaryPublicSuffixes[labels[len(labels)-2]+"."+labels[len(labels)-1]] {
		suffixLen = 2
	}
	registrable := len(labels) - 1 - suffixLen
	if registrable < 0 {
		return ""
	}
	// A meaningful subdomain names the product (widget.example.com);
	// generic and section subdomains fall through to the registrable label.
	for _, label := range labels[:registrable] {
		if genericHostLabels[label] || sectionHostLabels[label] {
			continue
		}
		if name := prettifyProductSlug(label); name != "" {
			return name
		}
	}
	return prettifyProductSlug(labels[registrable])
}

var productStopTokens = map[string]bool{
	"download": true, "downloads": true, "thank": true, "you": true,
	"thanks": true, "setup": true, "installer": true, "install": true,
	"stable": true, "insider": true, "insiders": true, "nightly": true,
	"beta": true, "alpha": true, "preview": true, "release": true,
	"latest": true, "win": true, "windows": true, "linux": true,
	"darwin": true, "macos": true, "mac": true, "android": true,
	"ios": true, "x64": true, "x86": true, "arm64": true, "amd64": true,
	"deb": true, "rpm": true, "portable": true, "en": true, "zh": true,
	"cn": true, "us": true,
	// Generic path words are not product slugs: /products/download and
	// /newsletter/thanks must not yield "Products"/"Newsletter".
	"product": true, "products": true, "software": true, "app": true,
	"apps": true, "newsletter": true, "subscribe": true, "page": true,
	"pages": true, "site": true, "home": true, "index": true,
	"official": true, "free": true, "get": true, "file": true,
	"files": true, "detail": true, "details": true, "info": true,
}

func prettifyProductSlug(slug string) string {
	slug = strings.ToLower(strings.TrimSpace(slug))
	if slug == "" || downloadPathSegments[slug] || thanksPathSegments[slug] || genericHostLabels[slug] || versionTokenRe.MatchString(slug) {
		return ""
	}
	tokens := strings.FieldsFunc(slug, func(r rune) bool {
		return r == '-' || r == '_' || r == '.' || r == '+'
	})
	kept := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if token == "" || productStopTokens[token] || versionTokenRe.MatchString(token) {
			continue
		}
		if _, isVariant := downloadVariantByToken[normalizeDownloadToken(token)]; isVariant {
			continue
		}
		kept = append(kept, titleToken(token))
	}
	if len(kept) == 0 {
		return ""
	}
	return strings.Join(kept, " ")
}

func titleToken(token string) string {
	switch strings.ToLower(token) {
	case "vscode":
		return "VS Code"
	case "api":
		return "API"
	case "sdk":
		return "SDK"
	case "cli":
		return "CLI"
	case "ai":
		return "AI"
	case "ide":
		return "IDE"
	}
	runes := []rune(token)
	if len(runes) == 0 {
		return ""
	}
	// Only title-case plain ASCII words; leave CJK and mixed names untouched.
	for _, r := range runes {
		if r > unicode.MaxASCII {
			return token
		}
	}
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

func downloadSummary(product, label string, channel downloadChannelInfo, official bool) string {
	what := product
	if label != "" {
		what += " " + label
	}
	if channel.label != "" && !channel.inTitle {
		what += "（" + channel.label + "版）"
	}
	if official {
		return "官方下载链接，点击后下载 " + what + "。"
	}
	return "下载链接，点击后下载 " + what + "。"
}

// localInferenceReason is the admin-facing note persisted on the row: the
// draft is usable, but the admin should know it came from URL rules rather
// than the model, and why the model was not used.
func localInferenceReason(cause string) string {
	cause = strings.TrimSpace(cause)
	if cause == "" {
		return "本地推断：已按 URL 生成草稿，可编辑后导入"
	}
	return "本地推断：模型不可用（" + cause + "），已按 URL 生成草稿，可编辑后导入"
}
