#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Remote single-binary deployment: SFTP upload -> sha256 verification -> atomic replace -> systemd restart -> health check (auto rollback on failure).

Design principles (each one earned the hard way):
1. Large files go through SFTP only, never `exec cat > file` (the channel gets closed early by the remote end).
2. Temp files carry a unique suffix to avoid clashing with leftovers or concurrent deploys.
3. Skip when local and remote sha256 match: idempotent and non-disruptive.
4. mv only after the sha check passes; on replace failure the old file is kept for rollback.
5. Auto-rollback when the health check fails; never leave production half-dead.
6. Every step prints its duration for post-mortems.

Usage example:
    python remote_deploy.py --binary dist/myapp-linux-amd64 \
        --env-file secrets.env --remote-dir /opt/myapp \
        --service myapp --health http://127.0.0.1:8080/
"""
import argparse
import hashlib
import io
import os
import re
import sys
import time

try:
    import paramiko
except ImportError:
    sys.exit("paramiko is required: python -m pip install paramiko")

if hasattr(sys.stdout, "reconfigure"):
    sys.stdout.reconfigure(encoding="utf-8", errors="replace")


# ---------------------------------------------------------------- Infrastructure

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


def sha256_file(path, chunk=1 << 20):
    digest = hashlib.sha256()
    with open(path, "rb") as fh:
        while True:
            block = fh.read(chunk)
            if not block:
                break
            digest.update(block)
    return digest.hexdigest()


def connect(args):
    kwargs = dict(
        hostname=args.host,
        port=args.ssh_port,
        username=args.user,
        timeout=args.connect_timeout,
        banner_timeout=args.connect_timeout,
        auth_timeout=args.connect_timeout,
        # Never scan the default keys under local ~/.ssh, never touch ssh-agent:
        # the auth method is decided by the arguments, avoiding accidental use of unrelated private keys.
        look_for_keys=False,
        allow_agent=False,
    )
    if args.key_file:
        kwargs["key_filename"] = args.key_file
    else:
        kwargs["password"] = args.password
    client = paramiko.SSHClient()
    client.set_missing_host_key_policy(paramiko.AutoAddPolicy())
    client.connect(**kwargs)
    return client


def run(client, cmd, timeout=120):
    """Run one remote command; returns (exit code, stdout, stderr)."""
    stdin, stdout, stderr = client.exec_command(cmd, timeout=timeout)
    out = stdout.read().decode("utf-8", "replace")
    err = stderr.read().decode("utf-8", "replace")
    code = stdout.channel.recv_exit_status()
    return code, out, err


def upload(client, local, remote, timeout=1800):
    """SFTP upload; returns elapsed seconds."""
    sftp = client.open_sftp()
    try:
        sftp.get_channel().settimeout(timeout)
        started = time.time()
        sftp.put(local, remote, confirm=True)
        return time.time() - started
    finally:
        sftp.close()


# ---------------------------------------------------------------- Deploy steps

def remote_sha(client, path):
    code, out, _ = run(client, f"sha256sum '{path}' 2>/dev/null | cut -d' ' -f1")
    if code != 0:
        return ""
    return out.strip()


def service_binary(client, service):
    """Read the real executable path of the service from its systemd unit.

    This step is mandatory: defaulting to the local filename would deploy to a new
    file the service never executes, showing up as "deploy succeeded but the
    version did not change".
    """
    if not service:
        return ""
    code, out, _ = run(client, f"systemctl show {service} -p ExecStart --value")
    if code != 0:
        return ""
    match = re.search(r"path=([^\s;]+)", out)
    return match.group(1) if match else ""


def backup_remote(client, remote_bin, keep):
    """Back up the existing binary, keeping only the most recent `keep` copies. Returns the backup path."""
    stamp = time.strftime("%Y%m%d-%H%M%S")
    backup = f"{remote_bin}.bak.{stamp}"
    code, _, err = run(client, f"cp -a '{remote_bin}' '{backup}'")
    if code != 0:
        raise RuntimeError(f"Backup failed: {err.strip()[:300]}")
    # Prune excess backups (same naming rule)
    directory, base = os.path.split(remote_bin)
    pattern = f"{base}.bak.*"
    run(client, f"cd '{directory}' && ls -1t {pattern} 2>/dev/null | tail -n +{keep + 1} | xargs -r rm -f")
    return backup


def restart_and_wait(client, service, wait=20):
    code, out, err = run(client, f"systemctl restart {service}", timeout=120)
    if code != 0:
        raise RuntimeError(f"Restart failed: {(err or out).strip()[:300]}")
    deadline = time.time() + wait
    while time.time() < deadline:
        code, out, _ = run(client, f"systemctl is-active {service}")
        if out.strip() == "active":
            return True
        time.sleep(1)
    return False


def health_check(client, urls, retries=3, interval=2):
    """Probe each URL in turn; anything other than 2xx/3xx counts as a failure."""
    results = []
    for url in urls:
        ok = False
        for _ in range(retries):
            code, out, _ = run(
                client,
                f"curl -s -o /dev/null -w '%{{http_code}}' --max-time 5 '{url}'",
                timeout=30,
            )
            status = out.strip()
            if code == 0 and re.fullmatch(r"[23]\d\d", status or ""):
                ok = True
                results.append((url, status))
                break
            time.sleep(interval)
        if not ok:
            results.append((url, status or "000"))
            return False, results
    return True, results


# ---------------------------------------------------------------- Main flow

def main():
    parser = argparse.ArgumentParser(description="Remote single-binary deployment (idempotent + auto rollback)")
    parser.add_argument("--binary", required=True, help="path to the local build artifact")
    parser.add_argument("--env-file", default="secrets.env", help="credentials file (default ./secrets.env)")
    parser.add_argument("--host", help="SSH host (defaults to SERVER_HOST from the env file)")
    parser.add_argument("--ssh-port", type=int, help="SSH port (defaults to SERVER_SSH_PORT from the env file, or 22)")
    parser.add_argument("--user", help="SSH user (defaults to SERVER_USER from the env file)")
    parser.add_argument("--password", help="SSH password (defaults to SERVER_PASSWORD from the env file; never logged)")
    parser.add_argument("--password-env", default="SERVER_PASSWORD", help="key name of the password in the env file")
    parser.add_argument("--key-file", help="use private-key authentication instead")
    parser.add_argument("--remote-dir", required=True, help="remote install directory, e.g. /opt/durlinks-demo")
    parser.add_argument("--remote-name", help="remote file name (defaults to the local file name)")
    parser.add_argument("--service", default="", help="systemd service name; leave empty to replace the file without restarting")
    parser.add_argument("--health", action="append", default=[], help="health check URL, repeatable")
    parser.add_argument("--backup-keep", type=int, default=5, help="number of backups to keep (default 5)")
    parser.add_argument("--force", action="store_true", help="redeploy even when the sha matches")
    parser.add_argument("--dry-run", action="store_true", help="diff check only; no upload, no restart")
    parser.add_argument("--connect-timeout", type=float, default=20)
    args = parser.parse_args()

    started_all = time.time()
    env = parse_env(args.env_file)
    args.host = args.host or env.get("SERVER_HOST", "")
    args.user = args.user or env.get("SERVER_USER", "root")
    args.ssh_port = args.ssh_port or int(env.get("SERVER_SSH_PORT") or 22)
    args.password = args.password or env.get(args.password_env, "")

    if not args.host:
        sys.exit("Missing --host, and SERVER_HOST is not set in the env file")
    if not args.key_file and not args.password:
        sys.exit(f"Missing password: --password or {args.password_env} in the env file")

    binary = os.path.abspath(args.binary)
    if not os.path.isfile(binary):
        sys.exit(f"Local file not found: {binary}")

    local_sha = sha256_file(binary)
    local_size = os.path.getsize(binary)

    log(f"Target {args.user}@{args.host}:{args.ssh_port}", "▶")

    client = connect(args)
    try:
        # The deploy target follows the path the service actually executes; only an explicit --remote-name overrides it
        exec_path = service_binary(client, args.service)
        if args.remote_name:
            remote_bin = f"{args.remote_dir.rstrip('/')}/{args.remote_name}"
        elif exec_path:
            remote_bin = exec_path
        else:
            remote_bin = f"{args.remote_dir.rstrip('/')}/{os.path.basename(binary)}"
        remote_dir = os.path.dirname(remote_bin)

        log(f"Deploying to {remote_bin}" + (" (taken from ExecStart)" if exec_path and not args.remote_name else ""))
        log(f"Local {os.path.basename(binary)} {local_size / 1048576:.1f} MB  sha256={local_sha[:16]}…")

        code, out, _ = run(client, f"test -d '{remote_dir}' && echo ok")
        if out.strip() != "ok":
            sys.exit(f"Remote directory does not exist: {remote_dir}")

        current_sha = remote_sha(client, remote_bin)
        log(f"Remote sha256={(current_sha or '<none>')[:16]}…")
        if current_sha == local_sha and not args.force:
            log("Remote is already up to date; skipping upload and restart (use --force to push anyway)", "✔")
            print(f"\nDone (no changes needed) · total elapsed {time.time() - started_all:.1f}s")
            return

        if args.dry_run:
            log("dry-run: diff check only, no changes made", "!")
            return

        # 1) Backup
        backup = ""
        if current_sha:
            backup = backup_remote(client, remote_bin, args.backup_keep)
            log(f"Backed up → {os.path.basename(backup)}", "✔")

        # 2) Upload to a unique temp name
        tmp_remote = f"{remote_bin}.new.{int(time.time())}"
        log(f"Uploading {local_size / 1048576:.1f} MB …")
        cost = upload(client, binary, tmp_remote)
        log(f"Upload finished in {cost:.1f}s ({local_size / 1048576 / max(cost, 0.1):.1f} MB/s)", "✔")

        # 3) Verify the temp file
        uploaded_sha = remote_sha(client, tmp_remote)
        if uploaded_sha != local_sha:
            run(client, f"rm -f '{tmp_remote}'")
            sys.exit(f"Upload verification failed: remote {uploaded_sha[:16]}… != local {local_sha[:16]}… (temp file removed)")
        log("sha256 matches", "✔")

        # 4) Atomic replace
        code, out, err = run(client, f"chmod 755 '{tmp_remote}' && mv -f '{tmp_remote}' '{remote_bin}'")
        if code != 0:
            run(client, f"rm -f '{tmp_remote}'")
            sys.exit(f"Replace failed: {(err or out).strip()[:300]}")
        log("Atomically replaced (rename)", "✔")

        # 5) Restart — a binary that cannot start must not be left in place:
        # roll back to the backup the same way the health check does below.
        # (2026-12-11: the featured deploy failed exactly here — the new
        # binary crash-looped on a migration error and the script exited
        # without rolling back, leaving the service down until a manual
        # restore.)
        if args.service:
            if not restart_and_wait(client, args.service):
                if backup:
                    log("Service did not reach active; rolling back …", "!")
                    run(client, f"mv -f '{backup}' '{remote_bin}' && chmod 755 '{remote_bin}'")
                    if restart_and_wait(client, args.service):
                        sys.exit(f"Service {args.service} did not reach active after restart; rolled back to the previous version — check journalctl -u {args.service} to find the cause")
                    sys.exit(f"Service {args.service} did not reach active after restart AND rollback did not recover it; check journalctl -u {args.service} immediately")
                sys.exit(f"Service {args.service} did not reach active after restart; check journalctl -u {args.service} immediately")
            log(f"Service {args.service} is active", "✔")

        # 6) Health check + auto rollback
        if args.health:
            ok, results = health_check(client, args.health)
            for url, status in results:
                log(f"Probe {url} → {status}", "✔" if ok else "✗")
            if not ok:
                if backup and args.service:
                    log("Health check failed; rolling back …", "!")
                    run(client, f"mv -f '{backup}' '{remote_bin}' && chmod 755 '{remote_bin}'")
                    restart_and_wait(client, args.service)
                    sys.exit("Rolled back to the previous version; check the service logs to find the cause")
                sys.exit("Health check failed (no backup available for rollback)")

        log(f"Deployment finished in {time.time() - started_all:.1f}s", "★")
    finally:
        client.close()


if __name__ == "__main__":
    main()
