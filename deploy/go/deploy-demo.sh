#!/usr/bin/env bash
# One-command demo deployment with a pre-deploy gate (roadmap id3).
#
# What it does, in order:
#   1. Blacklist guard: refuse anything pointing at the OTHER project
#      (durlinks / /opt/durlinks/app). Demo only ever touches
#      /opt/durlinks-demo + the durlinks-demo service.
#   2. Pre-deploy gate (same commands as .github/workflows/ci.yml, id2):
#      gofmt -l must be empty, go vet clean, go test ./... green.
#      Any failure stops here: nothing is built, nothing is deployed.
#   3. Build: deploy/go/build-linux.sh <arch> (cross-compile, embed included).
#   4. Asset versions (id4 layer 1): print the SHA1-first-10 of the four
#      embedded frontend files, so the operator can compare them with what
#      the server serves after the deploy.
#   5. Deploy: deploy/go/remote_deploy.py (SFTP upload, sha check, atomic
#      replace, restart, health checks, auto-rollback on failure).
#   6. Post-deploy check (skipped with --dry-run): deploy/go/post_deploy_check.py
#      verifies, over SSH, that the running binary reports the version in
#      docs/VERSION.md and that the served admin/user assets byte-match the
#      files just built. A failure here exits non-zero and prints the manual
#      rollback commands; it does NOT roll back by itself (rollback needs a
#      human to confirm the backup and whether the DB was migrated).
#
# Usage (from the repo root):
#   bash deploy/go/deploy-demo.sh [amd64|arm64|386] [--dry-run] [--force]
#       [--env-file PATH] [--feature-string STR]
#
#   --env-file defaults to <repo>/secrets.env. The file is NOT in the repo
#   (git-ignored); it holds SERVER_HOST / SERVER_SSH_PORT / SERVER_USER /
#   SERVER_PASSWORD. Pass --env-file with the real path when it lives
#   elsewhere. The password is never printed.
#   --feature-string is a string only the new build contains (e.g. a new
#   admin.js identifier); the post-deploy check greps the served admin.js
#   for it and fails when the count is 0.
#
# Environment overrides: GO (go binary, default go), GOPROXY (default
# https://goproxy.cn,direct when unset), DEPLOY_PY (python with paramiko,
# default python3), PUBLIC_URL (public smoke-check URL; falls back to a
# PUBLIC_URL= line in the env file — the real demo address is never
# hard-coded in this script).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ARCH="amd64"
DRY_RUN=""
FORCE=""
ENV_FILE="$ROOT/secrets.env"
FEATURE_STRING=""

# --- argument parsing -------------------------------------------------------
while [ $# -gt 0 ]; do
    case "$1" in
        amd64|arm64|386) ARCH="$1"; shift ;;
        --dry-run) DRY_RUN="--dry-run"; shift ;;
        --force) FORCE="--force"; shift ;;
        --env-file)
            if [ $# -lt 2 ]; then echo "error: --env-file needs a value" >&2; exit 2; fi
            ENV_FILE="$2"; shift 2 ;;
        --env-file=*) ENV_FILE="${1#--env-file=}"; shift ;;
        --feature-string)
            if [ $# -lt 2 ]; then echo "error: --feature-string needs a value" >&2; exit 2; fi
            FEATURE_STRING="$2"; shift 2 ;;
        --feature-string=*) FEATURE_STRING="${1#--feature-string=}"; shift ;;
        *) echo "unknown argument: $1" >&2; exit 2 ;;
    esac
done

# --- 1. blacklist guard: never the other project ----------------------------
for arg in "$ARCH" "$ENV_FILE" "$FEATURE_STRING"; do
    case "$arg" in
        *"/opt/durlinks/app"*|*"durlinks.service"*)
            echo "REFUSED: '$arg' points at the other project (durlinks / /opt/durlinks/app)." >&2
            echo "Demo deploys only ever touch /opt/durlinks-demo + durlinks-demo.service." >&2
            exit 2
            ;;
    esac
done

if [ ! -f "$ENV_FILE" ]; then
    echo "env file not found: $ENV_FILE" >&2
    echo "Pass --env-file with the path to secrets.env (SERVER_HOST / SERVER_USER / SERVER_PASSWORD)." >&2
    echo "That file is never committed to the repo." >&2
    exit 2
fi

# Public smoke-check URL: environment first, then the env file. Validated
# up front so a missing value fails before anything is built or deployed.
if [ -z "${PUBLIC_URL:-}" ]; then
    PUBLIC_URL="$(grep -E '^PUBLIC_URL=' "$ENV_FILE" | tail -n 1 | cut -d= -f2- | tr -d '\r' | sed -e 's/^"//' -e 's/"$//' -e "s/^'//" -e "s/'$//" || true)"
fi
if [ -z "${PUBLIC_URL:-}" ]; then
    echo "error: PUBLIC_URL is not set." >&2
    echo "Set it in the environment (PUBLIC_URL=https://example.invalid/ bash deploy/go/deploy-demo.sh ...) or add a PUBLIC_URL= line to $ENV_FILE." >&2
    exit 2
fi

GO_BIN="${GO:-go}"
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
PY_BIN="${DEPLOY_PY:-python3}"
BIN="$ROOT/dist/durlinks-server-linux-$ARCH"
GO_DIR="$ROOT/src/Durlinks.GoServer"

echo "==> deploy-demo: arch=$ARCH dry-run=${DRY_RUN:-no} go=$("$GO_BIN" version) GOPROXY=$GOPROXY"

# --- 2. pre-deploy gate ------------------------------------------------------
echo "==> Gate 1/3: gofmt -l (must be empty)"
cd "$GO_DIR"
# Read-only check only: never run `go fmt` here, it would rewrite files.
GOFMT_BIN="$(dirname "$GO_BIN")/gofmt"
if [ ! -x "$GOFMT_BIN" ]; then GOFMT_BIN="gofmt"; fi
UNFORMATTED="$("$GOFMT_BIN" -l .)"
if [ -n "$UNFORMATTED" ]; then
    echo "gofmt -l is not empty; run gofmt -w on these files first:" >&2
    echo "$UNFORMATTED" >&2
    exit 1
fi
echo "    gofmt clean"

echo "==> Gate 2/3: go vet ./..."
"$GO_BIN" vet ./...
echo "    vet clean"

echo "==> Gate 3/3: go test ./... -count=1"
"$GO_BIN" test ./... -count=1
echo "    tests green"

# --- 3. build -----------------------------------------------------------------
echo "==> Building linux/$ARCH"
bash "$ROOT/deploy/go/build-linux.sh" "$ARCH"

# --- 4. asset versions (id4 layer 1) ------------------------------------------
sha10() {
    local file="$1"
    if command -v sha1sum >/dev/null 2>&1; then
        sha1sum "$file" | cut -c1-10
    else
        shasum -a 1 "$file" | cut -c1-10
    fi
}
ADMIN_CSS_H="$(sha10 "$GO_DIR/webadmin/static/admin.css")"
ADMIN_V2_H="$(sha10 "$GO_DIR/webadmin/static/admin.v2.css")"
ADMIN_JS_H="$(sha10 "$GO_DIR/webadmin/static/admin.js")"
APP_CSS_H="$(sha10 "$GO_DIR/web/static/css/app.css")"
# The served admin.css?v= is the concatenation of the two CSS hashes
# (webadmin.go assetVersion), the JS and app.css ?v= are single hashes.
ADMIN_CSS_V="${ADMIN_CSS_H}${ADMIN_V2_H}"
echo "assets: admin.css?v=$ADMIN_CSS_V admin.js?v=$ADMIN_JS_H app.css?v=$APP_CSS_H"
echo "        (admin.css is admin.css hash + admin.v2.css hash, per webadmin.go assetVersion)"

# --- 5. deploy ------------------------------------------------------------------
echo "==> Deploying via remote_deploy.py (backup + atomic replace + health checks)"
# shellcheck disable=SC2086
"$PY_BIN" "$ROOT/deploy/go/remote_deploy.py" \
    --binary "$BIN" \
    --env-file "$ENV_FILE" \
    --remote-dir /opt/durlinks-demo \
    --service durlinks-demo \
    --health http://127.0.0.1:8789/ \
    --health http://127.0.0.1:8788/ \
    $DRY_RUN $FORCE

if [ -n "$DRY_RUN" ]; then
    echo "==> Dry run done: nothing uploaded, nothing restarted, no post-deploy check."
    exit 0
fi

# --- 6. post-deploy check --------------------------------------------------------
# The version check is mandatory: if VERSION.md no longer has the expected
# header line, fail loudly instead of silently skipping the check.
EXPECTED_VERSION="$(grep -m1 '^## Current version:' "$ROOT/docs/VERSION.md" | sed 's/^## Current version: *v//')"
if [ -z "$EXPECTED_VERSION" ]; then
    echo "cannot parse a version from $ROOT/docs/VERSION.md (expected a '## Current version: vX.Y.Z' line); refusing to deploy without the version check." >&2
    exit 2
fi
CHECK_ARGS=(
    --env-file "$ENV_FILE"
    --admin-css "$ADMIN_CSS_H"
    --admin-v2-css "$ADMIN_V2_H"
    --admin-js "$ADMIN_JS_H"
    --app-css "$APP_CSS_H"
    --expected-version "$EXPECTED_VERSION"
)
if [ -n "$FEATURE_STRING" ]; then
    CHECK_ARGS+=(--feature-string "$FEATURE_STRING")
fi
"$PY_BIN" "$ROOT/deploy/go/post_deploy_check.py" "${CHECK_ARGS[@]}"

# --- public smoke check (informational only; never fails the deploy) ------------
PUBLIC_CODE="$(curl -s -o /dev/null -w '%{http_code}' --max-time 30 "$PUBLIC_URL" || echo "000")"
if [ "$PUBLIC_CODE" = "200" ]; then
    echo "==> Public URL $PUBLIC_URL -> 200"
else
    echo "WARNING: public URL $PUBLIC_URL -> $PUBLIC_CODE (server-side checks passed; the public path may be down for an unrelated reason — check the tunnel/DNS separately)." >&2
fi

echo "==> deploy-demo done."
