#!/usr/bin/env python3
"""Unit tests for the SSH host-key / credential rules shared by
remote_deploy.py and post_deploy_check.py.

Run with the system python3 (paramiko NOT required — the pure helpers
must stay importable/testable without it):

    python3 -m unittest deploy.go.test_deploy_hostkey   # from repo root, or
    python3 deploy/go/test_deploy_hostkey.py
"""
import base64
import hashlib
import importlib.util
import os
import pathlib
import subprocess
import sys
import tempfile
import unittest

HERE = pathlib.Path(__file__).resolve().parent


def load_module(name):
    spec = importlib.util.spec_from_file_location(name, HERE / f"{name}.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


MODULES = [load_module("remote_deploy"), load_module("post_deploy_check")]

# A fixed fake key blob and its OpenSSH-style fingerprint.
FAKE_BLOB = b"fake-host-key-blob-for-tests"
FAKE_DIGEST = hashlib.sha256(FAKE_BLOB).digest()
FAKE_FP = "SHA256:" + base64.b64encode(FAKE_DIGEST).decode().rstrip("=")


class FakeKey:
    def asbytes(self):
        return FAKE_BLOB


class FingerprintTests(unittest.TestCase):
    def test_normalize_forms(self):
        for mod in MODULES:
            self.assertEqual(mod.normalize_host_key_fingerprint(FAKE_FP), FAKE_FP)
            self.assertEqual(
                mod.normalize_host_key_fingerprint(FAKE_FP[len("SHA256:"):]), FAKE_FP)
            self.assertEqual(
                mod.normalize_host_key_fingerprint(FAKE_FP + "="), FAKE_FP)
            self.assertEqual(
                mod.normalize_host_key_fingerprint(FAKE_DIGEST.hex()), FAKE_FP)
            self.assertEqual(
                mod.normalize_host_key_fingerprint("  " + FAKE_FP + "  "), FAKE_FP)

    def test_normalize_rejects_garbage(self):
        for mod in MODULES:
            for bad in ["", "SHA256:", "not-a-fingerprint!!", "aGVsbG8=",
                        FAKE_DIGEST.hex()[:-2]]:
                with self.assertRaises(mod.HostKeyConfigError, msg=bad):
                    mod.normalize_host_key_fingerprint(bad)

    def test_fingerprint_of_key(self):
        for mod in MODULES:
            self.assertEqual(mod.host_key_fingerprint(FakeKey()), FAKE_FP)
            self.assertEqual(mod.host_key_fingerprint(FAKE_BLOB), FAKE_FP)


class ResolveConfigTests(unittest.TestCase):
    def resolve(self, mod, **kw):
        kw.setdefault("env", {})
        kw.setdefault("environ", {})
        kw.setdefault("host", "server.example")
        kw.setdefault("port", 2222)
        kw.setdefault("home", "/home/tester")
        kw.setdefault("path_exists", lambda p: False)
        return mod.resolve_host_key_config(**kw)

    def test_no_trust_anchor_refuses_with_first_trust_hint(self):
        for mod in MODULES:
            with self.assertRaises(mod.HostKeyConfigError) as cm:
                self.resolve(mod)
            msg = str(cm.exception)
            self.assertIn("ssh-keyscan -t ed25519 -p 2222 'server.example'", msg)
            self.assertIn("mkdir -p ~/.ssh && chmod 700 ~/.ssh", msg)
            self.assertIn("ssh-keygen -lf", msg)
            self.assertIn("/home/tester/.ssh/known_hosts", msg)
            self.assertIn("SERVER_HOST_KEY_SHA256", msg)

    def test_pin_alone_is_enough(self):
        for mod in MODULES:
            cfg = self.resolve(mod, env={"SERVER_HOST_KEY_SHA256": FAKE_FP})
            self.assertEqual(cfg["pinned_fingerprint"], FAKE_FP)
            self.assertIsNone(cfg["known_hosts"])

    def test_existing_default_known_hosts_is_enough(self):
        for mod in MODULES:
            cfg = self.resolve(
                mod, path_exists=lambda p: p == "/home/tester/.ssh/known_hosts")
            self.assertEqual(cfg["known_hosts"], "/home/tester/.ssh/known_hosts")
            self.assertIsNone(cfg["pinned_fingerprint"])

    def test_explicit_missing_known_hosts_refuses_even_with_pin(self):
        for mod in MODULES:
            with self.assertRaises(mod.HostKeyConfigError) as cm:
                self.resolve(mod, cli_known_hosts="/nope/known_hosts",
                             cli_fingerprint=FAKE_FP)
            self.assertIn("/nope/known_hosts", str(cm.exception))

    def test_precedence_cli_over_env_file_over_environ(self):
        # An explicit env file is authoritative: residual process-env
        # values never override it, they only fill keys the file lacks.
        other = "SHA256:" + base64.b64encode(b"\x01" * 32).decode().rstrip("=")
        for mod in MODULES:
            cfg = self.resolve(
                mod,
                cli_fingerprint=FAKE_FP,
                environ={"SERVER_HOST_KEY_SHA256": other},
                env={"SERVER_HOST_KEY_SHA256": other})
            self.assertEqual(cfg["pinned_fingerprint"], FAKE_FP)
            cfg = self.resolve(
                mod,
                environ={"SERVER_HOST_KEY_SHA256": other,
                         "SERVER_KNOWN_HOSTS": "/env/known_hosts"},
                env={"SERVER_HOST_KEY_SHA256": FAKE_FP,
                     "SERVER_KNOWN_HOSTS": "/file/known_hosts"},
                path_exists=lambda p: True)
            self.assertEqual(cfg["pinned_fingerprint"], FAKE_FP)
            self.assertEqual(cfg["known_hosts"], "/file/known_hosts")
            self.assertTrue(cfg["known_hosts_explicit"])
            # Environment fills only what the file lacks.
            cfg = self.resolve(
                mod,
                environ={"SERVER_HOST_KEY_SHA256": FAKE_FP,
                         "SERVER_KNOWN_HOSTS": "/env/known_hosts"},
                env={},
                path_exists=lambda p: True)
            self.assertEqual(cfg["pinned_fingerprint"], FAKE_FP)
            self.assertEqual(cfg["known_hosts"], "/env/known_hosts")

    def test_bad_pin_in_env_refuses(self):
        for mod in MODULES:
            with self.assertRaises(mod.HostKeyConfigError):
                self.resolve(mod, env={"SERVER_HOST_KEY_SHA256": "garbage!!"})


class PasswordTests(unittest.TestCase):
    def test_resolve_password_env_sources(self):
        for mod in MODULES:
            self.assertEqual(
                mod.resolve_password({"SERVER_PASSWORD": "from-file"}, {}),
                "from-file")
            self.assertEqual(
                mod.resolve_password({"SERVER_PASSWORD": "from-file"},
                                     {"SERVER_PASSWORD": "from-environ"}),
                "from-file")
            self.assertEqual(
                mod.resolve_password({}, {"SERVER_PASSWORD": "from-environ"}),
                "from-environ")
            self.assertEqual(mod.resolve_password({}, {}), "")
            self.assertEqual(
                mod.resolve_password({"CUSTOM": "x"}, {}, key="CUSTOM"), "x")

    def test_password_flag_refused_without_echoing_value(self):
        cases = [
            ["remote_deploy.py", "--binary", "x", "--remote-dir", "/opt/x",
             "--password", "s3cr3t-value"],
            ["remote_deploy.py", "--password=s3cr3t-value"],
            ["post_deploy_check.py", "--env-file", "x.env",
             "--admin-css", "a", "--admin-v2-css", "b", "--admin-js", "c",
             "--app-css", "d", "--password", "s3cr3t-value"],
            # No value at all: still the helpful refusal, not an
            # argparse "expected one argument" or a silent accept.
            ["remote_deploy.py", "--binary", "x", "--remote-dir", "/opt/x",
             "--password"],
            ["post_deploy_check.py", "--env-file", "x.env", "--password"],
            ["remote_deploy.py", "--password", "--binary", "x",
             "--remote-dir", "/opt/x"],
        ]
        for argv in cases:
            proc = subprocess.run(
                [sys.executable, str(HERE / argv[0])] + argv[1:],
                capture_output=True, text=True, timeout=30)
            self.assertNotEqual(proc.returncode, 0, argv)
            self.assertIn("--password is refused", proc.stderr)
            self.assertNotIn("s3cr3t-value", proc.stderr + proc.stdout)

    def test_no_trust_anchor_fails_before_connecting(self):
        # End to end (no paramiko needed): env file with credentials but no
        # known_hosts anywhere and no pin must exit with the hint, not try
        # to connect. HOME points at an empty dir so ~/.ssh/known_hosts is
        # absent; SERVER_* trust vars are scrubbed from the environment.
        import tempfile
        with tempfile.TemporaryDirectory() as td:
            env_file = os.path.join(td, "secrets.env")
            with open(env_file, "w", encoding="utf-8") as fh:
                fh.write("SERVER_HOST=server.example\nSERVER_USER=root\n"
                         "SERVER_PASSWORD=from-file\n")
            binary = os.path.join(td, "bin")
            pathlib.Path(binary).write_bytes(b"x")
            environ = {k: v for k, v in os.environ.items()
                       if not k.startswith("SERVER_")}
            environ["HOME"] = td
            proc = subprocess.run(
                [sys.executable, str(HERE / "remote_deploy.py"),
                 "--binary", binary, "--env-file", env_file,
                 "--remote-dir", "/opt/x"],
                capture_output=True, text=True, timeout=30, env=environ)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("ssh-keyscan", proc.stderr + proc.stdout)
            self.assertNotIn("from-file", proc.stderr + proc.stdout)


class PinnedPolicyTests(unittest.TestCase):
    def test_matching_pin_accepts_mismatching_refuses(self):
        for mod in MODULES:
            policy = mod._PinnedHostKeyPolicy(FAKE_FP, "server.example", 22)
            policy.missing_host_key(None, "server.example", FakeKey())  # no raise
            other = "SHA256:" + base64.b64encode(b"\x02" * 32).decode().rstrip("=")
            policy = mod._PinnedHostKeyPolicy(other, "server.example", 22)
            with self.assertRaises(mod.HostKeyMismatchError) as cm:
                policy.missing_host_key(None, "server.example", FakeKey())
            self.assertIn(FAKE_FP, str(cm.exception))
            self.assertIn(other, str(cm.exception))


class ConnectPolicyTests(unittest.TestCase):
    """connect_ssh wires RejectPolicy+known_hosts, or the pin policy."""

    def fake_paramiko(self, load_error=None, connect_error=None,
                      host_keys_count=1):
        calls = {}

        class RejectPolicy:
            pass

        class MissingHostKeyPolicy:
            pass

        class SSHClient:
            def load_host_keys(self, path):
                calls["loaded"] = path
                if load_error is not None:
                    raise load_error

            def get_host_keys(self):
                return {f"host{i}": object()
                        for i in range(host_keys_count)}

            def set_missing_host_key_policy(self, policy):
                calls["policy"] = policy

            def connect(self, **kwargs):
                calls["kwargs"] = kwargs
                if connect_error is not None:
                    raise connect_error

        class FakeParamiko:
            pass

        fake = FakeParamiko()
        fake.SSHClient = SSHClient
        fake.RejectPolicy = RejectPolicy
        fake.MissingHostKeyPolicy = MissingHostKeyPolicy
        return fake, calls, RejectPolicy

    def test_known_hosts_path_uses_reject_policy(self):
        for mod in MODULES:
            fake, calls, reject = self.fake_paramiko()
            old = mod.paramiko
            mod.paramiko = fake
            try:
                mod.connect_ssh("h", 22, "u", "pw", None, 5,
                                {"known_hosts": "/kh", "pinned_fingerprint": None})
            finally:
                mod.paramiko = old
            self.assertEqual(calls["loaded"], "/kh")
            self.assertIsInstance(calls["policy"], reject)
            self.assertEqual(calls["kwargs"]["password"], "pw")
            self.assertFalse(calls["kwargs"]["look_for_keys"])
            self.assertFalse(calls["kwargs"]["allow_agent"])

    def test_pin_path_uses_pinned_policy_and_skips_known_hosts(self):
        for mod in MODULES:
            fake, calls, _ = self.fake_paramiko()
            old = mod.paramiko
            mod.paramiko = fake
            try:
                mod.connect_ssh("h", 22, "u", None, "/key", 5,
                                {"known_hosts": "/kh",
                                 "pinned_fingerprint": FAKE_FP})
            finally:
                mod.paramiko = old
            self.assertNotIn("loaded", calls)
            self.assertIsInstance(calls["policy"], mod._PinnedHostKeyPolicy)
            self.assertEqual(calls["policy"].pinned, FAKE_FP)
            self.assertEqual(calls["kwargs"]["key_filename"], "/key")


def extract_ssh_block(path):
    text = pathlib.Path(path).read_text(encoding="utf-8")
    start = text.index("# --- SSH host-key verification + credential sourcing")
    end_marker = "# --- end SSH host-key block ---"
    end = text.index(end_marker, start) + len(end_marker)
    return text[start:end]


class BlockConsistencyTests(unittest.TestCase):
    def test_ssh_block_verbatim_identical_in_both_scripts(self):
        # The duplicated logic must not drift: deploy and post-check
        # resolving credentials/trust differently is exactly the bug
        # class this block exists to prevent.
        self.assertEqual(extract_ssh_block(HERE / "remote_deploy.py"),
                         extract_ssh_block(HERE / "post_deploy_check.py"))


class BlankValueTests(unittest.TestCase):
    """Whitespace-only pin/known_hosts is an error from every source,
    never a silent downgrade that ignores the env file's real value."""

    def resolve(self, mod, **kw):
        kw.setdefault("env", {})
        kw.setdefault("environ", {})
        kw.setdefault("host", "server.example")
        kw.setdefault("port", 22)
        kw.setdefault("home", "/home/tester")
        kw.setdefault("path_exists", lambda p: False)
        return mod.resolve_host_key_config(**kw)

    def test_blank_pin_every_source(self):
        for mod in MODULES:
            cases = [
                # CLI blank must not ignore the file's real pin.
                dict(cli_fingerprint="   ",
                     env={"SERVER_HOST_KEY_SHA256": FAKE_FP}),
                dict(cli_fingerprint="",
                     env={"SERVER_HOST_KEY_SHA256": FAKE_FP}),
                # Residual environment blank must not shadow the file.
                dict(environ={"SERVER_HOST_KEY_SHA256": " \t "},
                     env={"SERVER_HOST_KEY_SHA256": FAKE_FP}),
                dict(env={"SERVER_HOST_KEY_SHA256": "   "},
                     environ={"SERVER_HOST_KEY_SHA256": FAKE_FP}),
                dict(cli_fingerprint="  "),
            ]
            for kw in cases:
                with self.assertRaises(mod.HostKeyConfigError, msg=str(kw)) as cm:
                    self.resolve(mod, **kw)
                self.assertIn("blank", str(cm.exception))
                self.assertIn("SERVER_HOST_KEY_SHA256", str(cm.exception))

    def test_blank_known_hosts_every_source(self):
        for mod in MODULES:
            cases = [
                dict(cli_known_hosts="   ",
                     env={"SERVER_KNOWN_HOSTS": "/file/known_hosts",
                          "SERVER_HOST_KEY_SHA256": FAKE_FP}),
                dict(environ={"SERVER_KNOWN_HOSTS": "  "},
                     env={"SERVER_KNOWN_HOSTS": "/file/known_hosts",
                          "SERVER_HOST_KEY_SHA256": FAKE_FP}),
                dict(env={"SERVER_KNOWN_HOSTS": "   ",
                          "SERVER_HOST_KEY_SHA256": FAKE_FP}),
            ]
            for kw in cases:
                with self.assertRaises(mod.HostKeyConfigError, msg=str(kw)) as cm:
                    self.resolve(mod, **kw)
                self.assertIn("blank", str(cm.exception))
                self.assertIn("SERVER_KNOWN_HOSTS", str(cm.exception))

    def test_empty_env_value_means_unset(self):
        # A truly empty value in file/environment is the usual "unset"
        # convention and still falls through to the next source.
        for mod in MODULES:
            cfg = self.resolve(
                mod, env={"SERVER_HOST_KEY_SHA256": ""},
                environ={"SERVER_HOST_KEY_SHA256": FAKE_FP})
            self.assertEqual(cfg["pinned_fingerprint"], FAKE_FP)


class ConnectionSettingsTests(unittest.TestCase):
    def test_priority_cli_over_file_over_environ(self):
        for mod in MODULES:
            env = {"SERVER_HOST": "file.example", "SERVER_USER": "fileuser",
                   "SERVER_SSH_PORT": "2201"}
            environ = {"SERVER_HOST": "env.example", "SERVER_USER": "envuser",
                       "SERVER_SSH_PORT": "2202"}
            got = mod.resolve_connection_settings(env=env, environ=environ)
            self.assertEqual(got, {"host": "file.example",
                                   "user": "fileuser", "port": 2201})
            got = mod.resolve_connection_settings(
                cli_host="cli.example", cli_user="cliuser", cli_port=2203,
                env=env, environ=environ)
            self.assertEqual(got, {"host": "cli.example",
                                   "user": "cliuser", "port": 2203})
            got = mod.resolve_connection_settings(env={}, environ=environ)
            self.assertEqual(got, {"host": "env.example",
                                   "user": "envuser", "port": 2202})
            got = mod.resolve_connection_settings(
                env={}, environ={}, default_user="root")
            self.assertEqual(got, {"host": "", "user": "root", "port": 22})

    def test_bad_port_rejected_without_echoing_value(self):
        for mod in MODULES:
            with self.assertRaises(mod.DeployConfigError) as cm:
                mod.resolve_connection_settings(
                    env={"SERVER_SSH_PORT": "s3cr3t-not-a-port"}, environ={})
            self.assertNotIn("s3cr3t-not-a-port", str(cm.exception))
            with self.assertRaises(mod.DeployConfigError):
                mod.resolve_connection_settings(cli_port=70000, env={},
                                                environ={})
            with self.assertRaises(mod.DeployConfigError):
                mod.resolve_connection_settings(
                    env={}, environ={"SERVER_SSH_PORT": "   "})

    def test_blank_cli_host_or_user_rejected(self):
        for mod in MODULES:
            with self.assertRaises(mod.HostKeyConfigError):
                mod.resolve_connection_settings(cli_host="  ", env={},
                                                environ={})
            with self.assertRaises(mod.HostKeyConfigError):
                mod.resolve_connection_settings(cli_user="", env={},
                                                environ={})


class FingerprintNoEchoTests(unittest.TestCase):
    def test_parse_error_never_echoes_value(self):
        # A password pasted into SERVER_HOST_KEY_SHA256 must not land
        # in logs via the error message.
        for mod in MODULES:
            for bad in ["s3cr3t-password!!", "aGVsbG8="]:
                with self.assertRaises(mod.HostKeyConfigError) as cm:
                    mod.normalize_host_key_fingerprint(bad)
                self.assertNotIn(bad, str(cm.exception))
            with self.assertRaises(mod.HostKeyConfigError) as cm:
                mod.resolve_host_key_config(
                    env={"SERVER_HOST_KEY_SHA256": "s3cr3t-password!!"},
                    environ={}, host="server.example", port=22,
                    home="/home/tester", path_exists=lambda p: False)
            self.assertNotIn("s3cr3t-password", str(cm.exception))


class HintTests(unittest.TestCase):
    def test_first_trust_hint_contents_and_quoting(self):
        for mod in MODULES:
            msg = mod.first_trust_hint("server.example", 2222,
                                       "/home/tester/.ssh/known_hosts")
            self.assertIn("mkdir -p ~/.ssh && chmod 700 ~/.ssh", msg)
            self.assertIn("ssh-keyscan -t ed25519 -p 2222 'server.example'", msg)
            self.assertIn("ssh-keygen -lf", msg)
            self.assertIn("'/home/tester/.ssh/known_hosts'", msg)
            # A path with spaces is shell-quoted everywhere it appears.
            msg = mod.first_trust_hint("server.example", 2222,
                                       "/home/tester/my dir/known_hosts")
            self.assertIn("mkdir -p '/home/tester/my dir' "
                          "&& chmod 700 '/home/tester/my dir'", msg)
            self.assertIn("'/home/tester/my dir/known_hosts'", msg)
            self.assertIn("chmod 600", msg)
            self.assertIn("man-in-the-middle", msg)
            # Custom directory: mkdir/chmod target that directory, quoted.
            msg = mod.first_trust_hint("server.example", 22,
                                       "/srv/ssh dir/known_hosts")
            self.assertIn("mkdir -p '/srv/ssh dir' && chmod 700 '/srv/ssh dir'",
                          msg)

    def test_changed_key_hint_is_distinct(self):
        for mod in MODULES:
            msg = mod.changed_host_key_hint(
                "server.example", 2222, "/home/tester/.ssh/known_hosts",
                presented=FAKE_FP, expected="SHA256:expected")
            self.assertIn("CHANGED", msg)
            self.assertIn("man-in-the-middle", msg)
            self.assertIn("out of band", msg)
            self.assertIn("ssh-keygen -R '[server.example]:2222' "
                          "-f '/home/tester/.ssh/known_hosts'", msg)
            self.assertIn("ssh-keyscan -t ed25519 -p 2222 'server.example'", msg)
            self.assertIn("ssh-keygen -lf", msg)
            self.assertIn(FAKE_FP, msg)
            # Standard port: removal target is the bare host.
            msg = mod.changed_host_key_hint(
                "server.example", 22, "/home/tester/.ssh/known_hosts")
            self.assertIn("ssh-keygen -R 'server.example'", msg)


class VerifyTrustAnchorTests(unittest.TestCase):
    def write_known_hosts(self, td, content):
        path = os.path.join(td, "known_hosts")
        with open(path, "w", encoding="utf-8") as fh:
            fh.write(content)
        return path

    def usable_line(self, names):
        key = base64.b64encode(b"\x00" * 32).decode()
        return f"{names} ssh-ed25519 {key}\n"

    def test_pin_alone_ok_and_entry_presence(self):
        for mod in MODULES:
            desc = mod.verify_trust_anchor(
                {"known_hosts": None, "known_hosts_explicit": False,
                 "pinned_fingerprint": FAKE_FP}, "server.example", 22)
            self.assertIn(FAKE_FP, desc)
            with tempfile.TemporaryDirectory() as td:
                path = self.write_known_hosts(
                    td, self.usable_line("other.example"))
                cfg = {"known_hosts": path, "known_hosts_explicit": False,
                       "pinned_fingerprint": None}
                # File exists but has no entry for this host: early
                # failure with the first-trust steps.
                with self.assertRaises(mod.HostKeyConfigError) as cm:
                    mod.verify_trust_anchor(cfg, "server.example", 22)
                self.assertIn("no known_hosts entry", str(cm.exception))
                self.assertIn("ssh-keyscan -t ed25519", str(cm.exception))
                # [host]:port entry satisfies a non-standard port.
                path = self.write_known_hosts(
                    td, self.usable_line("[server.example]:2222"))
                cfg["known_hosts"] = path
                desc = mod.verify_trust_anchor(cfg, "server.example", 2222)
                self.assertIn("known_hosts entry", desc)

    def test_unreadable_and_corrupt_known_hosts_wrapped(self):
        for mod in MODULES:
            with tempfile.TemporaryDirectory() as td:
                # A directory as the path: open() raises IsADirectoryError
                # even when tests run as root (chmod 0 would still read).
                cfg = {"known_hosts": td, "known_hosts_explicit": True,
                       "pinned_fingerprint": None}
                with self.assertRaises(mod.HostKeyConfigError) as cm:
                    mod.verify_trust_anchor(cfg, "server.example", 22)
                msg = str(cm.exception)
                self.assertIn(td, msg)
                self.assertIn("cannot be read", msg)
                self.assertIn("chmod 600", msg)
                # Corrupt-only file: no usable entries.
                path = self.write_known_hosts(
                    td, "garbage line\nserver.example ssh-ed25519 !!!bad64\n")
                cfg = {"known_hosts": path, "known_hosts_explicit": False,
                       "pinned_fingerprint": None}
                with self.assertRaises(mod.HostKeyConfigError) as cm:
                    mod.verify_trust_anchor(cfg, "server.example", 22)
                self.assertIn("no usable host-key entries",
                              str(cm.exception))
                self.assertIn(path, str(cm.exception))
                # Explicit corrupt file is refused even with a pin,
                # matching the explicit-missing-file rule.
                cfg["known_hosts_explicit"] = True
                cfg["pinned_fingerprint"] = FAKE_FP
                with self.assertRaises(mod.HostKeyConfigError):
                    mod.verify_trust_anchor(cfg, "server.example", 22)


class ConnectErrorWrappingTests(ConnectPolicyTests):
    def connect_with(self, mod, fake, cfg):
        old = mod.paramiko
        mod.paramiko = fake
        try:
            return mod.connect_ssh("server.example", 2222, "u", "pw", None,
                                   5, cfg)
        finally:
            mod.paramiko = old

    def test_unreadable_known_hosts_wrapped_not_traceback(self):
        for mod in MODULES:
            fake, _, _ = self.fake_paramiko(
                load_error=PermissionError(13, "Permission denied"))
            with self.assertRaises(mod.HostKeyConfigError) as cm:
                self.connect_with(mod, fake,
                                  {"known_hosts": "/home/tester/.ssh/known_hosts",
                                   "known_hosts_explicit": False,
                                   "pinned_fingerprint": None})
            msg = str(cm.exception)
            self.assertIn("/home/tester/.ssh/known_hosts", msg)
            self.assertIn("cannot be read or parsed", msg)
            self.assertIn("chmod 600", msg)

    def test_empty_known_hosts_wrapped(self):
        for mod in MODULES:
            fake, _, _ = self.fake_paramiko(host_keys_count=0)
            with self.assertRaises(mod.HostKeyConfigError) as cm:
                self.connect_with(mod, fake,
                                  {"known_hosts": "/kh",
                                   "known_hosts_explicit": False,
                                   "pinned_fingerprint": None})
            self.assertIn("no usable host-key entries", str(cm.exception))

    def test_bad_host_key_gets_changed_key_warning(self):
        class BadHostKeyException(Exception):
            def __init__(self):
                super().__init__("raw paramiko text with full key blobs")
                self.key = FakeKey()
                self.expected_key = FakeKey()

        for mod in MODULES:
            fake, _, _ = self.fake_paramiko(
                connect_error=BadHostKeyException())
            with self.assertRaises(mod.HostKeyMismatchError) as cm:
                self.connect_with(mod, fake,
                                  {"known_hosts": "/home/tester/.ssh/known_hosts",
                                   "known_hosts_explicit": False,
                                   "pinned_fingerprint": None})
            msg = str(cm.exception)
            self.assertIn("CHANGED", msg)
            self.assertIn("man-in-the-middle", msg)
            self.assertIn("ssh-keygen -R '[server.example]:2222'", msg)
            self.assertIn(FAKE_FP, msg)
            self.assertNotIn("raw paramiko text", msg)

    def test_unknown_host_key_gets_first_trust_hint(self):
        for mod in MODULES:
            fake, _, _ = self.fake_paramiko(connect_error=Exception(
                "Server 'server.example' not found in known_hosts"))
            with self.assertRaises(mod.HostKeyMismatchError) as cm:
                self.connect_with(mod, fake,
                                  {"known_hosts": "/home/tester/.ssh/known_hosts",
                                   "known_hosts_explicit": False,
                                   "pinned_fingerprint": None})
            msg = str(cm.exception)
            self.assertIn("not trusted yet", msg)
            self.assertNotIn("CHANGED", msg)


class PreflightSubprocessTests(unittest.TestCase):
    """End to end through the real CLIs (no paramiko, no connection)."""

    def run_script(self, argv, td, extra_env=None):
        environ = {k: v for k, v in os.environ.items()
                   if not k.startswith("SERVER_")}
        environ["HOME"] = td
        environ.update(extra_env or {})
        return subprocess.run([sys.executable, str(HERE / argv[0])] + argv[1:],
                              capture_output=True, text=True, timeout=30,
                              env=environ)

    def write_env(self, td, lines):
        path = os.path.join(td, "secrets.env")
        with open(path, "w", encoding="utf-8") as fh:
            fh.write(lines)
        return path

    def test_post_deploy_check_no_trust_anchor(self):
        with tempfile.TemporaryDirectory() as td:
            env_file = self.write_env(
                td, "SERVER_HOST=server.example\nSERVER_USER=root\n"
                    "SERVER_PASSWORD=from-file\n")
            proc = self.run_script(
                ["post_deploy_check.py", "--env-file", env_file,
                 "--admin-css", "a", "--admin-v2-css", "b",
                 "--admin-js", "c", "--app-css", "d"], td)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("ssh-keyscan -t ed25519", proc.stderr + proc.stdout)
            self.assertIn("SERVER_HOST_KEY_SHA256", proc.stderr + proc.stdout)
            self.assertNotIn("from-file", proc.stderr + proc.stdout)

    def test_preflight_pin_in_file_beats_residual_environment(self):
        other = "SHA256:" + base64.b64encode(b"\x03" * 32).decode().rstrip("=")
        with tempfile.TemporaryDirectory() as td:
            env_file = self.write_env(
                td, "SERVER_HOST=server.example\nSERVER_USER=root\n"
                    "SERVER_PASSWORD=from-file\n"
                    f"SERVER_HOST_KEY_SHA256={FAKE_FP}\n")
            for script in ["remote_deploy.py", "post_deploy_check.py"]:
                proc = self.run_script(
                    [script, "--preflight-host-key", "--env-file", env_file],
                    td, extra_env={"SERVER_HOST_KEY_SHA256": other,
                                   "SERVER_PASSWORD": "residual"})
                self.assertEqual(proc.returncode, 0,
                                 proc.stderr + proc.stdout)
                self.assertIn(FAKE_FP, proc.stdout)
                self.assertNotIn("from-file", proc.stderr + proc.stdout)

    def test_preflight_no_anchor_and_no_entry_fail_early(self):
        with tempfile.TemporaryDirectory() as td:
            env_file = self.write_env(
                td, "SERVER_HOST=server.example\nSERVER_USER=root\n"
                    "SERVER_PASSWORD=from-file\n")
            proc = self.run_script(
                ["remote_deploy.py", "--preflight-host-key",
                 "--env-file", env_file], td)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("ssh-keyscan -t ed25519", proc.stderr + proc.stdout)
            # known_hosts exists but holds only another host's entry.
            known = os.path.join(td, "known_hosts")
            key = base64.b64encode(b"\x00" * 32).decode()
            with open(known, "w", encoding="utf-8") as fh:
                fh.write(f"other.example ssh-ed25519 {key}\n")
            proc = self.run_script(
                ["remote_deploy.py", "--preflight-host-key",
                 "--env-file", env_file, "--known-hosts", known], td)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("no known_hosts entry", proc.stderr + proc.stdout)
            # With this host's entry the preflight passes.
            with open(known, "w", encoding="utf-8") as fh:
                fh.write(f"server.example ssh-ed25519 {key}\n")
            proc = self.run_script(
                ["remote_deploy.py", "--preflight-host-key",
                 "--env-file", env_file, "--known-hosts", known], td)
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)

    def test_preflight_blank_cli_pin_is_error(self):
        with tempfile.TemporaryDirectory() as td:
            env_file = self.write_env(
                td, "SERVER_HOST=server.example\nSERVER_USER=root\n"
                    "SERVER_PASSWORD=from-file\n"
                    f"SERVER_HOST_KEY_SHA256={FAKE_FP}\n")
            proc = self.run_script(
                ["remote_deploy.py", "--preflight-host-key",
                 "--env-file", env_file, "--host-key-sha256", "   "], td)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("blank", proc.stderr + proc.stdout)



if __name__ == "__main__":
    unittest.main()
