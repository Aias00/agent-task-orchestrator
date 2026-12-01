from contextlib import redirect_stdout
from io import StringIO
import json
import os
from pathlib import Path
import re
import shlex
import signal
import socket
import stat
import sys
from tempfile import gettempdir, TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from ato import cli
from ato.server import entrypoints
from ato.server.listener import unix_path, unix_socket
from ato.spec import TaskError


class UnixListenerTests(unittest.TestCase):
    def setUp(self):
        # macOS's default per-user temp paths can exceed the sockaddr_un limit.
        assigned = os.environ.get("ATO_TEST_SOCKET_DIR")
        base = Path(assigned or gettempdir()).resolve()
        if assigned is None and len(os.fsencode(base / "ato-uds-0123456789" / "alias" / "http.sock")) > 103:
            base = Path("/tmp").resolve()
        root = Path(self.enterContext(TemporaryDirectory(prefix="ato-uds-", dir=base)))
        root.chmod(0o700)
        self.path = root / "http.sock"
        self.lock = root / "http.sock.lock"
        self.enterContext(patch.dict(os.environ, {"ATO_HOME": str(root / "ato"),
                                                "CODEX_HOME": str(root / "codex")}))

    def assert_blocked(self, code):
        with self.assertRaises(TaskError) as caught, unix_socket(str(self.path)):
            self.fail("Acquired an occupied or unsafe socket path")
        self.assertEqual(caught.exception.code, code)

    def test_all_serve_commands_accept_uds_and_reject_explicit_tcp_options(self):
        parser = cli.build_parser()
        for command in (["serve"], ["cluster", "serve"], ["node", "serve"]):
            tls = len(command) > 1
            argv = [*command, "--config", str(self.path.parent / "synthetic.json"), "--uds", str(self.path)]
            args = parser.parse_args(argv)
            self.assertEqual(entrypoints.listener_options(args, tls=tls), {"uds": str(self.path)})
            options = [("--host", "127.0.0.1"), ("--port", "8765"),
                       ("--tls-cert", ""), ("--tls-key", "synthetic.key")]
            for option, value in options:
                with self.subTest(command=command, option=option), redirect_stdout(StringIO()) as output:
                    self.assertEqual(cli.main([*argv, option, value]), 2)
                    self.assertEqual(json.loads(output.getvalue())["error"]["code"], "USAGE")

    def test_path_requires_normalized_absolute_filesystem_address(self):
        for path in ("", "http.sock", "/", "/a//b", "/a/./b", "/a/../b", "/a/b/", "/a/\x00b",
                     "/" + "é" * 52):
            with self.subTest(path=path), self.assertRaises(TaskError) as caught:
                unix_path(path)
            self.assertEqual(caught.exception.code, "USAGE")

    def test_modes_cleanup_and_concurrent_ownership_per_path(self):
        other = self.path.with_name("other.sock")
        with unix_socket(str(self.path)) as server, unix_socket(str(other)):
            server.listen()
            self.assertTrue(stat.S_ISSOCK(self.path.lstat().st_mode))
            self.assertEqual(stat.S_IMODE(self.path.lstat().st_mode), 0o660)
            self.assertEqual(stat.S_IMODE(self.lock.lstat().st_mode), 0o600)
            with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as client:
                client.connect(str(self.path))
            self.assert_blocked("BUSY")
        self.assertFalse(self.path.exists())
        self.assertFalse(other.exists())
        self.assertTrue(self.lock.is_file())

    def test_reclaims_only_recorded_stale_socket(self):
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as foreign:
            foreign.bind(str(self.path))
        self.assert_blocked("BUSY")
        self.path.unlink()

        with patch("ato.server.listener._remove_owned"), unix_socket(str(self.path)):
            pass  # Model a process exit that left the path and its ownership record behind.
        self.assertTrue(self.path.exists())
        with unix_socket(str(self.path)) as server:
            server.listen()
        self.assertFalse(self.path.exists())

    def test_foreign_and_recorded_live_sockets_are_preserved(self):
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as foreign:
            foreign.bind(str(self.path))
            self.assert_blocked("BUSY")  # Also protect the interval between bind and listen.
            foreign.listen()
            self.assert_blocked("BUSY")
        self.path.unlink()

        with patch("ato.server.listener._remove_owned"), unix_socket(str(self.path)) as server:
            server.listen()
            retained = self.enterContext(server.dup())
            retained.settimeout(1)
        self.assert_blocked("BUSY")
        accepted, _ = retained.accept()
        accepted.close()
        retained.close()
        self.path.unlink()

    def test_unsafe_directories_entries_and_lock_are_preserved(self):
        real = self.path.parent / "real"
        real.mkdir(mode=0o700)
        alias = self.path.parent / "alias"
        alias.symlink_to(real, target_is_directory=True)
        with self.assertRaises(TaskError) as caught, unix_socket(str(alias / self.path.name)):
            self.fail("Followed a directory symlink")
        self.assertEqual(caught.exception.code, "INVALID_SERVER_CONFIG")
        self.path.parent.chmod(0o755)
        self.assert_blocked("INVALID_SERVER_CONFIG")
        self.path.parent.chmod(0o770)
        self.assert_blocked("INVALID_SERVER_CONFIG")
        self.path.parent.chmod(0o700)

        target = real / "keep"
        target.write_text("unchanged")
        self.path.symlink_to(target)
        self.assert_blocked("INVALID_SERVER_CONFIG")
        self.path.unlink()
        self.path.write_text("keep")
        self.assert_blocked("INVALID_SERVER_CONFIG")
        self.assertEqual(self.path.read_text(), "keep")
        self.path.unlink()

        self.lock.unlink()
        self.lock.symlink_to(target)
        self.assert_blocked("INVALID_SERVER_CONFIG")
        self.lock.unlink()
        self.lock.hardlink_to(target)
        self.assert_blocked("INVALID_SERVER_CONFIG")
        self.assertEqual(target.read_text(), "unchanged")

    def test_cleanup_preserves_replaced_entry(self):
        with unix_socket(str(self.path)):
            self.path.unlink()
            self.path.write_text("replacement")
        self.assertEqual(self.path.read_text(), "replacement")

    def test_uvicorn_receives_open_socket_and_failure_cleans_up(self):
        app = object()
        api = SimpleNamespace(run=Mock(), Config=Mock(), Server=Mock())
        server = api.Server.return_value

        def fail(*, sockets):
            self.assertEqual(len(sockets), 1)
            self.assertEqual(sockets[0].family, socket.AF_UNIX)
            self.assertEqual(sockets[0].getsockname(), str(self.path))
            raise RuntimeError("synthetic startup failure")

        server.run.side_effect = fail
        with patch.dict(sys.modules, {"uvicorn": api}), self.assertRaisesRegex(RuntimeError, "synthetic startup"):
            entrypoints.listener(app, SimpleNamespace(uds=str(self.path)))
        api.run.assert_not_called()
        api.Config.assert_called_once_with(app, workers=1, proxy_headers=False, access_log=False,
                                           log_level="critical", limit_concurrency=64, timeout_keep_alive=5)
        self.assertFalse(self.path.exists())

    def test_uvicorn_signal_replay_happens_after_cleanup(self):
        def after_cleanup(signum, _frame):
            self.assertEqual(signum, signal.SIGTERM)
            self.assertFalse(self.path.exists())
            seen.append(signum)

        seen = []
        previous = signal.signal(signal.SIGTERM, after_cleanup)
        self.addCleanup(signal.signal, signal.SIGTERM, previous)
        server = SimpleNamespace(started=True, should_exit=False, run=lambda **_: signal.raise_signal(signal.SIGTERM))
        api = SimpleNamespace(Config=Mock(), Server=Mock(return_value=server))
        with patch.dict(sys.modules, {"uvicorn": api}):
            entrypoints.listener(object(), SimpleNamespace(uds=str(self.path)))
        self.assertEqual(seen, [signal.SIGTERM])
        self.assertTrue(server.should_exit)


class ColocatedApacheExampleTests(unittest.TestCase):
    def test_route_boundaries_and_loopback_host_policy(self):
        path = Path(__file__).resolve().parents[1] / "examples/cluster/colocated-httpd.conf"
        directives = [shlex.split(line, comments=True) for line in path.read_text().splitlines()]
        self.assertEqual([parts for parts in directives if parts[:1] == ["Listen"]], [["Listen", "127.0.0.1:8765"]])
        self.assertIn(["Require", "expr", "%{HTTP_HOST} == '127.0.0.1:8765'"], directives)
        self.assertIn(["ProxyPreserveHost", "On"], directives)
        self.assertIn(["ProxyRequests", "Off"], directives)
        rules = [parts for parts in directives if parts and parts[0] in {"ProxyPass", "ProxyPassMatch"}]
        node, cluster, standalone = rules
        self.assertEqual(node[0], "ProxyPassMatch")
        self.assertEqual(cluster[0], "ProxyPassMatch")
        self.assertIn("/node/http.sock|", node[2])
        self.assertIn("/cluster/http.sock|", cluster[2])
        self.assertEqual(standalone[:2], ["ProxyPass", "/"])
        self.assertIn("/standalone/http.sock|", standalone[2])
        for supplied, expected in (("/cluster", ""), ("/cluster/", ""), ("/cluster/health", "health"),
                                   ("/cluster/mcp", "mcp"), ("/cluster/api/v1/tasks", "api/v1/tasks")):
            match = re.fullmatch(cluster[1], supplied)
            self.assertIsNotNone(match)
            self.assertEqual(match.group(1) or "", expected)
        self.assertIsNone(re.fullmatch(cluster[1], "/clustered/health"))
        self.assertIsNotNone(re.fullmatch(node[1], "/node/v2/rpc"))
        for path in ("/node/v1/rpc", "/node/v2/rpc/", "/node/v2/rpcs", "/cluster/node/v2/rpc"):
            self.assertIsNone(re.fullmatch(node[1], path))
