#!/usr/bin/env python3
"""Post-deploy verification for the durlinks-demo server (roadmap id3/id4).

Runs over SSH (same connection approach as remote_deploy.py: paramiko,
no default keys, no agent) and checks that the just-deployed binary is
really the one serving traffic:

  1. `/opt/durlinks-demo/durlinks-server --version` matches the version in
     docs/VERSION.md (passed as --expected-version, e.g. "1.8.35").
  2. The served admin/user assets byte-match the files just built: the
     SHA1-first-10 of the bytes fetched from the server is compared with
     the hashes the deploy wrapper printed at build time. This is stronger
     than comparing ?v= query strings, and it needs no login (the static
     asset routes are public).
  3. With --feature-string, the served admin.js must contain a string only
     the new build has (grep -c must be > 0).

Exit 0 only when every check passes. On failure it prints the manual
rollback commands (docs/DEPLOY-TEST.md "Rollback" + the id3 checklist)
and exits 1. It never rolls back by itself: rollback needs a human to
confirm which backup to restore and whether the DB was migrated.
"""

import argparse
import os
import shlex
import sys
import time

import paramiko


def log(msg, mark="·"):
    print(f"[{time.strftime('%H:%M:%S')}] {mark} {msg}", flush=True)


def parse_env(path):
    data = {}
    if not path or not os.path.isfile(path):
        return data
    with open(path, encoding="utf-8-sig", errors="replace") as fh:
        for line in fh:
            line = line.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            key, val = line.split("=", 1)
            data[key.strip()] = val.strip().strip('"').strip("'")
    return data


def connect(host, port, user, password, key_file, timeout=30):
    kwargs = dict(
        hostname=host,
        port=port,
        username=user,
        timeout=timeout,
        banner_timeout=timeout,
        auth_timeout=timeout,
        # Same rule as remote_deploy.py: never scan local ~/.ssh keys and
        # never touch ssh-agent; the auth method comes from the arguments.
        look_for_keys=False,
        allow_agent=False,
    )
    if key_file:
        kwargs["key_filename"] = key_file
    else:
        kwargs["password"] = password
    client = paramiko.SSHClient()
    client.set_missing_host_key_policy(paramiko.AutoAddPolicy())
    client.connect(**kwargs)
    return client


def run(client, cmd, timeout=60):
    stdin, stdout, stderr = client.exec_command(cmd, timeout=timeout)
    out = stdout.read().decode("utf-8", "replace")
    err = stderr.read().decode("utf-8", "replace")
    code = stdout.channel.recv_exit_status()
    return code, out, err


def shell_quote(s: str) -> str:
    return shlex.quote(s)


def main():
    parser = argparse.ArgumentParser(description="Post-deploy verification (id3/id4)")
    parser.add_argument("--env-file", required=True, help="credentials file")
    parser.add_argument("--host", help="SSH host (default SERVER_HOST from env file)")
    parser.add_argument("--ssh-port", type=int, help="SSH port (default SERVER_SSH_PORT or 22)")
    parser.add_argument("--user", help="SSH user (default SERVER_USER from env file)")
    parser.add_argument("--password", help="SSH password (default SERVER_PASSWORD from env file)")
    parser.add_argument("--key-file", help="private key instead of password auth")
    parser.add_argument("--remote-dir", default="/opt/durlinks-demo")
    parser.add_argument("--service", default="durlinks-demo")
    parser.add_argument("--admin-css", required=True, help="SHA1-first-10 of webadmin/static/admin.css")
    parser.add_argument("--admin-v2-css", required=True, help="SHA1-first-10 of webadmin/static/admin.v2.css")
    parser.add_argument("--admin-js", required=True, help="SHA1-first-10 of webadmin/static/admin.js")
    parser.add_argument("--app-css", required=True, help="SHA1-first-10 of web/static/css/app.css")
    parser.add_argument("--expected-version", help="version from docs/VERSION.md, e.g. 1.8.35")
    parser.add_argument("--feature-string", help="string only the new build contains (checked in served admin.js)")
    args = parser.parse_args()

    env = parse_env(args.env_file)
    host = args.host or env.get("SERVER_HOST")
    try:
        port = args.ssh_port or int(env.get("SERVER_SSH_PORT") or 22)
    except ValueError:
        print(f"SERVER_SSH_PORT is not a number: {env.get('SERVER_SSH_PORT')!r}", file=sys.stderr)
        return 2
    user = args.user or env.get("SERVER_USER")
    password = args.password or env.get("SERVER_PASSWORD")
    if not host or not user or (not password and not args.key_file):
        print("missing SSH credentials: need SERVER_HOST / SERVER_USER / SERVER_PASSWORD (or --key-file) "
              "in the env file", file=sys.stderr)
        return 2

    failures = []

    def check(name, ok, detail=""):
        mark = "✔" if ok else "✘"
        log(f"{name} {detail}".strip(), mark)
        if not ok:
            failures.append(name)

    log(f"Target {user}@{host}:{port}", "▶")
    try:
        client = connect(host, port, user, password, args.key_file)
    except Exception as exc:  # noqa: BLE001 - report and exit, same as remote_deploy.py
        print(f"SSH connect failed: {exc}", file=sys.stderr)
        return 2

    try:
        # 1. Binary version.
        if args.expected_version:
            code, out, err = run(client, f"{args.remote_dir}/durlinks-server --version")
            got = out.strip()
            want = f"durlinks-server {args.expected_version}"
            check("binary --version", code == 0 and got == want, f"got {got!r}, want {want!r}")

        # 2. Served assets byte-match the build. The hash is computed on the
        # server (sha1sum of the exact fetched bytes), so no decode
        # round-trip can skew the comparison.
        assets = [
            ("admin.css", "http://127.0.0.1:8788/console/assets/admin.css", args.admin_css),
            ("admin.v2.css", "http://127.0.0.1:8788/console/assets/admin.v2.css", args.admin_v2_css),
            ("admin.js", "http://127.0.0.1:8788/console/assets/admin.js", args.admin_js),
            ("app.css", "http://127.0.0.1:8789/assets/css/app.css", args.app_css),
        ]
        for name, url, want_hash in assets:
            # mktemp (not a fixed /tmp/pdc-* name): two concurrent deploys
            # would otherwise clobber each other's temp files and misjudge
            # the hash comparison.
            cmd = (
                f"tmp=$(mktemp /tmp/pdc-{name.replace('.', '_')}-XXXXXX); "
                f"code=$(curl -s --max-time 20 {url} -o $tmp -w '%{{http_code}}'); "
                f"h=$(sha1sum $tmp 2>/dev/null | cut -c1-10); rm -f $tmp; echo \"$code $h\""
            )
            code, out, err = run(client, cmd)
            parts = out.strip().split()
            status, got_hash = (parts + ["?", "?"])[:2]
            if status != "200" or not got_hash or got_hash == "?":
                check(f"served {name}", False, f"HTTP {status} (empty or unreachable)")
                continue
            check(f"served {name} sha1[:10]", got_hash == want_hash,
                  f"got {got_hash}, want {want_hash}")

        # 3. Feature string (only when the caller supplies one).
        if args.feature_string:
            # grep -c exits 1 when the count is 0; the count itself is
            # still printed, so read stdout regardless of the exit code.
            code, out, err = run(
                client,
                "curl -s --max-time 20 http://127.0.0.1:8788/console/assets/admin.js"
                f" | grep -c -F {shell_quote(args.feature_string)}",
            )
            try:
                count = int(out.strip())
            except ValueError:
                count = -1
            check("feature string in served admin.js", count > 0,
                  f"{args.feature_string!r} found {count} time(s)")
    finally:
        client.close()

    if failures:
        print("", file=sys.stderr)
        print("POST-DEPLOY CHECK FAILED: " + ", ".join(failures), file=sys.stderr)
        print("The deploy itself succeeded (remote_deploy.py exited 0), but the running", file=sys.stderr)
        print("server does not serve the new build. Do NOT just clear a browser cache.", file=sys.stderr)
        print("Manual rollback (confirm the backup first, then check the DB):", file=sys.stderr)
        print(f"  ssh {user}@{host}  # then on the server:", file=sys.stderr)
        print(f"  ls -1t {args.remote_dir}/durlinks-server.bak.* | head -3", file=sys.stderr)
        print(f"  mv -f {args.remote_dir}/durlinks-server.bak.<timestamp> {args.remote_dir}/durlinks-server", file=sys.stderr)
        print(f"  chmod 755 {args.remote_dir}/durlinks-server", file=sys.stderr)
        print(f"  systemctl restart {args.service}", file=sys.stderr)
        print(f"  systemctl is-active {args.service}", file=sys.stderr)
        print("  Re-run this check, and record the rollback in docs/review-log.md.", file=sys.stderr)
        return 1

    log("post-deploy check passed", "★")
    return 0


if __name__ == "__main__":
    sys.exit(main())
