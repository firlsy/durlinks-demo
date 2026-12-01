# Versioning Policy

## Current version: v1.8.29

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
