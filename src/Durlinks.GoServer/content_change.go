package main

// Link content-change monitoring (queue round 2, 3A): a server probe
// that reaches the page also records the page <title> and the final
// landing URL (after redirects). The first successful observation
// becomes the baseline and never alerts; the title and landing-domain
// baselines are established independently, so a half-built baseline
// (domain seen, title not yet — or the reverse) is completed by the
// first later trustworthy observation of the missing field on a
// clean round (no drift in another dimension, no standing flag),
// also without alerting. Only trustworthy observations count: a trusted
// body read (2xx, non-challenge, same landing — see fetchCheckPage)
// for title/parking, and a 2xx landing for the domain. Error pages
// and challenge walls neither build a baseline nor feed a judgement.
// Later observations are compared against the baseline and three
// kinds of drift flag the row as 「内容已变」 for the admin (never
// shown publicly):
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
	"net"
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
// none), whether the body carried parking/for-sale markers, and
// whether a trusted body was read. bodyRead is the trust bit, set by
// fetchCheckPage only for a 2xx, non-challenge body whose GET landing
// matches the probe landing; only then may title/parked conclusions
// be drawn — a HEAD-only probe, a failed sniff, an error page or a
// challenge wall must not build a baseline, raise a flag, or clear
// one. Callers constructing an observation by hand (tests) assert
// that trust by setting bodyRead. challenge marks a bot-challenge
// body: the whole probe is then untrusted for content purposes,
// landing domain included, however 2xx the status was.
type contentObservation struct {
	title     string
	parked    bool
	bodyRead  bool
	challenge bool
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
// table. IPs and single labels return as-is (lowercased): an IPv4
// address is four numeric labels, and treating its last two as a
// domain ("192.168.1.1" → "1.1") would equate unrelated hosts and
// invent domain moves between addresses that merely share a tail.
// A trailing dot (the DNS root label, "example.com.") is stripped
// first, so the dotted and undotted spellings of one host agree.
func registrableDomain(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimSuffix(host, ".")
	if net.ParseIP(host) != nil {
		return host
	}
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

// validUTF8Text makes s safe for a PostgreSQL TEXT column: valid
// UTF-8 and no NUL bytes. Content-monitoring text (titles, landing
// URLs, reasons) and the verdict text columns (Err, FinalURL,
// PageTitle, the history probe URL) all land in TEXT columns; on
// PostgreSQL a single invalid sequence — an undecoded GBK title is
// the classic source — or a single \x00 (valid UTF-8, so ToValidUTF8
// alone lets it through; a binary-ish error string or a page title
// carrying one is enough) aborts the whole verdict transaction.
// This is the one sanitiser every such write goes through.
func validUTF8Text(s string) string {
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "")
	}
	return strings.ToValidUTF8(s, "�")
}

// evaluateContentChange folds one probe observation into the stored
// state and returns the new state plus the history event text (""
// when nothing changed). linkURL is the row's own first URL, finalURL
// where the probe landed, obs the page observation, httpCode the
// probe's HTTP status.
//
// Trust rules: title/parking conclusions need obs.bodyRead (a trusted
// body — 2xx, non-challenge, same landing; fetchCheckPage is the
// gatekeeper), and the landing domain is only observed on a 2xx
// probe. A non-2xx landing (error page, login wall, challenge) thus
// neither builds the domain baseline nor feeds the domain judgement,
// and never overwrites lastFinalURL; likewise an untrusted body
// never touches lastTitle. With neither observation the state is
// returned untouched.
//
// Baseline rule, per field: an empty title baseline is filled by the
// first trusted non-empty title, and an empty domain baseline by the
// first 2xx landing, each without alerting on that field — a
// half-built baseline (a non-HTML 200 built only the domain side; a
// title read on a probe whose landing was not 2xx built only the
// title side) no longer disables the missing half forever. But
// completion only happens on a clean round: judgement runs against
// the pre-existing baseline first, and when another dimension has
// drifted this round (or the page is parked, or a flag is standing)
// the missing field is NOT filled from this observation — the page
// that just jumped to a new domain must not donate its (possibly
// hijacked) title as the title baseline. A later clean round fills
// it. The very first observation of all still never alerts, even a
// parked page: there is nothing to have drifted from. While
// flagged, the baseline stays frozen (so the reason keeps naming
// the original), last* tracks the newest trustworthy observation,
// and changedAt keeps the first flag time.
//
// Auto-clear needs positive evidence per flagged dimension, not
// merely the absence of a new reason: a title flag needs a trusted
// non-empty title similar to the baseline, a domain flag needs the
// landing domain back at the baseline domain, a parking flag needs
// a trusted body with no parking markers — and a multi-dimension
// flag needs every dimension recovered. Evidence in one dimension
// never clears another: the domain drifting back says nothing
// about a rewritten title. A trusted body whose title came back
// empty ("didn't read a title") is missing evidence, not recovery.
func evaluateContentChange(st contentState, linkURL, finalURL string, obs contentObservation, httpCode int, now string) (contentState, string) {
	finalURL = validUTF8Text(strings.TrimSpace(finalURL))
	obs.title = validUTF8Text(obs.title)
	st.baseTitle = validUTF8Text(st.baseTitle)
	st.baseFinalURL = validUTF8Text(st.baseFinalURL)
	st.lastTitle = validUTF8Text(st.lastTitle)
	st.lastFinalURL = validUTF8Text(st.lastFinalURL)
	st.reason = validUTF8Text(st.reason)

	if obs.challenge {
		// A challenge wall is not the linked page: no baseline (title
		// or domain), no judgement, no last* overwrite, no clear.
		return st, ""
	}
	titleObs := obs.bodyRead
	domainObs := finalURL != "" && httpCode >= 200 && httpCode < 300
	if !titleObs && !domainObs {
		return st, ""
	}
	if titleObs {
		st.lastTitle = obs.title
	}
	if domainObs {
		st.lastFinalURL = finalURL
	}
	hadBaseline := st.baseTitle != "" || st.baseFinalURL != ""
	// fillBaseline completes whichever half of a half-built baseline
	// this observation can supply (see the doc comment for when it
	// may run).
	fillBaseline := func() {
		if st.baseTitle == "" && titleObs && obs.title != "" {
			st.baseTitle = obs.title
		}
		if st.baseFinalURL == "" && domainObs {
			st.baseFinalURL = finalURL
		}
	}
	if !hadBaseline && st.changedAt == "" {
		// First observation: establish the baseline, never alert.
		fillBaseline()
		return st, ""
	}

	// Judgement and clear evidence run against the pre-existing
	// baseline only. A field filled this round must neither alert
	// against itself nor count as recovery evidence — and on a
	// drifted round it is not filled at all (below).
	finalDom := urlRegistrableDomain(finalURL)
	baseDom := urlRegistrableDomain(st.baseFinalURL)
	linkDom := urlRegistrableDomain(linkURL)

	var reasons []string
	// ① Title rewritten (only when both titles were actually read).
	if titleObs && st.baseTitle != "" && obs.title != "" &&
		contentTitleSimilarity(st.baseTitle, obs.title) < contentTitleSimilarityThreshold {
		reasons = append(reasons, "标题大改：「"+truncateRunes(st.baseTitle, 40)+"」→「"+truncateRunes(obs.title, 40)+"」")
	}
	// ② Landing domain moved: different from the link's own domain
	// (a link that always redirected elsewhere is not news once that
	// is the baseline) and different from the baseline landing domain.
	if domainObs && finalDom != "" && baseDom != "" && finalDom != baseDom && finalDom != linkDom {
		reasons = append(reasons, "跳转到新域名："+baseDom+" → "+finalDom)
	}
	// ③ Parking / for-sale page (only on a trusted body).
	if titleObs && obs.parked {
		reasons = append(reasons, "疑似域名停放/出售页")
	}

	if len(reasons) == 0 {
		if st.changedAt != "" {
			// Per-dimension recovery evidence (see the doc
			// comment): every flagged dimension must show its own
			// positive evidence this round. No baseline completion
			// while a flag stands — not even on the clearing
			// round; the next clean round fills the missing half.
			flagTitle, flagDomain, flagParked := flaggedContentDimensions(st.reason)
			positiveTitle := titleObs && obs.title != "" && st.baseTitle != "" &&
				contentTitleSimilarity(st.baseTitle, obs.title) >= contentTitleSimilarityThreshold
			positiveDomain := domainObs && baseDom != "" && finalDom == baseDom
			positiveParked := titleObs && !obs.parked
			if (flagTitle || flagDomain || flagParked) &&
				(!flagTitle || positiveTitle) &&
				(!flagDomain || positiveDomain) &&
				(!flagParked || positiveParked) {
				st.changedAt = ""
				st.reason = ""
				return st, "内容恢复与基线一致，自动清除「内容已变」标记"
			}
			return st, ""
		}
		// Clean, unflagged round: complete a half-built baseline.
		fillBaseline()
		return st, ""
	}
	// Drift this round: the missing baseline half stays missing.
	// Filling it from a drifted/parked page would poison the
	// baseline with the very content being flagged.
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

// flaggedContentDimensions reports which drift dimensions a stored
// flag reason names, so auto-clear can demand recovery evidence in
// exactly those dimensions. The reason text is the only record of
// what flagged (no per-dimension columns); its three phrases are
// written by evaluateContentChange itself. A reason naming none of
// them (legacy or hand-edited) reports all false, and such a flag
// never auto-clears — the admin's 确认无误 remains.
func flaggedContentDimensions(reason string) (title, domain, parked bool) {
	title = strings.Contains(reason, "标题大改")
	domain = strings.Contains(reason, "跳转到新域名")
	parked = strings.Contains(reason, "停放")
	return title, domain, parked
}

// contentChangeConfirm promotes the latest observation to the
// baseline and clears the flag (the admin's 确认无误). With no
// observation on record the baseline is simply dropped, so the next
// probe re-baselines without alerting.
func contentChangeConfirm(st contentState) contentState {
	st.baseTitle = validUTF8Text(st.lastTitle)
	st.baseFinalURL = validUTF8Text(st.lastFinalURL)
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
