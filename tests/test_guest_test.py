"""Offline CLI coverage for worker-invoked macOS guest tests."""
from __future__ import annotations

import base64
import json
import os
from pathlib import Path
import shlex
import subprocess
import sys
from tempfile import TemporaryDirectory
import unicodedata
import unittest
from unittest.mock import patch

from ato import config
from ato.adapters.base import WorkerResult
from ato.store import Store
from test_core_and_store import init_repo, make_spec
from test_execution_and_cli import run_cli


ROOT = Path(__file__).resolve().parents[1]
CLI = """
import os
import sys
from ato import cli, guest_test

if os.environ.get('ATO_TEST_SSH_FIXTURE'):
    ssh_argv = guest_test._ssh_argv
    guest_test._ssh_argv = lambda guest: [sys.executable, os.environ['ATO_TEST_SSH_SCRIPT'], *ssh_argv(guest)[1:]]
if os.environ.get('ATO_TEST_SOURCE_FAIL'):
    real_archive_entry = guest_test._archive_entry
    def fail_after_entry(*args):
        real_archive_entry(*args)
        raise OSError('synthetic archive read failure')
    guest_test._archive_entry = fail_after_entry
raise SystemExit(cli.main())
"""


class GuestTestCLI(unittest.TestCase):
    def setUp(self):
        folder = self.enterContext(TemporaryDirectory(prefix="ato-guest-test-"))
        self.base = Path(folder).resolve()
        self.ato_home = self.base / "ato home"
        self.fixture = self.base / "ssh"
        self.fixture.mkdir()
        (self.fixture / "guest").mkdir()
        self.env = {"PATH": os.defpath, "PYTHONPATH": str(ROOT), "HOME": str(self.base), "TMPDIR": str(self.base),
                    "ATO_HOME": str(self.ato_home), "CODEX_HOME": str(self.base / "codex"),
                    "ATO_TEST_SSH_FIXTURE": str(self.fixture),
                    "ATO_TEST_SSH_SCRIPT": str(ROOT / "tests" / "fixtures" / "guest_test_ssh.py")}
        self._write_executable(self.fixture / "uname", '#!/bin/sh\nprintf "%s\\n" "${ATO_TEST_OS:-Darwin}"\n')
        self._write_executable(self.fixture / "sysctl", '#!/bin/sh\nprintf "%s\\n" "${ATO_TEST_MODEL:-VirtualMac2,1}"\n')

    def _write_executable(self, file, content):
        file.write_text(content)
        file.chmod(0o700)

    def _configure(self):
        keys = self.ato_home / "guest"
        keys.mkdir(parents=True)
        (keys / "identity").write_text("synthetic private key")
        (keys / "identity").chmod(0o600)
        self.pin = keys / "known_hosts"
        key = base64.b64encode(b"\0\0\0\x0bssh-ed25519\0\0\0\x20" + bytes(range(32))).decode()
        self.pin.write_text(f"[127.0.0.1]:60222 ssh-ed25519 {key}\n")
        with patch.dict(os.environ, self.env, clear=True):
            config.save_settings({"macos_test_guest": {"port": 60222, "user": "ato-test",
                "identity_file": "guest/identity", "known_hosts_file": "guest/known_hosts"}})

    def _git(self, repo, *args):
        return subprocess.check_output(["git", "-C", str(repo), *args], env=self.env, stderr=subprocess.PIPE)

    def _repo(self):
        repo = self.base / "repo"
        repo.mkdir()
        self._git(repo, "init", "-q")
        self._git(repo, "config", "user.email", "test@example.invalid")
        self._git(repo, "config", "user.name", "Guest Test")
        (repo / "tracked").write_text("base")
        self._git(repo, "add", ".")
        self._git(repo, "commit", "-qm", "initial")
        return repo

    def _run(self, cwd, *args, env=None):
        return subprocess.run([sys.executable, "-c", CLI, *args], cwd=cwd, env={**self.env, **(env or {})},
                              capture_output=True, text=True, timeout=20)

    def _ssh_calls(self):
        journal = self.fixture / "ssh.jsonl"
        return [json.loads(line) for line in journal.read_text().splitlines()] if journal.exists() else []

    def test_no_guest_and_invalid_pin_fail_without_transport_or_fallback(self):
        marker = self.base / "unexpected-local-command"
        args = ["guest-test", "--", "/usr/bin/touch", str(marker)]
        result = self._run(self.base, *args)
        self.assertEqual(result.returncode, 2)
        self.assertIn("no macOS test guest configured", result.stderr)
        self.assertIn("macos_test_guest", result.stderr)
        self._configure()
        self.pin.write_text(self.pin.read_text().replace("[127.0.0.1]:60222", "*"))
        result = self._run(self.base, *args)
        self.assertEqual(result.returncode, 2)
        self.assertIn("must pin one ssh-ed25519 key", result.stderr)
        self.assertEqual(self._ssh_calls(), [])
        self.assertFalse(marker.exists())
        self.assertFalse((self.ato_home / "v2" / "ato.db").exists())

    def test_snapshots_current_linked_worktree_and_executes_literal_argv(self):
        self._configure()
        repo = self._repo()
        for name in ("gone", "parent/plain", "nested/old-tracked"):
            path = repo / name
            path.parent.mkdir(exist_ok=True)
            path.write_text(name)
        (repo / ".gitignore").write_text(".env\n.cache/\n")
        self._git(repo, "add", ".")
        self._git(repo, "commit", "-qm", "source fixtures")
        cwd = self.base / "linked worktree"
        self._git(repo, "worktree", "add", "--detach", str(cwd))
        (cwd / "tracked").write_text("staged")
        self._git(cwd, "add", "tracked")
        (cwd / "tracked").write_text("working-tree bytes")
        (cwd / "gone").unlink()
        new_file = "-new\nfile é"
        self._write_executable(cwd / new_file, "untracked executable")
        (cwd / ".env").write_text("ignored secret")
        (cwd / ".cache").mkdir()
        (cwd / ".cache" / "item").touch()
        (self.base / ".gitconfig").write_text("[core]\n    excludesFile = ~/.global-ignore\n")
        (self.base / ".global-ignore").write_text("global-ignored\n")
        (cwd / "global-ignored").touch()

        outside = self.base / "outside"
        outside.mkdir()
        (outside / "plain").write_text("outside the worktree")
        (cwd / "parent" / "plain").unlink()
        (cwd / "parent").rmdir()
        (cwd / "parent").symlink_to(outside, target_is_directory=True)
        (cwd / "absolute").symlink_to(outside / "plain")
        (cwd / "upward").symlink_to("../outside/plain")
        (cwd / "internal").symlink_to("tracked")
        os.link(outside / "plain", cwd / "hard-linked")
        self._git(cwd / "nested", "init", "-q")
        stale_bare = cwd / "bare"
        self._git(cwd, "init", "--bare", "-q", str(stale_bare))
        commit = self._git(cwd, "rev-parse", "HEAD").decode().strip()
        self._git(cwd, "update-index", "--add", "--cacheinfo", f"160000,{commit},submodule")
        (cwd / "submodule").mkdir()
        (cwd / "submodule" / "leftover").write_text("old submodule contents")

        accidental = self.base / "expanded-argument"
        literal = ["", "--", "-n", " leading and trailing ", "a'b\"c\\d", "x\ny", "$HOME",
                   f"$(touch {shlex.quote(str(accidental))})", "; exit 5", "日本語"]
        command = """
import json, os, pathlib, sys
root = pathlib.Path.cwd()
record = {str(path): [path.read_text(), os.access(path, os.X_OK)]
          for path in pathlib.Path('.').rglob('*') if path.is_file()}
print(json.dumps([str(root), sys.argv[1:], record, os.readlink('internal')]))
print('guest stderr', file=sys.stderr)
pathlib.Path('guest-only').touch()
"""
        result = self._run(cwd, "guest-test", "--", sys.executable, "-c", command, *literal)
        self.assertEqual(result.returncode, 0, result.stderr)
        guest_cwd, argv, files, symlink = json.loads(result.stdout)
        files = {unicodedata.normalize("NFC", path): value for path, value in files.items()}
        self.assertEqual(Path(guest_cwd).parent.parent, self.fixture / "guest")
        self.assertEqual(Path(guest_cwd).name, "source")
        self.assertEqual(argv, literal)
        self.assertEqual(files, {"tracked": ["working-tree bytes", False], "internal": ["working-tree bytes", False],
                                 new_file: ["untracked executable", True], ".gitignore": [".env\n.cache/\n", False]})
        self.assertEqual(symlink, "tracked")
        self.assertEqual(result.stderr, "guest stderr\n")
        self.assertFalse(accidental.exists())
        self.assertFalse((cwd / "guest-only").exists())
        self.assertEqual(list((self.fixture / "guest").iterdir()), [])
        calls = self._ssh_calls()
        self.assertEqual([call["phase"] for call in calls], ["probe", "run"])
        for call in calls:
            ssh_args = call["argv"]
            self.assertEqual(ssh_args[:4], ["-F", os.devnull, "-T", "-4"])
            self.assertEqual(ssh_args[-2], "127.0.0.1")
            self.assertIn("StrictHostKeyChecking=yes", ssh_args)
            self.assertIn("GlobalKnownHostsFile=none", ssh_args)
            self.assertIn(f'UserKnownHostsFile="{self.pin}"', ssh_args)
            self.assertIn("IdentityAgent=none", ssh_args)
            self.assertIn("ForwardAgent=no", ssh_args)
            self.assertNotIn(command, ssh_args[-1])

    def test_exits_cleanly_after_command_error_and_does_not_replay_transport_error(self):
        self._configure()
        repo = self._repo()
        result = self._run(repo, "guest-test", "--", "/bin/sh", "-c", "echo failed >&2; exit 37")
        self.assertEqual((result.returncode, result.stderr), (37, "failed\n"))
        self.assertEqual(list((self.fixture / "guest").iterdir()), [])

        command = ["guest-test", "--", "/usr/bin/touch", str(self.base / "ran")]
        result = self._run(repo, *command, env={"ATO_TEST_SSH_FAIL": "run"})
        self.assertEqual(result.returncode, 255)
        self.assertIn("Verify guest state before retrying", result.stderr)
        self.assertEqual([call["phase"] for call in self._ssh_calls()], ["probe", "run", "probe", "run"])
        self.assertFalse((self.base / "ran").exists())

    def test_requires_git_root_and_both_guest_identity_checks(self):
        self._configure()
        repo = self._repo()
        sub = repo / "sub"
        sub.mkdir()
        command = ["guest-test", "--", "/usr/bin/touch", str(self.base / "ran")]
        self.assertIn("root of a Git working tree", self._run(sub, *command).stderr)
        self.assertEqual(self._ssh_calls(), [])
        for env in ({"ATO_TEST_OS": "Linux"}, {"ATO_TEST_MODEL": "Mac14,2"}):
            result = self._run(repo, *command, env=env)
            self.assertEqual(result.returncode, 2)
            self.assertIn("expected Darwin with a VirtualMac hw.model", result.stderr)
        self.assertEqual([call["phase"] for call in self._ssh_calls()], ["probe", "probe"])
        self.assertFalse((self.base / "ran").exists())

    def test_incomplete_source_does_not_start_the_command(self):
        self._configure()
        repo = self._repo()
        marker = self.base / "ran"
        result = self._run(repo, "guest-test", "--", "/usr/bin/touch", str(marker),
                           env={"ATO_TEST_SOURCE_FAIL": "1"})
        self.assertEqual(result.returncode, 2)
        self.assertIn("synthetic archive read failure", result.stderr)
        self.assertEqual([call["phase"] for call in self._ssh_calls()], ["probe", "run"])
        self.assertFalse(marker.exists())
        self.assertEqual(list((self.fixture / "guest").iterdir()), [])

    def test_normal_task_entry_advertises_configured_guest_in_workspace_write(self):
        requests = []

        def worker(req):
            requests.append(req)
            return WorkerResult("blocked", "Synthetic worker", blocker="WORKER_BLOCKED")

        with patch.dict(os.environ, self.env, clear=True):
            repo = init_repo(self.base / "repo")
            spec = make_spec(repo, self.base / "spec.json")
            store = Store()
            args = ["run", "--repo", str(repo), "--spec", str(spec), "--foreground"]
            code, output = run_cli(args, store=store, worker_runner=worker)
            self.assertEqual(code, 0, output)
            self._configure()
            code, output = run_cli(args, store=store, worker_runner=worker)
            self.assertEqual(code, 0, output)
            restricted = json.loads(spec.read_text())
            restricted["worker_contract"]["permissions"] = {"network_access": False}
            spec.write_text(json.dumps(restricted))
            code, output = run_cli(args, store=store, worker_runner=worker)
            self.assertEqual(code, 0, output)
        self.assertEqual([request.sandbox for request in requests], ["workspace-write"] * 3)
        self.assertEqual(requests[0].permissions, requests[1].permissions)
        self.assertNotIn("ato guest-test", requests[0].prompt)
        self.assertIn("ato guest-test -- COMMAND", requests[1].prompt)
        self.assertNotIn("ato guest-test", requests[2].prompt)
        self.assertEqual(self._ssh_calls(), [])
