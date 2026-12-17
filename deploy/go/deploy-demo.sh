#!/usr/bin/env bash
# One-command demo deployment with a pre-deploy gate (roadmap id3).
#
# What it does, in order:
#   1. Blacklist guard: refuse anything pointing at the OTHER project
#      (durlinks / /opt/durlinks/app). Demo only ever touches
#      /opt/durlinks-demo + the durlinks-demo service.
#   2. SSH trust-anchor preflight (remote_deploy.py --preflight-host-key):
#      a pinned SERVER_HOST_KEY_SHA256 or a known_hosts entry for the
#      target host must exist. Checked BEFORE the gate so a missing
#      anchor fails in seconds with the first-trust steps, not after
#      the full test run. No connection is made.
#   3. Pre-deploy gate (same commands as .github/workflows/ci.yml, id2):
#      gofmt -l must be empty, go vet clean, go test ./... green.
#      Any failure stops here: nothing is built, nothing is deployed.
#   4. Build: deploy/go/build-linux.sh <arch> (cross-compile, embed included).
#   5. Asset versions (id4 layer 1): print the SHA1-first-10 of the four
#      embedded frontend files, so the operator can compare them with what
#      the server serves after the deploy.
#   6. Deploy: deploy/go/remote_deploy.py (SFTP upload, sha check, atomic
#      replace, restart, health checks, auto-rollback on failure).
#   7. Post-deploy check (skipped with --dry-run): deploy/go/post_deploy_check.py
#      verifies, over SSH, that the running binary reports the version in
#      docs/VERSION.md and that the served admin/user assets byte-match the
#      files just built. A failure here exits non-zero and prints the manual
#      rollback commands; it does NOT roll back by itself (rollback needs a
#      human to confirm the backup and whether the DB was migrated).
#
# Usage (from the repo root):
#   bash deploy/go/deploy-demo.sh [amd64|arm64|386] [--dry-run] [--force]
#       [--env-file PATH] [--feature-string STR]
#       [--host HOST] [--ssh-port PORT] [--user USER] [--key-file PATH]
#       [--known-hosts PATH] [--host-key-sha256 SHA256:<base64>]
#
#   --env-file defaults to <repo>/secrets.env. The file is NOT in the repo
#   (git-ignored); it holds SERVER_HOST / SERVER_SSH_PORT / SERVER_USER /
#   SERVER_PASSWORD and the SSH trust anchor: SERVER_HOST_KEY_SHA256
#   (pinned fingerprint) or a known_hosts entry (path overridable via
#   SERVER_KNOWN_HOSTS) — one of the two is required. Pass --env-file
#   with the real path when it lives elsewhere. The password is never
#   printed, and --password is refused (argv is world-visible).
#   The SSH options above are passed through to both Python scripts
#   (preflight, deploy, post-deploy check). Source priority for every
#   connection setting is CLI > env file > process environment: the
#   env file is authoritative, residual SERVER_* environment values
#   never override it (they only fill keys the file lacks).
#   --feature-string is a string only the new build contains (e.g. a new
#   admin.js identifier); the post-deploy check greps the served admin.js
#   for it and fails when the count is 0. It is preflight-checked against
#   the local admin.js before anything runs: the served file is embedded
#   from that source, so a string absent locally can never pass after
#   deploy — fail in seconds instead of after the upload.
#
# Environment overrides: GO (go binary, default go), GOPROXY (default
# https://goproxy.cn,direct when unset), DEPLOY_PY (python with paramiko,
# default python3), PUBLIC_URL (public smoke-check URL; a PUBLIC_URL=
# line in the env file wins, the environment only fills it when the
# file lacks one — the real demo address is never hard-coded here).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ARCH="amd64"
DRY_RUN=""
FORCE=""
ENV_FILE="$ROOT/secrets.env"
FEATURE_STRING=""
SSH_ARGS=()
SSH_GUARD_VALUES=()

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
        --host|--ssh-port|--user|--key-file|--known-hosts|--host-key-sha256)
            if [ $# -lt 2 ]; then echo "error: $1 needs a value" >&2; exit 2; fi
            SSH_ARGS+=("$1" "$2")
            # The fingerprint value is never echoed (blacklist guard
            # included); the other values join the guard below.
            if [ "$1" != "--host-key-sha256" ]; then SSH_GUARD_VALUES+=("$2"); fi
            shift 2 ;;
        --host=*|--ssh-port=*|--user=*|--key-file=*|--known-hosts=*|--host-key-sha256=*)
            SSH_ARGS+=("$1")
            case "$1" in
                --host-key-sha256=*) ;;
                *) SSH_GUARD_VALUES+=("${1#*=}") ;;
            esac
            shift ;;
        --password|--password=*)
            echo "error: --password is refused: command-line passwords are visible in the process list and shell history. Put SERVER_PASSWORD in the env file (--env-file) or export it in the environment instead." >&2
            exit 2 ;;
        *) echo "unknown argument: $1" >&2; exit 2 ;;
    esac
done

# --- 1. blacklist guard: never the other project ----------------------------
for arg in "$ARCH" "$ENV_FILE" "$FEATURE_STRING" ${SSH_GUARD_VALUES[@]+"${SSH_GUARD_VALUES[@]}"}; do
    case "$arg" in
        *"/opt/durlinks/app"*|*"durlinks.service"*)
            echo "REFUSED: '$arg' points at the other project (durlinks / /opt/durlinks/app)." >&2
            echo "Demo deploys only ever touch /opt/durlinks-demo + durlinks-demo.service." >&2
            exit 2
            ;;
    esac
done

# --- 1b. feature-string preflight -------------------------------------------
if [ -n "$FEATURE_STRING" ]; then
    LOCAL_ADMIN_JS="$ROOT/src/Durlinks.GoServer/webadmin/static/admin.js"
    if ! grep -qF -- "$FEATURE_STRING" "$LOCAL_ADMIN_JS"; then
        echo "error: --feature-string '$FEATURE_STRING' does not occur in local admin.js ($LOCAL_ADMIN_JS)." >&2
        echo "The post-deploy check greps the served admin.js for it, so this deploy could only fail after the upload. Pick a string the new admin.js actually contains." >&2
        exit 2
    fi
    echo "==> Preflight: feature string present in local admin.js"
fi

if [ ! -f "$ENV_FILE" ]; then
    echo "env file not found: $ENV_FILE" >&2
    echo "Pass --env-file with the path to secrets.env (SERVER_HOST / SERVER_USER / SERVER_PASSWORD / SERVER_HOST_KEY_SHA256)." >&2
    echo "That file is never committed to the repo." >&2
    exit 2
fi

# --- 2. SSH trust-anchor preflight (before the gate) -------------------------
# Reuses remote_deploy.py's own resolution (CLI > env file > environment,
# blank pin/known_hosts is an error, no anchor = first-trust steps), so
# this wrapper cannot drift from the scripts it drives. No connection.
PY_BIN="${DEPLOY_PY:-python3}"
echo "==> Preflight: SSH trust anchor (pinned fingerprint or known_hosts entry)"
if ! "$PY_BIN" "$ROOT/deploy/go/remote_deploy.py" --preflight-host-key \
        --env-file "$ENV_FILE" ${SSH_ARGS[@]+"${SSH_ARGS[@]}"}; then
    echo "error: SSH trust-anchor preflight failed; fix the anchor above before deploying (nothing was built or deployed)." >&2
    exit 2
fi

# Public smoke-check URL: the env file wins (same priority as every other
# setting), the process environment only fills a missing file value.
# Validated up front so a missing value fails before anything is built.
FILE_PUBLIC_URL="$(grep -E '^PUBLIC_URL=' "$ENV_FILE" | tail -n 1 | cut -d= -f2- | tr -d '\r' | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e 's/^"//' -e 's/"$//' -e "s/^'//" -e "s/'$//" || true)"
if [ -n "$FILE_PUBLIC_URL" ]; then
    PUBLIC_URL="$FILE_PUBLIC_URL"
fi
if [ -z "${PUBLIC_URL:-}" ]; then
    echo "error: PUBLIC_URL is not set." >&2
    echo "Set it in the environment (PUBLIC_URL=https://example.invalid/ bash deploy/go/deploy-demo.sh ...) or add a PUBLIC_URL= line to $ENV_FILE." >&2
    exit 2
fi

GO_BIN="${GO:-go}"
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
BIN="$ROOT/dist/durlinks-server-linux-$ARCH"
GO_DIR="$ROOT/src/Durlinks.GoServer"

echo "==> deploy-demo: arch=$ARCH dry-run=${DRY_RUN:-no} go=$("$GO_BIN" version) GOPROXY=$GOPROXY"

# --- 3. pre-deploy gate ------------------------------------------------------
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

echo "==> Gate 3/3: go test ./... -count=1 -timeout 25m"
"$GO_BIN" test ./... -count=1 -timeout 25m
echo "    tests green"

# --- 4. build -----------------------------------------------------------------
echo "==> Building linux/$ARCH"
bash "$ROOT/deploy/go/build-linux.sh" "$ARCH"

# --- 5. asset versions (id4 layer 1) ------------------------------------------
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

# --- 6. deploy ------------------------------------------------------------------
echo "==> Deploying via remote_deploy.py (backup + atomic replace + health checks)"
# shellcheck disable=SC2086
"$PY_BIN" "$ROOT/deploy/go/remote_deploy.py" \
    --binary "$BIN" \
    --env-file "$ENV_FILE" \
    --remote-dir /opt/durlinks-demo \
    --service durlinks-demo \
    --health http://127.0.0.1:8789/ \
    --health http://127.0.0.1:8788/ \
    ${SSH_ARGS[@]+"${SSH_ARGS[@]}"} \
    $DRY_RUN $FORCE

if [ -n "$DRY_RUN" ]; then
    echo "==> Dry run done: nothing uploaded, nothing restarted, no post-deploy check."
    exit 0
fi

# --- 7. post-deploy check --------------------------------------------------------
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
if [ "${#SSH_ARGS[@]}" -gt 0 ]; then
    CHECK_ARGS+=("${SSH_ARGS[@]}")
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
