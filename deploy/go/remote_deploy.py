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

Credentials and host trust come from the env file / environment only:
SERVER_PASSWORD (never --password), and either a known_hosts entry
(~/.ssh/known_hosts, or SERVER_KNOWN_HOSTS / --known-hosts) or a pinned
SERVER_HOST_KEY_SHA256 fingerprint. Without a trust anchor the script
refuses to connect and prints the first-trust steps. Source priority for
every connection setting is CLI > env file > process environment, so an
explicit --env-file is authoritative over residual environment values.
--preflight-host-key only checks the trust anchor and exits (used by
deploy-demo.sh before its test gate).
"""
import argparse
import base64
import binascii
import hashlib
import io
import os
import re
import sys
import time

try:
    import paramiko
except ImportError:
    # Optional at import time so the pure helpers (host-key config,
    # fingerprint parsing, --password refusal) stay testable without it;
    # connect_ssh refuses to run without paramiko.
    paramiko = None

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



# --- SSH host-key verification + credential sourcing -------------------------
# Identical block in remote_deploy.py and post_deploy_check.py: both scripts
# are run standalone by path (deploy-demo.sh), so the logic is duplicated
# verbatim instead of imported from a sibling module that a lone copy of
# either script would lose. Keep the two copies in sync;
# test_deploy_hostkey.py asserts the block between this header and the
# end marker below is byte-identical in both files.
#
# Rules:
#   * One source priority for every connection setting (host, user, port,
#     password, pinned fingerprint, known_hosts path):
#     CLI flag > env file > process environment. An explicit --env-file
#     is therefore authoritative: a residual SERVER_PASSWORD /
#     SERVER_HOST_KEY_SHA256 in the process environment can never
#     override the file's value (it only fills keys the file lacks), so
#     credentials for one server cannot silently pair with another
#     server's host/pin from the file.
#   * A blank (whitespace-only) pin or known_hosts value from ANY source
#     (CLI, env file, process environment) is a configuration error,
#     never silently treated as unset: ignoring it would downgrade
#     verification to a weaker anchor than the operator configured.
#     (A truly empty value in the env file / environment means unset;
#     an explicitly passed empty CLI value is an error too.)
#   * No AutoAddPolicy, ever. The server key must match ~/.ssh/known_hosts
#     (or SERVER_KNOWN_HOSTS / --known-hosts) under RejectPolicy, or match
#     a pinned SHA256 fingerprint (SERVER_HOST_KEY_SHA256 /
#     --host-key-sha256). With neither available the script refuses to
#     connect and prints the first-trust steps instead of silently
#     trusting whatever answered.
#   * The SSH password comes only from the env file or the process
#     environment. --password on the command line is refused (argv is
#     visible in the process list and shell history), and fingerprint
#     parse errors never echo the offending value (it may be a password
#     pasted into the wrong variable).

class DeployConfigError(ValueError):
    """Deploy configuration is missing/invalid; message says how to fix it."""


class HostKeyConfigError(DeployConfigError):
    """Host-key configuration is missing/invalid; message says how to fix it."""


class HostKeyMismatchError(Exception):
    """The presented host key is unknown or does not match the pin."""


def _shell_quote(value):
    return "'" + str(value).replace("'", "'\\''") + "'"


def _check_not_blank(value, label, source, cli=False):
    if value is None:
        return
    if str(value).strip() == "" and (cli or value != ""):
        raise HostKeyConfigError(
            f"{label} from {source} is blank (whitespace only); that is a "
            "configuration error, not 'unset' — set a real value or remove "
            "it entirely. Refusing to silently ignore it and downgrade "
            "host-key verification.")


def _sourced_value(cli_value, env, environ, key, label, cli_label,
                   blank_scope="cli"):
    """CLI > env file > process environment, with blank-value rules.

    blank_scope="all" rejects a whitespace-only value from every source
    (pin / known_hosts); "cli" rejects only an explicitly blank CLI
    value and treats blank env/environment values as unset (host/user).
    """
    if blank_scope == "all":
        _check_not_blank(cli_value, label, cli_label, cli=True)
        _check_not_blank((env or {}).get(key), label, "the env file")
        _check_not_blank((environ or {}).get(key), label,
                         "the process environment")
    elif blank_scope == "cli":
        _check_not_blank(cli_value, label, cli_label, cli=True)
    if cli_value is not None and str(cli_value).strip() != "":
        return cli_value
    if env and str(env.get(key) or "").strip() != "":
        return env[key]
    if environ and str(environ.get(key) or "").strip() != "":
        return environ[key]
    return ""


def resolve_connection_settings(cli_host=None, cli_user=None, cli_port=None,
                                env=None, environ=None, default_user=""):
    """Resolve {host, user, port} with the shared source priority.

    Pure, so it is unit-testable without paramiko or a server. Raises
    DeployConfigError on a blank CLI host/user or a non-numeric /
    out-of-range port (the port value itself is not echoed).
    """
    env = env or {}
    environ = os.environ if environ is None else environ
    host = _sourced_value(cli_host, env, environ, "SERVER_HOST",
                          "SERVER_HOST", "--host").strip()
    user = _sourced_value(cli_user, env, environ, "SERVER_USER",
                          "SERVER_USER", "--user").strip() or default_user
    if cli_port is not None:
        port = cli_port
    else:
        raw_port = env.get("SERVER_SSH_PORT") or environ.get("SERVER_SSH_PORT")
        if raw_port is None or str(raw_port).strip() == "":
            if raw_port not in (None, ""):
                raise DeployConfigError(
                    "SERVER_SSH_PORT is blank (whitespace only); set a port "
                    "number or remove it entirely.")
            port = 22
        else:
            try:
                port = int(str(raw_port).strip())
            except ValueError:
                raise DeployConfigError(
                    "SERVER_SSH_PORT is not a number (value not shown); "
                    "set it to the SSH port, e.g. SERVER_SSH_PORT=22.")
    if not isinstance(port, int) or not 1 <= port <= 65535:
        raise DeployConfigError(
            "SSH port is out of range; it must be between 1 and 65535.")
    return {"host": host, "user": user, "port": port}


def resolve_password(env=None, environ=None, key="SERVER_PASSWORD"):
    """Password from the env file first, then the environment — never argv.

    The file wins so a residual process-environment password cannot
    override the credentials belonging to the env file's host.
    """
    env = env or {}
    environ = os.environ if environ is None else environ
    return env.get(key) or environ.get(key) or ""


def normalize_host_key_fingerprint(value):
    """Canonicalize an SSH SHA256 host-key fingerprint to 'SHA256:<base64>'.

    Accepts the OpenSSH form (optional 'SHA256:' prefix, optional '='
    padding, as printed by ssh-keygen -lf) and a 64-char hex digest.
    Raises HostKeyConfigError on anything else. The offending value is
    never echoed: it may be a password pasted into the wrong variable.
    """
    text = (value or "").strip()
    if text.lower().startswith("sha256:"):
        text = text[len("sha256:"):].strip()
    if re.fullmatch(r"[0-9a-fA-F]{64}", text):
        digest = bytes.fromhex(text)
    else:
        try:
            digest = base64.b64decode(text + "=" * (-len(text) % 4), validate=True)
        except (ValueError, binascii.Error):
            raise HostKeyConfigError(
                "invalid host-key fingerprint (value not shown, in case a "
                "password was pasted into the wrong variable): expected "
                "the SHA256 fingerprint from `ssh-keygen -lf "
                "/etc/ssh/ssh_host_ed25519_key.pub` on the server "
                "(form: SHA256:<base64>)")
    if len(digest) != 32:
        raise HostKeyConfigError(
            "invalid host-key fingerprint (value not shown): the SHA256 "
            "digest must be 32 bytes; copy it from `ssh-keygen -lf "
            "/etc/ssh/ssh_host_ed25519_key.pub` on the server "
            "(form: SHA256:<base64>)")
    return "SHA256:" + base64.b64encode(digest).decode("ascii").rstrip("=")


def host_key_fingerprint(key):
    """SHA256 fingerprint of a paramiko host key (or raw key blob bytes)."""
    blob = key.asbytes() if hasattr(key, "asbytes") else bytes(key)
    digest = hashlib.sha256(blob).digest()
    return "SHA256:" + base64.b64encode(digest).decode("ascii").rstrip("=")


def _mkdir_ssh_hint(known_hosts_path):
    parent = os.path.dirname(known_hosts_path or "")
    if os.path.basename(parent) == ".ssh":
        return "mkdir -p ~/.ssh && chmod 700 ~/.ssh"
    if parent:
        quoted = _shell_quote(parent)
        return f"mkdir -p {quoted} && chmod 700 {quoted}"
    return "mkdir -p ~/.ssh && chmod 700 ~/.ssh"


def first_trust_hint(host, port, known_hosts_path):
    target = host or "<server-host>"
    quoted_target = _shell_quote(target)
    quoted_path = _shell_quote(known_hosts_path)
    return (
        "SSH host key is not trusted yet; refusing to connect (no silent "
        "first-use trust).\n"
        "Verify the server's fingerprint out of band first (server console "
        "or cloud panel: `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`), "
        "then either:\n"
        "  1. record the key:\n"
        f"       {_mkdir_ssh_hint(known_hosts_path)}\n"
        f"       tmp=$(mktemp); ssh-keyscan -t ed25519 -p {port} "
        f"{quoted_target} > \"$tmp\"\n"
        "       ssh-keygen -lf \"$tmp\"   # fingerprint must match the "
        "console value above\n"
        f"       cat \"$tmp\" >> {quoted_path} && chmod 600 {quoted_path}; "
        "rm -f \"$tmp\"\n"
        "     If the scanned fingerprint does not match the console value, "
        "do not record it and do not connect — that is exactly what a "
        "man-in-the-middle looks like. (After recording, "
        f"`ssh-keygen -lf {quoted_path}` shows the recorded fingerprint.)\n"
        "  2. pin the fingerprint: add SERVER_HOST_KEY_SHA256=SHA256:<base64> "
        "to the env file (or pass --host-key-sha256).\n"
        "SERVER_KNOWN_HOSTS / --known-hosts can point at a different "
        "known_hosts file.")


def changed_host_key_hint(host, port, known_hosts_path,
                          presented=None, expected=None):
    target = host or "<server-host>"
    quoted_target = _shell_quote(target)
    quoted_path = _shell_quote(known_hosts_path)
    removal = target if port == 22 else f"[{target}]:{port}"
    lines = [
        f"WARNING: the SSH host key for {target} has CHANGED; refusing "
        "to connect.",
    ]
    if presented:
        lines.append(f"  presented fingerprint: {presented}")
    if expected:
        lines.append(f"  recorded fingerprint:  {expected}")
    lines.append(
        "This can mean the server was legitimately reinstalled/rekeyed, "
        "or that the connection is being intercepted (man-in-the-middle). "
        "Do NOT just delete the old key and reconnect.")
    lines.append(
        "Verify the new fingerprint out of band first (server console or "
        "cloud panel: `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`). "
        "Only if it matches the presented fingerprint exactly, replace "
        "the recorded key:")
    lines.append(f"  ssh-keygen -R {_shell_quote(removal)} -f {quoted_path}")
    lines.append(
        f"  ssh-keyscan -t ed25519 -p {port} {quoted_target} "
        f">> {quoted_path} && chmod 600 {quoted_path}")
    lines.append(
        f"  ssh-keygen -lf {quoted_path}   # compare with the console "
        "value again before connecting")
    lines.append(
        "If you cannot verify out of band, or the fingerprints differ, "
        "treat this as a possible man-in-the-middle attack and stop.")
    return "\n".join(lines)


def _known_hosts_error(path, reason, host, port):
    return HostKeyConfigError(
        f"known_hosts file {path} {reason}. Fix it before deploying: "
        "check the path, ownership and permissions "
        f"(chmod 600 {_shell_quote(path)}), remove or repair corrupt "
        "lines, or point SERVER_KNOWN_HOSTS / --known-hosts at a valid "
        "file (or pin SERVER_HOST_KEY_SHA256 instead).\n"
        + first_trust_hint(host, port, path))


def resolve_host_key_config(cli_known_hosts=None, cli_fingerprint=None,
                            env=None, environ=None, host="", port=22,
                            home=None, path_exists=os.path.isfile):
    """Resolve {known_hosts, known_hosts_explicit, pinned_fingerprint}.

    Priority CLI > env file > process environment (see the rules above).
    Pure apart from the injected path_exists check, so it is
    unit-testable without paramiko or a server. Raises
    HostKeyConfigError when there is no trust anchor at all, when an
    explicitly named known_hosts file does not exist, when a pin /
    known_hosts value is blank, or when the fingerprint is malformed.
    Readability / corruption / entry presence are checked by
    verify_trust_anchor (preflight) and again in connect_ssh.
    """
    env = env or {}
    environ = os.environ if environ is None else environ
    raw_pin = _sourced_value(cli_fingerprint, env, environ,
                             "SERVER_HOST_KEY_SHA256",
                             "SERVER_HOST_KEY_SHA256", "--host-key-sha256",
                             blank_scope="all")
    pinned = normalize_host_key_fingerprint(raw_pin) if raw_pin.strip() else None

    raw_known = _sourced_value(cli_known_hosts, env, environ,
                               "SERVER_KNOWN_HOSTS", "SERVER_KNOWN_HOSTS",
                               "--known-hosts", blank_scope="all")
    if raw_known.strip():
        known_hosts = os.path.expanduser(raw_known.strip())
        explicit = True
    else:
        known_hosts = os.path.join(home or os.path.expanduser("~"),
                                   ".ssh", "known_hosts")
        explicit = False
    exists = path_exists(known_hosts)
    if explicit and not exists:
        raise HostKeyConfigError(
            f"known_hosts file not found: {known_hosts} "
            "(from --known-hosts / SERVER_KNOWN_HOSTS); fix the path or "
            "remove it to use ~/.ssh/known_hosts.\n"
            + first_trust_hint(host, port, known_hosts))
    if not pinned and not exists:
        raise HostKeyConfigError(first_trust_hint(host, port, known_hosts))
    return {"known_hosts": known_hosts if exists else None,
            "known_hosts_explicit": explicit,
            "pinned_fingerprint": pinned}


def _read_known_hosts_entries(path, host, port):
    """(hostnames, hashed_count) of usable entries in a known_hosts file.

    Unreadable files raise a wrapped HostKeyConfigError (path + fix),
    never a raw OSError traceback. Lines paramiko would skip (too few
    fields, bad base64, unknown key type, @marker lines) count as
    unusable, so an all-corrupt file is reported as corrupt instead of
    surfacing later as a misleading 'unknown host key'.
    """
    try:
        with open(path, encoding="utf-8", errors="replace") as fh:
            lines = fh.readlines()
    except OSError as exc:
        raise _known_hosts_error(
            path,
            f"cannot be read ({exc.strerror or exc.__class__.__name__})",
            host, port) from exc
    hostnames = []
    hashed = 0
    for line in lines:
        line = line.strip()
        if not line or line.startswith("#") or line.startswith("@"):
            continue
        fields = line.split()
        if len(fields) < 3:
            continue
        names, key_type, key_b64 = fields[:3]
        if not key_type.startswith(("ssh-", "ecdsa-", "sk-", "rsa-sha2-")):
            continue
        try:
            base64.b64decode(key_b64, validate=True)
        except (ValueError, binascii.Error):
            continue
        if names.startswith("|1|"):
            hashed += 1
        else:
            hostnames.extend(names.split(","))
    return hostnames, hashed


def verify_trust_anchor(host_key_config, host, port):
    """Preflight: a usable trust anchor exists for host:port.

    Returns a short description of the anchor. Raises
    HostKeyConfigError (with the first-trust / repair steps) when there
    is no pin and no known_hosts entry for the host, or when an
    explicitly named known_hosts file is unreadable/corrupt — even with
    a pin, matching resolve_host_key_config's refusal of an explicitly
    named missing file. deploy-demo.sh runs this before its test gate
    so a missing anchor fails in seconds, not after the full gate.
    """
    pinned = host_key_config.get("pinned_fingerprint")
    known = host_key_config.get("known_hosts")
    explicit = host_key_config.get("known_hosts_explicit")
    if pinned and not explicit:
        return f"pinned host-key fingerprint {pinned}"
    if not known:
        if pinned:
            return f"pinned host-key fingerprint {pinned}"
        raise HostKeyConfigError(
            first_trust_hint(host, port, "~/.ssh/known_hosts"))
    hostnames, hashed = _read_known_hosts_entries(known, host, port)
    if not hostnames and not hashed:
        raise _known_hosts_error(
            known,
            "contains no usable host-key entries (empty or corrupt)",
            host, port)
    if pinned:
        return f"pinned host-key fingerprint {pinned}"
    wanted = {host.lower(), f"[{host}]:{port}".lower()}
    if any(name.lower() in wanted for name in hostnames):
        return f"known_hosts entry for {host} in {known}"
    if hashed:
        if paramiko is not None:
            # Hashed entries can only be matched by hashing the host
            # name the OpenSSH way; paramiko does that authoritatively.
            try:
                keys = paramiko.HostKeys(known)
            except Exception as exc:  # noqa: BLE001 - wrapped below
                raise _known_hosts_error(
                    known,
                    f"cannot be parsed ({exc.__class__.__name__})",
                    host, port) from exc
            if keys.lookup(host) or keys.lookup(f"[{host}]:{port}"):
                return f"hashed known_hosts entry for {host} in {known}"
        else:
            return (f"hashed known_hosts entries in {known} (host entry "
                    "cannot be confirmed without paramiko; the connection "
                    "itself still verifies the key)")
    raise HostKeyConfigError(
        f"no known_hosts entry for {host} (port {port}) in {known}; "
        "the deploy would be refused at connect time.\n"
        + first_trust_hint(host, port, known))


class _RejectPasswordAction(argparse.Action):
    """--password exists only to fail helpfully; the value is never echoed."""

    def __init__(self, option_strings, dest, **kwargs):
        kwargs.setdefault("nargs", "?")
        kwargs.setdefault("const", "")
        kwargs.setdefault("default", None)
        super().__init__(option_strings, dest, **kwargs)

    def __call__(self, parser, namespace, values, option_string=None):
        parser.error(
            "--password is refused: command-line passwords are visible in "
            "the process list and shell history. Put SERVER_PASSWORD in the "
            "env file (--env-file) or export it in the environment instead.")


def add_ssh_arguments(parser):
    parser.add_argument(
        "--password", action=_RejectPasswordAction,
        help="REFUSED: put SERVER_PASSWORD in the env file or environment")
    parser.add_argument(
        "--password-env", default="SERVER_PASSWORD",
        help="env key holding the password (default SERVER_PASSWORD)")
    parser.add_argument(
        "--known-hosts",
        help="known_hosts file (default SERVER_KNOWN_HOSTS from the env "
             "file/environment, or ~/.ssh/known_hosts)")
    parser.add_argument(
        "--host-key-sha256",
        help="pinned server host-key fingerprint, SHA256:<base64> "
             "(default SERVER_HOST_KEY_SHA256 from the env "
             "file/environment)")
    parser.add_argument(
        "--preflight-host-key", action="store_true",
        help="only verify a usable SSH trust anchor (pin or known_hosts "
             "entry) exists for the target host, then exit; no connection")


_PolicyBase = paramiko.MissingHostKeyPolicy if paramiko is not None else object


class _PinnedHostKeyPolicy(_PolicyBase):
    """Accept only the pinned fingerprint; anything else is refused."""

    def __init__(self, pinned_fingerprint, host="", port=22):
        self.pinned = pinned_fingerprint
        self.host = host
        self.port = port

    def missing_host_key(self, client, hostname, key):
        presented = host_key_fingerprint(key)
        if presented == self.pinned:
            return
        raise HostKeyMismatchError(
            f"WARNING: SSH host key mismatch for {hostname}: server "
            f"presented {presented}, pinned fingerprint is {self.pinned}; "
            "refusing to connect. This can mean the server was "
            "reinstalled/rekeyed, or a man-in-the-middle interception. "
            "Verify the new fingerprint out of band (server console: "
            "`ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`) before "
            "updating SERVER_HOST_KEY_SHA256 / --host-key-sha256; if it "
            "does not match the console value, stop.")


def _safe_fingerprint(key):
    if key is None:
        return None
    try:
        return host_key_fingerprint(key)
    except Exception:  # noqa: BLE001 - fingerprint is best-effort context
        return None


def connect_ssh(host, port, user, password, key_file, timeout, host_key_config):
    """Connect with host-key verification; see the rules at the top."""
    if paramiko is None:
        raise RuntimeError("paramiko is required: python -m pip install paramiko")
    kwargs = dict(
        hostname=host,
        port=port,
        username=user,
        timeout=timeout,
        banner_timeout=timeout,
        auth_timeout=timeout,
        # Never scan the default keys under local ~/.ssh, never touch
        # ssh-agent: the auth method is decided by the arguments, avoiding
        # accidental use of unrelated private keys.
        look_for_keys=False,
        allow_agent=False,
    )
    if key_file:
        kwargs["key_filename"] = key_file
    else:
        kwargs["password"] = password
    client = paramiko.SSHClient()
    pinned = host_key_config.get("pinned_fingerprint")
    if pinned:
        # The pin is the trust anchor; known_hosts is not consulted, so a
        # stale known_hosts entry cannot override the explicit pin. An
        # explicitly named known_hosts file is still validated, matching
        # resolve_host_key_config's refusal of an explicit missing file.
        if host_key_config.get("known_hosts_explicit"):
            verify_trust_anchor(host_key_config, host, port)
        client.set_missing_host_key_policy(
            _PinnedHostKeyPolicy(pinned, host, port))
    else:
        known = host_key_config.get("known_hosts")
        if not known:
            raise HostKeyConfigError(
                first_trust_hint(host, port, "~/.ssh/known_hosts"))
        try:
            client.load_host_keys(known)
        except Exception as exc:  # noqa: BLE001 - wrapped, never raw
            # Do not include str(exc): paramiko's InvalidHostKey embeds
            # the offending line, which could be anything pasted there.
            detail = getattr(exc, "strerror", None) or exc.__class__.__name__
            raise _known_hosts_error(
                known, f"cannot be read or parsed ({detail})",
                host, port) from exc
        get_host_keys = getattr(client, "get_host_keys", None)
        if callable(get_host_keys):
            try:
                usable = len(get_host_keys())
            except Exception:  # noqa: BLE001 - count is best-effort
                usable = None
            if usable == 0:
                raise _known_hosts_error(
                    known,
                    "contains no usable host-key entries (empty or corrupt)",
                    host, port)
        client.set_missing_host_key_policy(paramiko.RejectPolicy())
    try:
        client.connect(**kwargs)
    except HostKeyMismatchError:
        raise
    except Exception as exc:
        # Turn paramiko's unknown/changed-key errors into the actionable
        # first-trust / re-verify instructions. A changed key
        # (BadHostKeyException) gets its own man-in-the-middle warning,
        # distinct from a merely unknown key.
        if type(exc).__name__ == "BadHostKeyException":
            known = host_key_config.get("known_hosts") or "~/.ssh/known_hosts"
            raise HostKeyMismatchError(changed_host_key_hint(
                host, port, known,
                presented=_safe_fingerprint(getattr(exc, "key", None)),
                expected=_safe_fingerprint(
                    getattr(exc, "expected_key", None)))) from exc
        if "not found in known_hosts" in str(exc):
            known = host_key_config.get("known_hosts") or "~/.ssh/known_hosts"
            raise HostKeyMismatchError(
                f"SSH host key for {host} is not in {known}.\n"
                + first_trust_hint(host, port, known)) from exc
        raise
    return client

# --- end SSH host-key block ---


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
    return connect_ssh(args.host, args.ssh_port, args.user, args.password,
                       args.key_file, args.connect_timeout,
                       args.host_key_config)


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

def build_parser():
    parser = argparse.ArgumentParser(description="Remote single-binary deployment (idempotent + auto rollback)")
    parser.add_argument("--binary", help="path to the local build artifact (required unless --preflight-host-key)")
    parser.add_argument("--env-file", default="secrets.env", help="credentials file (default ./secrets.env)")
    parser.add_argument("--host", help="SSH host (default SERVER_HOST from the env file/environment)")
    parser.add_argument("--ssh-port", type=int, help="SSH port (default SERVER_SSH_PORT from the env file/environment, or 22)")
    parser.add_argument("--user", help="SSH user (default SERVER_USER from the env file/environment, or root)")
    add_ssh_arguments(parser)
    parser.add_argument("--key-file", help="use private-key authentication instead")
    parser.add_argument("--remote-dir", help="remote install directory, e.g. /opt/durlinks-demo (required unless --preflight-host-key)")
    parser.add_argument("--remote-name", help="remote file name (defaults to the local file name)")
    parser.add_argument("--service", default="", help="systemd service name; leave empty to replace the file without restarting")
    parser.add_argument("--health", action="append", default=[], help="health check URL, repeatable")
    parser.add_argument("--backup-keep", type=int, default=5, help="number of backups to keep (default 5)")
    parser.add_argument("--force", action="store_true", help="redeploy even when the sha matches")
    parser.add_argument("--dry-run", action="store_true", help="diff check only; no upload, no restart")
    parser.add_argument("--connect-timeout", type=float, default=20)
    return parser


def main():
    parser = build_parser()
    args = parser.parse_args()

    started_all = time.time()
    env = parse_env(args.env_file)
    try:
        settings = resolve_connection_settings(
            cli_host=args.host, cli_user=args.user, cli_port=args.ssh_port,
            env=env, default_user="root")
    except DeployConfigError as exc:
        sys.exit(str(exc))
    args.host = settings["host"]
    args.user = settings["user"]
    args.ssh_port = settings["port"]
    args.password = resolve_password(env, key=args.password_env)

    if not args.host:
        sys.exit("Missing --host, and SERVER_HOST is not set in the env "
                 "file or the environment")
    try:
        args.host_key_config = resolve_host_key_config(
            cli_known_hosts=args.known_hosts,
            cli_fingerprint=args.host_key_sha256,
            env=env, host=args.host, port=args.ssh_port)
        if args.preflight_host_key:
            anchor = verify_trust_anchor(args.host_key_config,
                                         args.host, args.ssh_port)
            log(f"SSH trust anchor OK for {args.host}:{args.ssh_port}: "
                f"{anchor}", "✔")
            return
    except HostKeyConfigError as exc:
        sys.exit(str(exc))
    if not args.binary or not args.remote_dir:
        parser.error("--binary and --remote-dir are required "
                     "(unless --preflight-host-key)")
    if not args.key_file and not args.password:
        sys.exit(f"Missing password: set {args.password_env} in the env file "
                 "or the environment (command-line --password is refused)")

    binary = os.path.abspath(args.binary)
    if not os.path.isfile(binary):
        sys.exit(f"Local file not found: {binary}")

    local_sha = sha256_file(binary)
    local_size = os.path.getsize(binary)

    log(f"Target {args.user}@{args.host}:{args.ssh_port}", "▶")

    try:
        client = connect(args)
    except (HostKeyMismatchError, HostKeyConfigError, RuntimeError) as exc:
        sys.exit(str(exc))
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
