package main

// Link content-change monitoring (queue round 2, 3A): a server probe
// that reaches the page also records the page <title> and the final
// landing URL (after redirects). The first successful observation
// becomes the baseline and never alerts; later observations are
// compared against it and three kinds of drift flag the row as
// 「内容已变」 for the admin (never shown publicly):
//
//   - title rewritten beyond recognition (normalised similarity below
//     the threshold — dates, counters and other dynamic numbers are
//     stripped before comparing, so "新闻 (128)" → "新闻 (256)" or a
//     date rolling over is not a change);
//   - the final landing domain moved to a different registrable
//     domain than both the link's own domain and the baseline's;
//   - the page turned into a domain-parking / for-sale page.
//
// The flag is sticky until an admin confirms it (确认无误 promotes the
// latest observation to the new baseline) or the page drifts back to
// the baseline on its own. Manual-ok rows are monitored the same way:
// the observation lands even though the probe verdict does not.

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// contentTitleSimilarityThreshold is the normalised-title similarity
// below which a title counts as rewritten. 0.55 on rune-bigram Dice:
// a site appending/dropping a slogan or a section name stays above it,
// a page replaced by unrelated content falls well below.
const contentTitleSimilarityThreshold = 0.55

// contentObservation is what one server probe saw of the page itself,
// beyond the verdict: the extracted <title> (empty when the page had
// none or the body was never read), whether the body carried
// parking/for-sale markers, and whether the body was actually read
// (only then may title/parked conclusions be drawn — a HEAD-only or
// failed sniff must not clear or raise a flag).
type contentObservation struct {
	title    string
	parked   bool
	bodyRead bool
}

// contentState is the Links-row content-monitoring state.
type contentState struct {
	baseTitle    string
	baseFinalURL string
	lastTitle    string
	lastFinalURL string
	changedAt    string // isoTime text, "" when not flagged
	reason       string // admin-facing detail, "" when not flagged
}

// parkedPageMarkers are strong parking/for-sale phrases (lowercase,
// matched against the lowercased title + first body chunk). Deliberately
// phrase-level, not single words: a normal page mentioning 域名 or
// "for sale" in passing (a registrar's own site, a marketplace listing)
// must not flag. The known parking networks' boilerplate is included
// only in its distinctive long form.
var parkedPageMarkers = []string{
	"this domain is for sale",
	"domain is for sale",
	"buy this domain",
	"domain for sale",
	"parked domain",
	"domain parking",
	"this domain is parked",
	"the domain name is for sale",
	"inquire about this domain",
	"make an offer on this domain",
	"域名出售",
	"域名正在出售",
	"此域名出售",
	"该域名出售",
	"域名停放",
	"停放域名",
	"域名待售",
	"购买此域名",
	"此域名可购买",
	"该域名可购买",
	"域名转让",
}

// detectParkedPage reports whether the page title/body carries a
// parking marker.
func detectParkedPage(title, body string) bool {
	low := strings.ToLower(title + "\n" + body)
	for _, m := range parkedPageMarkers {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

var (
	// Dynamic title noise: dates/times and bare numbers (counters,
	// years, prices) change without the content changing.
	contentDateRe   = regexp.MustCompile(`\d{4}[-/年]\d{1,2}([-/月]\d{1,2}日?)?|\d{1,2}月\d{1,2}日|\d{1,2}:\d{2}(:\d{2})?`)
	contentNumberRe = regexp.MustCompile(`[0-9０-９]+([.,][0-9０-９]+)?[万亿kKmM%]?`)
)

// normalizeContentTitle strips dynamic noise (dates, numbers),
// punctuation and whitespace, and lowercases, so similarity compares
// the stable wording of two titles.
func normalizeContentTitle(s string) string {
	s = contentDateRe.ReplaceAllString(s, " ")
	s = contentNumberRe.ReplaceAllString(s, " ")
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// contentTitleSimilarity is the rune-bigram Dice coefficient of the
// two normalised titles (1 = identical wording). Containment counts
// as identical: "示例站" → "示例站 - 官方网站" is a suffix change, not
// a rewrite. Very short titles (<4 normalised runes) never flag on
// similarity alone — there is too little signal — and return 1.
func contentTitleSimilarity(a, b string) float64 {
	na, nb := normalizeContentTitle(a), normalizeContentTitle(b)
	if na == nb {
		return 1
	}
	ra, rb := []rune(na), []rune(nb)
	if len(ra) < 4 || len(rb) < 4 {
		return 1
	}
	if strings.Contains(na, nb) || strings.Contains(nb, na) {
		return 1
	}
	bigrams := func(r []rune) map[string]int {
		m := make(map[string]int, len(r))
		for i := 0; i+1 < len(r); i++ {
			m[string(r[i:i+2])]++
		}
		return m
	}
	ma, mb := bigrams(ra), bigrams(rb)
	inter := 0
	for g, n := range ma {
		if m := mb[g]; m < n {
			inter += m
		} else {
			inter += n
		}
	}
	return 2 * float64(inter) / float64(len(ra)-1+len(rb)-1)
}

// registrableDomain reduces a hostname to its registrable domain
// (example.com, widget.co.uk), honouring the two-label public suffix
// table. IPs and single labels return as-is (lowercased).
func registrableDomain(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimPrefix(host, "www.")
	labels := strings.Split(host, ".")
	if len(labels) <= 2 {
		return host
	}
	suffixLen := 1
	if secondaryPublicSuffixes[labels[len(labels)-2]+"."+labels[len(labels)-1]] {
		suffixLen = 2
	}
	if len(labels) <= suffixLen+1 {
		return host
	}
	return strings.Join(labels[len(labels)-suffixLen-1:], ".")
}

func urlRegistrableDomain(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return registrableDomain(u.Hostname())
}

// evaluateContentChange folds one probe observation into the stored
// state and returns the new state plus the history event text (""
// when nothing changed). linkURL is the row's own first URL, finalURL
// where the probe landed, obs the page observation (bodyRead=false
// when the body was never read: then only the landing-domain rule may
// fire, and only on a probe that got an HTTP response).
//
// Baseline rule: no baseline yet + a real observation (body read, or
// an HTTP landing URL) → the observation becomes the baseline, no
// alert. While flagged, the baseline stays frozen (so the reason
// keeps naming the original), last* tracks the newest observation,
// and changedAt keeps the first flag time. Drifting back to the
// baseline clears the flag automatically.
func evaluateContentChange(st contentState, linkURL, finalURL string, obs contentObservation, httpCode int, now string) (contentState, string) {
	finalURL = strings.TrimSpace(finalURL)
	observed := obs.bodyRead || (httpCode > 0 && finalURL != "")
	if !observed {
		return st, ""
	}
	if obs.bodyRead {
		st.lastTitle = obs.title
	}
	if finalURL != "" {
		st.lastFinalURL = finalURL
	}
	if st.baseFinalURL == "" && st.baseTitle == "" {
		// First observation: establish the baseline, never alert.
		st.baseTitle = st.lastTitle
		st.baseFinalURL = st.lastFinalURL
		return st, ""
	}

	var reasons []string
	// ① Title rewritten (only when both titles were actually read).
	if obs.bodyRead && st.baseTitle != "" && obs.title != "" &&
		contentTitleSimilarity(st.baseTitle, obs.title) < contentTitleSimilarityThreshold {
		reasons = append(reasons, "标题大改：「"+truncateRunes(st.baseTitle, 40)+"」→「"+truncateRunes(obs.title, 40)+"」")
	}
	// ② Landing domain moved: different from the link's own domain
	// (a link that always redirected elsewhere is not news once that
	// is the baseline) and different from the baseline landing domain.
	if finalURL != "" && httpCode > 0 {
		finalDom := urlRegistrableDomain(finalURL)
		baseDom := urlRegistrableDomain(st.baseFinalURL)
		linkDom := urlRegistrableDomain(linkURL)
		if finalDom != "" && baseDom != "" && finalDom != baseDom && finalDom != linkDom {
			reasons = append(reasons, "跳转到新域名："+baseDom+" → "+finalDom)
		}
	}
	// ③ Parking / for-sale page (only on a read body).
	if obs.bodyRead && obs.parked {
		reasons = append(reasons, "疑似域名停放/出售页")
	}

	if len(reasons) == 0 {
		if st.changedAt != "" && obs.bodyRead {
			// Drifted back to the baseline: clear the flag.
			st.changedAt = ""
			st.reason = ""
			return st, "内容恢复与基线一致，自动清除「内容已变」标记"
		}
		return st, ""
	}
	reason := strings.Join(reasons, "；")
	event := ""
	if st.changedAt == "" {
		st.changedAt = now
		event = "内容已变：" + reason
	} else if st.reason != reason {
		event = "内容已变（更新）：" + reason
	}
	st.reason = reason
	return st, event
}

// contentChangeConfirm promotes the latest observation to the
// baseline and clears the flag (the admin's 确认无误). With no
// observation on record the baseline is simply dropped, so the next
// probe re-baselines without alerting.
func contentChangeConfirm(st contentState) contentState {
	st.baseTitle = st.lastTitle
	st.baseFinalURL = st.lastFinalURL
	st.changedAt = ""
	st.reason = ""
	return st
}

// handleConfirmContentChange POST /api/admin/links/{id}/content-confirm
// — the admin确认无误 action: clear the 内容已变 flag and re-baseline
// on the latest observation. Idempotent: confirming an unflagged row
// still re-baselines (harmless) and reports changed=false.
func (a *App) handleConfirmContentChange(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusBadRequest, "链接 id 不合法")
		return
	}
	var st contentState
	var changedAtRaw any
	err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COALESCE("ContentBaseTitle",''), COALESCE("ContentBaseFinalUrl",''),
		COALESCE("ContentLastTitle",''), COALESCE("ContentLastFinalUrl",''), "ContentChangedAt", COALESCE("ContentChangeReason",'')
		FROM "Links" WHERE "Id" = ? AND "IsDeleted" = `+a.db.False()+` AND `+a.db.siteVisibleLinkCond(`"Links"`)), id).
		Scan(&st.baseTitle, &st.baseFinalURL, &st.lastTitle, &st.lastFinalURL, &changedAtRaw, &st.reason)
	if err != nil {
		writeErr(w, http.StatusNotFound, "链接不存在")
		return
	}
	if t := scanTime(changedAtRaw); !t.IsZero() {
		st.changedAt = isoTime(t)
	}
	wasChanged := st.changedAt != ""
	st = contentChangeConfirm(st)
	if _, err := a.db.sql.Exec(a.db.Rebind(`UPDATE "Links" SET "ContentBaseTitle" = ?, "ContentBaseFinalUrl" = ?,
		"ContentChangedAt" = NULL, "ContentChangeReason" = '' WHERE "Id" = ?`),
		st.baseTitle, st.baseFinalURL, id); err != nil {
		writeInternalErr(w, err)
		return
	}
	a.auditLog(r, auditLinkContentConfirm, "link", auditID(id), "确认内容变更无误，更新内容基线")
	writeOK(w, map[string]any{"ok": true, "changed": wasChanged})
}
