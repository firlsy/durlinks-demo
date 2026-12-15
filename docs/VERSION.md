# Versioning Policy

## Current version: v1.9.1

> v1.9.1: bookmark import + RSS/OPML; check history (90d) + audit log (180d, super-admin) + last-7-days hot list; memory point (admin-only one-liner, AI draft fills empty only); featured count badges/batch star/manual order; bookmarklet collect + URL-variant suspected-duplicate hints; manual-ok marking for probe-misjudged links; download thank-you local inference fallback; brand-colour UI refresh and link-table edit/more-menu redesign; medium/low review fixes (browser weak verdicts no longer auto-hide, MFA step-up password, per-row import skip report, deploy host-key pinning).

> v1.9.0: consolidation release since v1.8.35. Highlights: featured channel （精选） and click-statistics hot list; publishing-library whole-site show/hide with full isolation (dashboard, featured/hot, clicks, check tasks, selectors and ordinary export exclude site-hidden libraries, whole-site backup still includes them, statistics disclose hidden counts); check tasks freeze a target snapshot at submit time (progress counts only the task's own targets, duplicate same-scope submissions return the running task, server/browser sources no longer steal each other's targets); grey-link （失效自动隐藏） bulk recheck; empty-category detection and cleanup for groups/tags/platforms/link types under one counting rule (all undeleted links, including site-hidden libraries, hidden links and pending submissions; deletion rechecks atomically in one transaction); submission-review full-field editing; two-step MFA login page; new link-folder brand icon across public site, admin console, login and MFA; admin category-list scroll preservation and clear-selection fixes. Startup dictionary backfill now reads undeleted links only and built-in link types seed on first startup only, so deleted empty items no longer revive on restart.

> v1.8.35:
> ① The small icon in front of every link name is now the site's own favicon instead of the import-source letter badge. Saving a link (create or edit) resolves the icon in a background goroutine — the save request never waits for another site's HTTP response — and stores the result in the new `Links."IconUrl"` column (with `Links."IconAt"` as the last-attempt timestamp). Candidates come from the page's `<head>` (`<link rel="…icon…">`, vector and large sizes ranked first, `data:` URIs skipped) with `/favicon.ico` on the host the page actually landed on as the fallback.
> ② A candidate only counts when its bytes really are an image (PNG/JPEG/GIF/WebP/ICO/BMP magic, or `<svg` text): servers routinely answer 200 + an HTML error page for a missing `/favicon.ico`, and `image/png` for a 404 page, so a status-code check alone would store a broken image. Downloads are capped at 256 KiB, the page read at 384 KiB, and the whole resolution at 6 s.
> ③ Failure handling never blocks or degrades existing data: non-http(s)/host-less values (magnet, ed2k, thunder, `not-a-url`) are classified invalid without any network call; refused pages, missing icons and timeouts leave `IconUrl` empty and the list keeps rendering the original letter badge as the placeholder; a favicon that fails to load in the browser removes its `<img>` via `onerror`, revealing the same badge in the unchanged 26 px box. `img-src` in the CSP now allows `https:`/`http:` so the icon can be served by the site that owns it (scripts, frames and form posts stay same-origin).
> ④ Editing a link only re-resolves when the host changed (`sameSite`): the stale icon is cleared in the same UPDATE and refetched, while a title/summary-only edit keeps the icon and makes no request. The background write is keyed on `"Id"` **and** `"Url"`, so an answer for a URL the user already replaced is dropped instead of overwriting a newer icon.
> ⑤ Existing rows are back-filled on demand from 发布管理 → 补图标 (`POST /api/admin/link-icons/run`): selected rows only when something is checked, otherwise the 200 least recently attempted rows; 4 workers, progress through `GET /api/admin/link-icons/status`, cancellable. Already-iconed rows are skipped, and dead hosts rotate behind never-attempted ones via `IconAt`. A host-level cache (30 min, failures included) keeps a 7000-link library from hammering the same domain, and `GET /api/admin/link-icons?ids=` lets the list pick up icons resolved right after a save (the page polls a few times).
> ⑥ Links whose check failed (失效 / 异常 / 无法访问 / 超时) are greyed out (`tr.row-dead`, 浅灰底 + a "检测未通过" tooltip) so dead rows stop competing with working ones; 受限 (401/403) and 未检测 stay white because those usually open fine in a browser or were simply never probed. The status vocabulary lives in one place (`checkFailed`), shared by the template func `dead`.
> ⑦ Covered by `site_icon_test.go` (candidate ordering, non-web URL rejection, image-vs-HTML sniffing, page + `/favicon.ico` resolution, host cache, 6 s timeout, URL-keyed persistence, same-host detection, back-fill candidate selection) and an extended `checks_test.go` (dead-row rendering next to favicon markup without touching the existing row actions).

> v1.8.34:
> ① The task center gained 链接检测, a validity checker for published links with three triggers: manual (检测全部 / 检测选中 / 重检失败项 / single-row 检测, all background jobs with progress), scheduled (a one-minute scheduler starts a run when the configured 6/12/24/72/168-hour interval has elapsed; the interval is stored in `CheckSettings` and edited in the panel), and AI-assisted (on demand or automatically after a run, the model explains the likely cause and gives a fix suggestion). The default task-center view is grouped by publishing library: each group shows total/failed/unchecked counts, an anomaly-first 20-row preview and a link to that library's paginated rows, plus a library filter and cross-group selection. 发布管理 has the same single-row 检测 action and a dedicated 检测 badge/result column without changing the shared category-page row template.
> ② Results are stored on the link itself (`Links.CheckStatus/CheckHttp/CheckError/CheckLatency/CheckedAt/CheckAi/CheckAiAt`), so the table is one query and no extra table has to be joined. Statuses: 有效 `ok` (2xx), 失效 `broken` (404/410/other 4xx), 受限 `blocked` (401/403/451), 异常 `warn` (5xx/429/leftover 3xx), 超时 `timeout` (network deadline/408/504), 无法访问 `unreachable` (DNS/TLS/refused), 不支持 `unsupported` (malformed input and magnet/ed2k/thunder/ftp), 未检测 (empty).
> ③ Probes use HEAD first and fall back to a 2 KiB range GET only for 400/403/405/501 (many download hosts reject HEAD). They follow up to 5 redirects, are bounded to 12 s total per link and 6 concurrent workers, and run through the public-IP-only client so a private/intranet URL cannot be probed. Timeout, DNS/TLS/connect and redirect failures are not retried with GET; redirect failures retain the last HTTP code/final URL, response bodies are closed without a potentially blocking drain, and stored errors unwrap `url.Error` so credentials/query strings are not persisted.
> ④ Failure handling: the run keeps going row by row (one bad host never aborts the batch); a cancelled or crashed run leaves the rows checked so far untouched and reports it in the job status. Scheduled runs (not manual selections) notify through the configured DingTalk / email channels when failures are found, with counts plus up to 8 examples; manual runs only flash the result, since the admin is already looking at it.
> ⑤ AI analysis stores one "原因：…；建议：…" line per row (bounded to 20 rows per call), and is skipped for healthy links. The panel shows the analysis inline under the row.
> ⑥ Covered by `checks_test.go`: status and error mapping (including 408/504 and `net.Error` timeouts), invalid input without network access, HEAD/range-GET fallback, redirect success/loops without a duplicate GET, URL-secret scrubbing, candidate ordering, result persistence, settings/list filters, library grouping, the 发布管理 row action, and AI analysis persistence.

> v1.8.33:
> ① The submission ID is no longer the sequential `S000123`: each batch now gets `S{YYYYMMDD}` + 4 random digits (e.g. `S202612031842`), minted at submit time and stored in the new `Submissions."Code"` column, so the ID no longer reveals how many submissions the site receives. Codes are stable across views/notifications and carry a partial unique index (`WHERE "Code" <> ''`), so two batches cannot share one.
> ② Legacy batches are backfilled once on startup (`backfillSubmissionCodes`): the date part comes from their own `CreatedAt`, so an old submission still reads as submitted on its own day; a batch is written once and never regenerated, keeping IDs quoted in earlier notification messages valid. Rows the backfill could not reach fall back to the old `S%06d` format.
> ③ Code collisions are resolved before insert (`SELECT` check + up to 8 attempts) rather than by letting the unique index reject the INSERT: on PostgreSQL a rejected statement would abort the whole submit transaction.
> ④ The binary reports its version: `durlinks-server --version` prints `durlinks-server 1.8.33`, driven by the new `AppVersion` constant. The admin console footer badge now renders the same constant through a template func, so the two can no longer drift apart.
> ⑤ Covered by `submission_code_test.go`: the `S{YYYYMMDD}xxxx` shape, the random (non-sequential) tail, and the legacy fallback.

> v1.8.32:
> ① Recognition detects security-verification / anti-bot pages (Cloudflare "Just a moment…", "安全验证", captcha / WAF interstitials) and never feeds the challenge to the model as if it were the site's content. The page is dropped and the prompt asks the model to describe the site's purpose from its own knowledge; the row keeps the normal fields with `summaryFrom=ai`, so editing and import work unchanged.
> ② Even when the model still echoes the challenge wording, it is scrubbed before storing: a verification title falls back to the domain, a verification summary is dropped. `weakSummary` also treats verification phrases as non-informative, so such summaries trigger the existing fallbacks instead of being imported.
> ③ The no-LLM task path skips verification pages too, keeping the domain title instead of "安全验证".
> ④ Covered by `site_verification_test.go`: detection (including the article-mentions-Cloudflare false-positive guard), AI-knowledge fallback, wording scrub, and the no-LLM path.
> ⑤ 投稿管理 layout fix: `.sub-grid` was shared between the stats cards (`display:grid`) and the submission-batch / IP-stats tables, so the grid display turned each `<table>` into a grid container — the 内容 column collapsed to one character wide and URLs rendered vertically. The tables now use their own `.sub-batch` class (`display:table` + `table-layout:fixed`); the stats cards are untouched.


> v1.8.31:
> ① The task center can dispatch its own recognition tasks: a 下发导入任务 dialog takes the pasted links plus a target library (defaulting to the default publish library) and returns immediately, so tasks no longer have to start from the 发布管理 import dialog.
> ② A finished task now has a row-level 导入 button that imports its stored rows into the selected library directly — the preview (still available for editing) is no longer a mandatory step. Already-imported tasks show 导入 disabled.
> ③ Each task row has a checkbox (only ready/failed tasks are selectable, running and imported ones are disabled) with a select-all header and a 批量导入 bar; `POST /api/admin/import/tasks/batch-import` imports the selected tasks into their own libraries in one call and reports imported / skipped / ignored counts.
> ④ Row import and batch import share one code path (`importTaskRows`): per-row SAVEPOINT, URL dedupe inside the target library, `ImportSource=AI`, and the task is marked 已导入 with its result message.

> v1.8.30:
> ① Recognition reads the page's own source first — `<title>`, `meta description`, `og:title/description/site_name`, keywords and the first `<h1>` (GBK/GB18030 pages decoded) — and injects it into the prompt. A pasted bare domain such as `https://www.kuakeq.com` now produces the real title and summary instead of an empty row; when the model fails or answers "无法确认", the page description is used verbatim (`summaryFrom=page`). The fetch is SSRF-hardened (public IPs only, http+https, 512KB cap, 6 s budget, 20-minute cache) and never blocks the flow on failure.
> ② Recognition is now a background task. `ImportTasks` persists the pasted text first, then recognizes with 4 workers while writing progress per row, so closing the browser loses nothing. New Task Center view (sidebar, right under 发布管理, with an open-task badge) lists tasks and lets the admin preview, edit, re-recognize, delete, or import each one into any library.
> ③ A task's default library is the one the import was started from (the all-libraries view falls back to the default library), and it can be changed per task from the list or the preview.
> ④ The preview reuses the 新建链接 draft editor (`draftRowHTML` + `addLinkDraft`) rather than a read-only view: titles, summaries, tags, netdisk codes and sub-links are editable before import, and imports go through the Excel import path (per-row SAVEPOINT, URL dedupe, `ImportSource=AI`).
> ⑤ The AI-接入 tab now submits a task instead of blocking on a synchronous recognition; the old in-modal preview and its double-recognition cache are gone.

> v1.8.29:
> ① GitHub links are recognized reliably: the repository About is fetched before recognition (`api.github.com`, HTML `meta description` fallback when the API is rate-limited, 30-minute cache, failure backoff and a 10-minute gate after a 403), injected into the recognition / enrichment prompts, and used verbatim as the summary whenever the model fails, returns nothing or answers "cannot confirm". GitHub enrichment now works even with no LLM configured.
> ② `DURLINKS_GITHUB_TOKEN` optionally raises the GitHub API limit from 60 to 5000 requests/hour.
> ③ Failed recognition states the cause instead of a bare "识别失败": each row carries a reason — model timeout, unreachable host, bad key (401/403), rate limit (429), insufficient quota, upstream 5xx, empty output, or output that is not valid JSON. Gateway errors no longer vanish: a proxy answering 502/504 with an HTML page used to be parsed into `{}` and shown as a bare failure; the status line is now surfaced ("HTTP 504 网关超时…").
> ④ A GitHub row keeps the repository name and About even when the model fails, and each line's recognition is bounded to 25 s (below the front proxy's ~30 s read timeout) so the reason reaches the browser instead of the proxy cutting the answer first. The reason is also logged server-side with the row context.
> ⑤ The edit dialog's "link type" is an editable dropdown again (it was a native `<select>` that silently rewrote unknown values to 普通网址): choose an existing form or type a new one, same as group / platform / tags. Draft rows in new-link and import preview use the same control.
> ⑥ Link type / group / platform values typed in the form are written into the option dictionaries in the same transaction, so new options appear in every dropdown immediately instead of after a restart; legacy comma-joined rows such as "音乐,歌单" are split on startup.
> ⑦ Multi-select fields keep a visible "继续添加…" hint after the first chip and always reopen their menu on click, so the control no longer looks like read-only text.
> ⑧ Post-v1.8.28 review fixes folded in: saved LLM keys are bound to their original scheme+host, disabling MFA requires both password and TOTP, the saved retry policy is actually applied with backoff and `Retry-After`, SQLite database/WAL files are owner-only, LLM dials are pinned to the validated IP against DNS rebinding, and soft-deleted pending submissions no longer freeze their batch.

| Version | Content |
|---|---|
| v1.8.34 | task center 链接检测 grouped by publishing library: manual (single/batch/all/failed, also from 发布管理 row actions) + configurable scheduled checks + AI cause/fix analysis; hardened HEAD/range-GET, timeout and redirect handling; scheduled runs notify DingTalk/email on failures |
| v1.8.33 | submission ID is `S{YYYYMMDD}` + 4 random digits (stored in `Submissions."Code"`, partial unique index, legacy rows backfilled from `CreatedAt`); `--version` flag and a single `AppVersion` constant shared with the console badge |
| v1.8.32 | security-verification pages detected & dropped; model answers from site knowledge (summaryFrom=ai); verification wording scrubbed before storing; no-LLM path keeps domain title; 投稿管理 tables fixed (stats-card `display:grid` collision → tables use `.sub-batch`) |
| v1.8.31 | task center can dispatch tasks (default library); row-level 导入 without preview; checkbox + batch import with sel/ignored counts |
| v1.8.30 | page-source-first recognition (title/description/og/keywords, GBK decoded) with page summary fallback; recognition moved to background tasks with a Task Center (preview / edit / retry / delete / import to any library); preview reuses the 新建链接 editor; task defaults to the library the import started from |
| v1.8.29 | GitHub About drives AI summaries and works without an LLM; recognition failures report the real cause (timeout / DNS / auth / 429 / quota / 5xx / bad JSON / HTTP 502-504) with a 25 s per-line budget; editable link-type dropdown; typed categories backfilled into dictionaries on save; multi-select keeps an add hint |
| v1.8.27 | 19 local commits merged into one release: multi-row entry + category management / library redesign / batch submissions & IP rules / DingTalk & email notifications / public-network hardening / three review rounds & Major fixes closed |
| v1.8.26 | Public & admin sites moved to Go server rendering; binary/Docker/Windows/fnOS FPK deployment docs & build scripts completed; repository cleaned and history rebuilt |
| v1.8.25 | Import dialog no longer replays the last completion notice (only running jobs continue); removed the "e.g. 80k rows" example |
| v1.8.24 | New-link draft area gained column headers, column-aligned with inputs, sticky on scroll |
| v1.8.23 | New link single-row layout + pickable/new categories + link-type dropdown & category management + netdisk conditional fields |
| v1.8.22 | New-link form aligned with import template + multi-line remark |
| v1.8.21 | Dialogs no longer close on overlay click, preventing accidental loss of input |
| v1.8.20 | Group/platform/tag multi-select + platform combo names split & normalized + tag deletion auto-unlinks + multi-value filters |
| v1.8.19 | Publish table gained summary column + source badges simplified to AI/manual |
| v1.8.18 | Publish link table header gained select-all/deselect-all checkbox |
| v1.8.17 | Category management moved to publish-management-style master-detail layout (left category cards + right table), batch delete kept |
| v1.8.16 | Category management checkboxes + cross-card batch delete (auto-skips items used by links) |
| v1.8.15 | Admin category management + multi-row link entry + public multi-value filters + Platforms dictionary table migration |
| v1.8.14 | Card line order adjusted: link right after name, source badge moved to end of each row right-aligned (left-aligned on mobile) |
| v1.8.13 | Link editing moved to dialog + actions column header + inline buttons equal width |
| v1.8.12 | Frontend dropped sidebar/About spacer + dlink one-per-row (second line summary) + library pre/post-switch filtering + mobile card layout compatibility |
| v1.8.11 | Link dedupe (preview + execute, keep earliest) + import auto-skips duplicate URLs + library card channel badges clickable to toggle |
| v1.8.10 | Sidebar collapse handle moved inside the border (no longer straddling the divider) + batch AI enrich bar moved back above the table |
| v1.8.9 | Removed input-box borders on the link table's name/link columns, restoring plain text |
| v1.8.8 | Unified the two collapse handle styles (fixed library handle overridden by panel>button) + batch AI enrich bar moved below the table |
| v1.8.7 | Collapse handle arrows enlarged and embedded within their own columns (no longer straddling boundaries) |
| v1.8.6 | Left function menu collapsible (narrow strip keeps icons) + link management column collapsing removed (links page always shows) |
| v1.8.5 | Publish management columns collapsible + link table gained URL column/balanced widths + left column narrowed |
| v1.8.4 | Data export zip (password verified) + LLM check message stays in the dialog |
| v1.8.3 | OpenAI Responses protocol + configurable retry policy/count/error types |
| v1.8.2 | Fetch available models (/models across three protocols), one-click add to the model list |
| v1.8.1 | Function route suffixes (bookmarkable/refreshable/direct), unknown suffix falls back to dashboard |
| v1.8.0 | Brand renamed durlinks-demo; large-sheet Excel background import (streaming parsing); import progress/cancel |
| v1.7.2 | Library deletion now confirmed by "password only" (MFA accounts no longer need an OTP) |
| v1.7.1 | Library deletion password double-confirm; import merged into libraries (import into current library); fixed Excel re-import hitting the tag unique index |
| v1.7.0 | Library middle-column layout; multi-site multi-model (3 protocols + custom model list + current model switch + local direct connection) |
| v1.6.5 | Batch AI enrich background jobs (concurrency/throttling/progress/cancel), enrich-result Excel export closed loop |
| v1.6.4 | Console skeleton screens, login form flash removed, library card UI redesign, CSS no-cache |
| v1.6.2 | Cross-library link copy/move; fixed SchemaUpgrader startup crash from column-existence case sensitivity |
| v1.6.0 | Multiple publish libraries + web/client channel visibility |
| v1.5.5 | LLM test connection |
| v1.5.4 | Account settings (MFA/password change) + review hardening |

## Version number rules

| Type | Rule | Example |
|---|---|---|
| **Small change / bug fix** | Patch number `x` increments | 1.7.0 → 1.7.1 |
| **Major change** | Minor version increments, patch resets to zero | 1.6.x → 1.7.0 |
| **Major refactor** | Major version increments | 1.x → 2.0.0 |

Principle: **only major changes bump the minor version**; day-to-day fixes increment within `v1.7.x`.

## Where the version number lives

- `README.md` title and version notes
- `docs/VERSION.md` — this document's "current version" and version history
- Docker image tag (e.g. `durlinks-demo:v1.8.26`)

The Go server embeds frontend assets via `go:embed`. Asset URLs carry a content hash computed at startup (`admin.css?v={{ .AssetCSS }}`, `admin.js?v={{ .AssetJS }}`), so rebuilding is enough to bust caches; there is no manual version number to bump.

## Version-bump checklist

1. Update `README.md` title and version notes
2. If the frontend changed, just rebuild: the embedded asset hash changes automatically
3. Update this document's "current version" and version history
4. `go vet ./...` + `bash deploy/go/build-local.sh` to rebuild (frontend assets rely on embed; without recompiling they don't take effect)
5. Restart the service; for Docker, build a new-tag image and recreate the container
