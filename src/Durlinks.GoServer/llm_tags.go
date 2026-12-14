package main

// LLM tag cleanup (id7 stage 1): pure functions that turn model output into
// a small set of canonical tags. Moved verbatim from handlers_ai.go; same
// package, no signature changes.

import (
	"regexp"
	"strings"
)

// extractJSONBlock handles ```json wrapping as well as surrounding explanatory text.
func extractJSONBlock(text string) string {
	s := strings.TrimSpace(text)
	if i := strings.Index(s, "```"); i >= 0 {
		s = s[i+3:]
		s = strings.TrimPrefix(s, "json")
		s = strings.TrimPrefix(s, "JSON")
		if j := strings.Index(s, "```"); j >= 0 {
			s = s[:j]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

var (
	tagBareVersionRE = regexp.MustCompile(`^(?:\d+(?:\.\d+)*|版本\d+(?:\.\d+)*)$`)
	// Organization names, site names, and status words don't make good content tags; keeping them would bloat the tag library.
	tagNoiseRE   = regexp.MustCompile(`(?i)(基金会|社区|有限公司|股份|科技|软件|ltd|inc|llc|gmbh|co\.?kg|corporation|company|team|project|foundation|systems|solutions|official|官方|https?|www\.|镜像站|镜像源|下载站)`)
	tagGenericRE = regexp.MustCompile(`(?i)^(下载|镜像|镜像站|官网|普通网址|网址|链接|网络|repo|org|com|net|html|iso|img|vhd|qcow2|下载镜像|安装镜像|系统安装镜像|启动安装镜像|云服务器镜像|最新|稳定版|正式版|滚动版|有效|待验证|已归档|需授权|常用|linux发行版|linux 发行版|dvd)$`)
	// Collapse long-accumulated synonyms/organization-suffixed tags into canonical names.
	tagCanonical = map[string]string{
		"arm64": "aarch64", "amd64": "x86_64", "x64": "x86_64", "x86-64": "x86_64",
		"debianproject（spi）": "Debian", "debianproject(spi)": "Debian",
		"canonical ltd.": "Ubuntu", "canonical ltd": "Ubuntu", "canonicalltd.": "Ubuntu", "canonicalltd": "Ubuntu",
		"openatomopeneuler（开放原子开源基金会）":      "openEuler",
		"rockyenterprisesoftwarefoundation": "Rocky Linux",
		"almalinuxosfoundation":             "AlmaLinux",
		"archlinux社区":                       "Arch Linux",
		"thefreebsdproject":                 "FreeBSD",
		"fedoraproject（redhat赞助）":           "Fedora",
		"linuxmintteam":                     "Linux Mint",
		"suse/opensuseproject":              "openSUSE",
		"麒麟软件有限公司":                          "Kylin",
		"redhat/centosproject":              "CentOS",
		"腾讯云":                               "Tencent Cloud",
		"ixsystems·inc.":                    "TrueNAS",
		"武汉深之度科技有限公司":                       "Deepin",
		"统信软件技术有限公司":                        "UOS",
		"proxmoxserversolutionsgmbh":        "Proxmox VE",
		"offensivesecurity":                 "Kali Linux",
		"阿里云计算有限公司":                         "Alibaba Cloud Linux",
		"manjarogmbh&co.kg":                 "Manjaro",
		"飞牛网络科技（深圳）有限公司":                    "飞牛 NAS",
		"dvd": "DVD ISO", "dvd镜像": "DVD ISO", "dvd安装镜像": "DVD ISO", "dvd iso": "DVD ISO",
		"iso镜像": "ISO", "iso": "ISO",
		"netinst安装镜像": "Netinst ISO", "网络安装镜像": "Netinst ISO", "网络安装": "Netinst ISO",
		"minimal安装镜像": "Minimal ISO", "最小化安装": "Minimal ISO", "最小安装": "Minimal ISO",
		"最小安装iso": "Minimal ISO", "minimal镜像": "Minimal ISO", "minimal iso": "Minimal ISO",
		"almalinux 10.2": "AlmaLinux 10", "almalinux 10.3": "AlmaLinux 10",
		"alibaba cloud linux 2": "Alibaba Cloud Linux", "alibaba cloud linux 3": "Alibaba Cloud Linux",
		"alibaba cloud linux 4": "Alibaba Cloud Linux",
	}
)

// cleanTag applies canonical-name mapping first, then whitespace/punctuation cleanup;
// the mapping must run before noise filtering, otherwise tags like "ArchLinux社区"
// would be dropped entirely instead of converging to "Arch Linux".
func cleanTag(raw string) string {
	name := strings.TrimSpace(raw)
	name = strings.Trim(name, `"'“”‘’[](){}，,。;；:：`)
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return ""
	}
	if canonical, ok := tagCanonical[strings.ToLower(name)]; ok {
		return canonical
	}
	return name
}

// normalizeTag decides whether a tag should enter the tag library and returns its
// canonical name; an empty return means discard.
func normalizeTag(raw string) string {
	name := cleanTag(raw)
	if name == "" {
		return ""
	}
	if tagBareVersionRE.MatchString(name) || tagNoiseRE.MatchString(name) || tagGenericRE.MatchString(name) {
		return ""
	}
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, "://") {
		return ""
	}
	return name
}

// tagWorkflowKeep holds manually maintained status tags, which are not LLM content
// tags; they must be preserved when tidying up historical tags.
var tagWorkflowKeep = map[string]bool{
	"待验证": true, "稳定版": true, "已归档": true, "有效": true,
	"需授权": true, "正式版": true, "滚动版": true, "最新": true, "常用": true, "商业版": true,
}

// normalizeExistingTag differs from normalizeTag: it keeps manually maintained
// status tags instead of treating them as noise and deleting them.
func normalizeExistingTag(raw string) string {
	name := strings.TrimSpace(raw)
	if tagWorkflowKeep[strings.ToLower(name)] {
		return name
	}
	return normalizeTag(raw)
}

// hasFoldPrefix reports whether s starts with prefix, comparing
// case-insensitively rune by rune with strings.EqualFold. A ToLower prefix
// check would disagree with EqualFold on non-ASCII folding (e.g. U+0130),
// the same reason containsFold exists instead of a ToLower map key.
func hasFoldPrefix(s, prefix string) bool {
	sr, pr := []rune(s), []rune(prefix)
	if len(sr) < len(pr) {
		return false
	}
	for i, r := range pr {
		if !strings.EqualFold(string(sr[i]), string(r)) {
			return false
		}
	}
	return true
}

// normalizeTags converges model-produced tags into a small set of canonical, non-nested tags.
func normalizeTags(raw []string, max int) []string {
	var candidates []string
	var seen []string
	for _, t := range raw {
		name := normalizeTag(t)
		if name == "" || containsFold(seen, name) {
			continue
		}
		seen = append(seen, name)
		candidates = append(candidates, name)
	}

	// For mutually nested tags keep only the more specific one: AlmaLinux + AlmaLinux 10 => AlmaLinux 10.
	kept := make([]string, 0, len(candidates))
	for i, c := range candidates {
		redundant := false
		for j, other := range candidates {
			if i == j || len([]rune(other)) <= len([]rune(c)) {
				continue
			}
			if hasFoldPrefix(other, c+" ") {
				redundant = true
				break
			}
		}
		if !redundant {
			kept = append(kept, c)
		}
	}
	if max > 0 && len(kept) > max {
		kept = kept[:max]
	}
	return kept
}
