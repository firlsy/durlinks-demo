# Versioning Policy

## Current version: v1.8.28

> v1.8.28: the full afternoon batch (previously split across v1.8.29–v1.8.51) squashed into one formal release.
> ① AI import accepts only real links (http/https/ftp/magnet/ed2k/thunder) - plain text lines are skipped before the model sees them; the preview result is reused on import so each line costs one call, and Import is disabled while recognition runs.
> ② Paste import no longer hangs: a scope bug left the button stuck on "Importing", and the URL kept `libnew`/`libedit` so forms reopened after save - both fixed, with the sidebar scrolling to the form / affected card.
> ③ Publish libraries: new "Publish library" column in the link table; under the "All libraries" view imports target the default library by name; "Manage libraries" modal hosts ordering, inline rename, web/client switches, delete and a create button; the sidebar is a single compact row per library; collapsed panels hide content via CSS.
> ④ Category management rebuilt: categories become a horizontal chip row, two-column layout (options left, links right), the option column collapses to a 34px strip, and search / create sit in the panel title instead of the top-right.
> ⑤ The links table is extracted into shared template definitions (`linksTableHead` / `linkRows`) so publish management and the category page render the same code.
> ⑥ Link type "官网/普通网址" renamed to "普通网址" with an idempotent startup migration (links moved, legacy row merged).
> ⑦ Cache busting is automatic: admin.css / admin.js URLs carry content hashes, so a stale cache can never mask an edit again.
> ⑧ All fold toggles share one implementation (`toggleFold()` + `data-fold`) and flip in place via `replaceState` - no reload.

| Version | Content |
|---|---|
| v1.8.28 | Afternoon batch squashed into one release: link-only AI import + preview reuse; publish-library column, explicit import target and manage-libraries modal; category page redesign (chip row, two columns, collapsible options, shared links table); 官网/普通网址 → 普通网址 with auto migration; content-hash cache busting; unified reload-free fold toggles |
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

The Go server embeds frontend assets via `go:embed`; the cache fingerprints for templates / CSS / JS live in `webadmin/templates/admin.html` (`admin.css?v=N`, `admin.js?v=N`).

## Version-bump checklist

1. Update `README.md` title and version notes
2. If the frontend changed, bump `admin.css?v=N` / `admin.js?v=N` in `admin.html` to break caches
3. Update this document's "current version" and version history
4. `go vet ./...` + `bash deploy/go/build-local.sh` to rebuild (frontend assets rely on embed; without recompiling they don't take effect)
5. Restart the service; for Docker, build a new-tag image and recreate the container
