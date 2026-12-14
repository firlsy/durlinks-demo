#!/usr/bin/env python3
"""Post-deploy verification for the durlinks-demo server (roadmap id3/id4).

Runs over SSH (same connection approach as remote_deploy.py: paramiko,
no default keys, no agent, password from env file/environment only, and
host-key verification via known_hosts or a pinned SERVER_HOST_KEY_SHA256
fingerprint — never silent first-use trust; source priority CLI > env
file > process environment, so an explicit --env-file is authoritative
over residual environment values) and checks that the
just-deployed binary is really the one serving traffic:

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
import base64
import binascii
import hashlib
import os
import re
import shlex
import sys
import time

try:
    import paramiko
except ImportError:
    # Optional at import time so the pure helpers stay testable without
    # it; connect_ssh refuses to run without paramiko.
    paramiko = None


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


def connect(host, port, user, password, key_file, timeout=30, host_key_config=None):
    return connect_ssh(host, port, user, password, key_file, timeout,
                       host_key_config or {})


def run(client, cmd, timeout=60):
    stdin, stdout, stderr = client.exec_command(cmd, timeout=timeout)
    out = stdout.read().decode("utf-8", "replace")
    err = stderr.read().decode("utf-8", "replace")
    code = stdout.channel.recv_exit_status()
    return code, out, err


def shell_quote(s: str) -> str:
    return shlex.quote(s)


def build_parser():
    parser = argparse.ArgumentParser(description="Post-deploy verification (id3/id4)")
    parser.add_argument("--env-file", required=True, help="credentials file")
    parser.add_argument("--host", help="SSH host (default SERVER_HOST from the env file/environment)")
    parser.add_argument("--ssh-port", type=int, help="SSH port (default SERVER_SSH_PORT from the env file/environment, or 22)")
    parser.add_argument("--user", help="SSH user (default SERVER_USER from the env file/environment)")
    add_ssh_arguments(parser)
    parser.add_argument("--key-file", help="private key instead of password auth")
    parser.add_argument("--remote-dir", default="/opt/durlinks-demo")
    parser.add_argument("--service", default="durlinks-demo")
    parser.add_argument("--admin-css", help="SHA1-first-10 of webadmin/static/admin.css")
    parser.add_argument("--admin-v2-css", help="SHA1-first-10 of webadmin/static/admin.v2.css")
    parser.add_argument("--admin-js", help="SHA1-first-10 of webadmin/static/admin.js")
    parser.add_argument("--app-css", help="SHA1-first-10 of web/static/css/app.css")
    parser.add_argument("--expected-version", help="version from docs/VERSION.md, e.g. 1.8.35")
    parser.add_argument("--feature-string", help="string only the new build contains (checked in served admin.js)")
    return parser


def main():
    parser = build_parser()
    args = parser.parse_args()

    env = parse_env(args.env_file)
    try:
        settings = resolve_connection_settings(
            cli_host=args.host, cli_user=args.user, cli_port=args.ssh_port,
            env=env)
    except DeployConfigError as exc:
        print(str(exc), file=sys.stderr)
        return 2
    host = settings["host"]
    port = settings["port"]
    user = settings["user"]
    password = resolve_password(env, key=args.password_env)
    try:
        host_key_config = resolve_host_key_config(
            cli_known_hosts=args.known_hosts,
            cli_fingerprint=args.host_key_sha256,
            env=env, host=host, port=port)
        if args.preflight_host_key:
            if not host:
                print("missing SSH host: need SERVER_HOST in the env file "
                      "or environment (or --host)", file=sys.stderr)
                return 2
            anchor = verify_trust_anchor(host_key_config, host, port)
            log(f"SSH trust anchor OK for {host}:{port}: {anchor}", "✔")
            return 0
    except HostKeyConfigError as exc:
        print(str(exc), file=sys.stderr)
        return 2
    if not host or not user or (not password and not args.key_file):
        print("missing SSH credentials: need SERVER_HOST / SERVER_USER / SERVER_PASSWORD (or --key-file) "
              "in the env file or environment", file=sys.stderr)
        return 2
    missing_assets = [name for name, value in (
        ("--admin-css", args.admin_css),
        ("--admin-v2-css", args.admin_v2_css),
        ("--admin-js", args.admin_js),
        ("--app-css", args.app_css)) if not value]
    if missing_assets:
        parser.error("the following arguments are required (unless "
                     "--preflight-host-key): " + ", ".join(missing_assets))

    failures = []

    def check(name, ok, detail=""):
        mark = "✔" if ok else "✘"
        log(f"{name} {detail}".strip(), mark)
        if not ok:
            failures.append(name)

    log(f"Target {user}@{host}:{port}", "▶")
    try:
        client = connect(host, port, user, password, args.key_file, host_key_config=host_key_config)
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
