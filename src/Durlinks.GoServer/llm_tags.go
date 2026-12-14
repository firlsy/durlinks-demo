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

// normalizeTags converges model-produced tags into a small set of canonical, non-nested tags.
//
// Model output is untrusted and can carry a huge tag list: input is
// clamped before processing. At most maxNormalizeTagsInput raw tags
// are examined (and collection stops once enough candidates survive
// that truncation to max cannot change the result much — nested-tag
// removal can only drop candidates, so we keep a bounded surplus).
// Preallocation follows the clamped counts, never len(raw).
const maxNormalizeTagsInput = 200

func normalizeTags(raw []string, max int) []string {
	// The clamp applies to capped (model-output) calls; max <= 0 is
	// the uncapped internal form and keeps its exact semantics.
	if max > 0 && len(raw) > maxNormalizeTagsInput {
		raw = raw[:maxNormalizeTagsInput]
	}
	// Candidate surplus bound: keep at most this many candidates;
	// beyond it, later tags cannot affect the first max kept after
	// nesting removal in any way worth unbounded work.
	candidateCap := len(raw)
	if max > 0 && candidateCap > max*4+16 {
		candidateCap = max*4 + 16
	}
	candidates := make([]string, 0, candidateCap)
	seen := newFoldSet(candidateCap)
	for _, t := range raw {
		if len(candidates) >= candidateCap {
			break
		}
		// Bound per-tag work too: a megabyte "tag" is noise, and the
		// regexes in normalizeTag should not scan it whole.
		if len(t) > 512 {
			t = t[:512]
		}
		name := normalizeTag(t)
		if name == "" || !seen.add(name) {
			continue
		}
		candidates = append(candidates, name)
	}

	// For mutually nested tags keep only the more specific one: AlmaLinux + AlmaLinux 10 => AlmaLinux 10.
	// A candidate is redundant exactly when it is a space-boundary
	// prefix of another candidate (EqualFold), so collect every
	// candidate's space-boundary prefixes into a fold set once instead
	// of comparing all pairs: linear in the total tag text. A
	// candidate never contributes its own full name as a prefix, and
	// fold-duplicates were removed above, so self-matches cannot occur.
	prefixes := newFoldSet(min(len(candidates), candidateCap))
	for _, other := range candidates {
		for i := 0; i < len(other); i++ {
			if other[i] == ' ' && i > 0 {
				prefixes.add(other[:i])
			}
		}
	}
	kept := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if !prefixes.has(c) {
			kept = append(kept, c)
		}
	}
	if max > 0 && len(kept) > max {
		kept = kept[:max]
	}
	return kept
}
