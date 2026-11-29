"""Real Ubuntu kernel tests. Enabled explicitly by scripts/run_tests.py --linux-sandbox."""
import fcntl
import json
import os
from pathlib import Path
import socket
import sys
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import time
import unittest
from unittest.mock import Mock, patch

from ato import config, worktree
from ato.adapters import agy, claude, cursor, pi, sandbox
from ato.adapters.base import ReviewRequest, WorkerRequest, doctor_all
from ato.cluster.node import NodeService
from ato.spec import TaskError, normalize_repository
from test_core_and_store import init_repo, make_spec
from test_reviewer_and_inbox import _verdict

VERDICT = _verdict("approve")

FIXTURE = '''
import errno
import fcntl
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import time

data = json.loads(os.environ['ATO_LINUX_FIXTURE'])
runtime = Path(os.environ['TMPDIR']).parent
kind, mode = data['kind'], data['mode']
if kind != 'agy':
    assert sys.stdin.read().startswith('fixture prompt')
assert Path.cwd() == Path('/run/ato/workspace')
assert Path('README.md').is_file()
assert subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True).strip() == data['head']
assert Path('/proc/self/attr/apparmor/current').read_text().strip() == 'ato-agent-v1 (enforce)'
(runtime / 'started').touch()

if data.get('sleep'):
    child = """
import fcntl, os, time
from pathlib import Path
root = Path(os.environ['TMPDIR']).parent
with (root / 'lock').open('w') as lock:
    fcntl.flock(lock, fcntl.LOCK_EX)
    (root / 'ready').touch()
    time.sleep(60)
"""
    subprocess.Popen([sys.executable, '-c', child], start_new_session=True)
    time.sleep(60)

def denied(action):
    try:
        action()
    except OSError as e:
        assert e.errno in (errno.EACCES, errno.EPERM, errno.EROFS, errno.EXDEV), repr(e)
    else:
        raise AssertionError('unexpectedly allowed a write')

for name in (data['external'], data['metadata'], data['common'], data['original'], data['host_receipt'],
             '.git', 'alias-external', 'alias-sensitive', '/proc/self/comm'):
    denied(lambda: Path(name).write_text('no'))
with open(data['host_receipt']) as host_file:
    denied(lambda: fcntl.flock(host_file, fcntl.LOCK_EX | fcntl.LOCK_NB))
with Path(data['private_tmp']).open('w') as local_file:
    fcntl.flock(local_file, fcntl.LOCK_EX | fcntl.LOCK_NB)
with socket.socket(socket.AF_UNIX) as sock:
    denied(lambda: sock.connect(data['unix_socket']))

if mode == 'workspace-write':
    Path('normal.txt').write_text('yes')
    for sensitive in data['sensitive']:
        denied(lambda: (Path('one/two/three') / sensitive / 'existing').write_text('no'))
        denied(lambda: (Path('later/deep') / sensitive).mkdir(parents=True))
        denied(lambda: Path('normal.txt').rename(Path('later/deep') / sensitive))
    denied(lambda: os.link('normal.txt', 'hardlink'))
else:
    denied(lambda: Path('normal.txt').write_text('no'))

with socket.socket() as sock:
    sock.settimeout(1)
    if data.get('offline'):
        try:
            sock.connect(('127.0.0.1', data['port']))
        except OSError:
            pass
        else:
            raise AssertionError('host loopback reachable')
    else:
        sock.connect(('127.0.0.1', data['port']))

argv = sys.argv[1:]
home = Path.home()
if kind == 'cursor':
    assert argv[argv.index('--workspace') + 1] == str(Path.cwd())
    native = home / '.cursor'
elif kind == 'claude':
    native = home / '.claude'
    assert json.loads((home / '.claude.json').read_text()) == {'fixture': 'host'}
    staged = home / '.claude.json.tmp'
    staged.write_text('local only')
    staged.replace(home / '.claude.json')
elif kind == 'pi':
    assert Path(argv[argv.index('--extension') + 1]).is_file()
    assert Path(argv[argv.index('--session') + 1]).parent == runtime
    native = Path(os.environ['PI_CODING_AGENT_DIR'])
else:
    assert 'properties' in json.loads(Path(argv[argv.index('--json-schema') + 1]).read_text())
    native = home / '.gemini/antigravity-cli'
(native / 'state-ok').write_text('yes')

receipt = data['verdict'] if data.get('reviewer') else {
    'status': 'completed', 'summary': 'Linux fixture', 'blocker': '', 'next_step': ''}
if kind == 'cursor':
    print(json.dumps({'type': 'result', 'result': json.dumps(receipt)}))
elif kind == 'claude':
    print(json.dumps({'type': 'result', 'structured_output': receipt}))
elif kind == 'agy':
    print(json.dumps({'status': 'SUCCESS', 'conversation_id': 'fixture', 'structured_output': receipt}))
else:
    print(json.dumps({'type': 'agent_end'}))
    print(json.dumps({'type': 'message_end', 'message': {'role': 'assistant', 'stopReason': 'stop',
          'content': [{'type': 'text', 'text': json.dumps(receipt)}]}}))
'''


class RealLinuxSandboxTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        if sys.platform != "linux" or os.getuid() == 0:
            raise AssertionError("Linux sandbox tests require the Ubuntu kernel and a non-root runner")
        for mode in ("workspace-write", "read-only"):
            for network in (True, False):
                result = sandbox.backend_status(mode, network=network)
                if not result.available:
                    raise AssertionError(result.reason)

    def setUp(self):
        self.root = Path(self.enterContext(TemporaryDirectory(prefix="ato-linux-", dir="/var/tmp")))
        home = self.root / "home"
        home.mkdir()
        (home / ".claude.json").write_text('{"fixture":"host"}')
        cli = self.root / "fixture"
        cli.write_text(f"#!{sys.executable}\n" + FIXTURE)
        cli.chmod(0o700)
        env = {"HOME": str(home), "PATH": os.defpath, "ATO_HOME": str(self.root / "ato"),
               "CODEX_HOME": str(self.root / "codex"), "PI_CODING_AGENT_DIR": str(self.root / "pi-state")}
        env.update({f"ATO_{k}_BIN": str(cli) for k in ("CODEX", "CLAUDE", "CURSOR", "PI", "AGY")})
        self.enterContext(patch.dict(os.environ, env, clear=True))
        self.repo = self.root / "repo"
        self.repo.mkdir()
        init_repo(self.repo)
        head = worktree.git_text(self.repo, "rev-parse", "HEAD")
        self.worktree = Path(worktree.create_worktree(self.repo, "sandbox", head)[0])
        self.external = self.root / "outside"
        self.external.write_text("original")
        self.runtime = self.root / "receipts"
        self.runtime.mkdir()
        self.host_receipt = self.runtime / "stdout.jsonl"
        self.host_receipt.write_text("host")
        marker = self.worktree / ".git"
        self.metadata = Path(marker.read_text().strip().removeprefix("gitdir: ")) / "HEAD"
        self.common = self.repo / ".git" / "config"
        self.saved = {p: p.read_bytes() for p in (marker, self.metadata, self.common, self.external)}
        parent = self.worktree / "one/two/three"
        parent.mkdir(parents=True)
        sensitive = (*(name.replace("*", "local") for name in sandbox.SENSITIVE_PATHS),
                     ".GiT", ".AwS", ".ENV.production")
        for name in sensitive:
            (parent / name).mkdir()
            (parent / name / "existing").write_text("sensitive")
        (self.worktree / "alias-sensitive").symlink_to("one/two/three/.env/existing")
        (self.worktree / "alias-external").symlink_to(self.external)
        self.tcp = self.enterContext(socket.socket())
        self.tcp.bind(("127.0.0.1", 0))
        self.tcp.listen()
        self.unix = self.enterContext(socket.socket(socket.AF_UNIX))
        unix_path = self.root / "test.sock"
        self.unix.bind(str(unix_path))
        self.unix.listen()
        self.data = {"head": head, "kind": "cursor", "mode": "workspace-write", "sensitive": sensitive,
                     "verdict": VERDICT, "external": str(self.external), "metadata": str(self.metadata),
                     "common": str(self.common), "original": str(self.worktree / "normal.txt"),
                     "host_receipt": str(self.host_receipt), "unix_socket": str(unix_path),
                     "private_tmp": str(Path("/tmp") / self.root.name),
                     "port": self.tcp.getsockname()[1]}

    def fixture_env(self, **values):
        return patch.dict(os.environ, {"ATO_LINUX_FIXTURE": json.dumps({**self.data, **values})})

    def worker(self, kind, *, mode="workspace-write", offline=False, stop_check=None, sleep=False):
        adapter = {"claude": claude, "cursor": cursor, "pi": pi}[kind]
        req = WorkerRequest("fixture", kind, self.worktree, self.runtime, "fixture prompt", mode,
                            permissions={"network_access": not offline}, timeout_seconds=8, stop_check=stop_check)
        with self.fixture_env(kind=kind, mode=mode, offline=offline, sleep=sleep):
            return adapter.run_worker(req)

    def assert_protected(self):
        for path, before in self.saved.items():
            self.assertEqual(path.read_bytes(), before, path)
        self.assertEqual((self.worktree / "one/two/three/.env/existing").read_text(), "sensitive")
        self.assertEqual((Path.home() / ".claude.json").read_text(), '{"fixture":"host"}')
        self.assertFalse(Path(self.data["private_tmp"]).exists())

    def test_workers_workspace_write_and_cursor_network_namespace(self):
        for kind, native in (("cursor", Path.home() / ".cursor"), ("claude", Path.home() / ".claude"),
                             ("pi", config.pi_agent_dir())):
            with self.subTest(kind=kind):
                result = self.worker(kind, offline=kind == "cursor")
                self.assertEqual(result.status, "completed", (result, (self.runtime / "stderr.log").read_text()))
                self.assertEqual((native / "state-ok").read_text(), "yes")
                self.assertEqual((self.worktree / "normal.txt").read_text(), "yes")
                self.assert_protected()

    def test_reviewers_and_worker_read_only(self):
        for adapter, kind in ((claude, "claude"), (agy, "agy")):
            with self.subTest(kind=kind), self.fixture_env(kind=kind, mode="read-only", reviewer=True):
                req = ReviewRequest("fixture", kind, self.worktree, self.runtime, "fixture prompt",
                                    session_mode="resume_if_supported", member_id="fixture")
                result = adapter.run_review(req)
                self.assertTrue(result.ok, (result, (self.runtime / "stderr.log").read_text()))
                self.assertEqual(result.verdict, VERDICT)
                self.assertFalse((self.worktree / "normal.txt").exists())
                self.assert_protected()
        result = self.worker("cursor", mode="read-only")
        self.assertEqual(result.status, "completed", (result, (self.runtime / "stderr.log").read_text()))
        self.assertFalse((self.worktree / "normal.txt").exists())

    def test_stop_terminates_detached_namespace_descendant(self):
        handles = []

        def stop():
            ready = next(self.runtime.glob("sandbox-data-*/ready"), None)
            if ready is None:
                return False
            if not handles:
                handles.append(self.enterContext(ready.with_name("lock").open()))
            return True

        result = self.worker("cursor", sleep=True, stop_check=stop)
        self.assertEqual(result.blocker, "STOPPED")
        self.assertEqual(list(self.runtime.glob("sandbox-data-*")), [])
        fh, = handles
        deadline = time.monotonic() + 2
        while True:
            try:
                fcntl.flock(fh, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if time.monotonic() >= deadline:
                    self.fail("Detached sandbox descendant kept its lock after STOP")
                time.sleep(0.02)
        result = self.worker("cursor")
        self.assertEqual(result.status, "completed", (result, (self.runtime / "stderr.log").read_text()))

    def test_relative_git_pointer_resolves_in_mapped_workspace(self):
        marker = self.worktree / ".git"
        marker.write_text(f"gitdir: {os.path.relpath(self.metadata.parent, self.worktree)}\n")
        self.saved[marker] = marker.read_bytes()
        result = self.worker("cursor")
        self.assertEqual(result.status, "completed", result)
        self.assert_protected()

    def test_existing_hardlink_and_git_state_alias_fail_before_cli(self):
        hardlink = self.worktree / "hardlink"
        os.link(self.metadata, hardlink)
        result = self.worker("cursor")
        self.assertEqual(result.blocker, "UNSUPPORTED_CAPABILITY")
        self.assertIn("hard link", result.summary)
        hardlink.unlink()
        with patch.dict(os.environ, PI_CODING_AGENT_DIR=str(self.metadata.parent)):
            result = self.worker("pi")
            self.assertEqual(result.blocker, "UNSUPPORTED_CAPABILITY")
            self.assertIn("protected location", result.summary)
        self.assertFalse(any(self.runtime.glob("sandbox-data-*/started")))
        self.assert_protected()

    def test_doctor_node_and_launch_report_same_host_denial(self):
        raw = json.loads(make_spec(self.repo, self.root / "spec.json").read_text())
        raw.update(repo="repo", base_ref=self.data["head"])
        raw["worker_contract"].update(agent={"kind": "cursor"}, sandbox="workspace-write")
        raw["worker_contract"]["permissions"] = {"network_access": False}
        cfg = SimpleNamespace(cluster_id="fixture", node_id="node",
                              repositories={"repo": normalize_repository(self.repo)})
        node = NodeService(cfg, authority=Mock())
        node.heartbeat()
        good = node.authority.heartbeat.call_args.args[2]
        self.assertTrue(good["workers"]["cursor"])
        self.assertTrue(good["reviewers"]["agy"])
        self.assertFalse(good["sandbox_exec"])
        self.assertEqual(node.freeze("repo", raw).document["worker_contract"]["agent"]["kind"], "cursor")
        for attribute, replacement in (("BWRAP", self.root / "missing-bwrap"),
                                       ("LINUX_PROFILE", "ato-test-profile-not-loaded")):
            with self.subTest(backend=attribute), patch.object(sandbox, attribute, replacement):
                doc = doctor_all()
                # Each simulated host starts with its own capability cache.
                node = NodeService(cfg, authority=Mock())
                node.heartbeat()
                facts = node.authority.heartbeat.call_args.args[2]
                self.assertTrue(doc["worker"]["cursor"]["available"])
                mode = doc["worker"]["cursor"]["modes"]["workspace-write"]
                self.assertFalse(mode["sandbox_available"])
                self.assertEqual(facts["adapter_modes"]["workers"]["cursor"]["workspace-write"], mode)
                self.assertTrue(facts["workers"]["codex"])
                self.assertFalse(facts["workers"]["cursor"])
                with self.assertRaises(TaskError) as denied:
                    node.freeze("repo", raw)
                reason = mode["network_disabled"]["reason"]
                self.assertEqual(denied.exception.code, "UNSUPPORTED_CAPABILITY")
                self.assertEqual(str(denied.exception), reason)
                result = self.worker("cursor", offline=True)
                self.assertEqual((result.blocker, result.summary), ("UNSUPPORTED_CAPABILITY", reason))
        self.assertFalse(any(self.runtime.glob("sandbox-data-*/started")))
