#!/usr/bin/env python3
"""Opt-in synthetic PostgreSQL/SDK suite. Creates ONLY a private temporary database.

Run only after explicit test authorization. This launcher never accepts a DSN,
uses no containers/external services, and refuses inherited PostgreSQL settings.
"""
import os
from pathlib import Path
import shutil
import subprocess
import sys
import unittest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "internal/testfixture/postgres"))
from check_ipc import fixture_directory, private_postgres


def with_private_database(run_tests, *, tmpdir=None):
    """Call a test runner while a fresh synthetic PostgreSQL database is available."""
    commands = {name: shutil.which(name) for name in ("initdb", "postgres", "pg_isready", "createdb")}
    if not all(commands.values()):
        print("Install local PostgreSQL tools before explicitly authorizing this suite; no automatic installation.")
        return 2
    import psycopg
    from psycopg.conninfo import make_conninfo
    import mcp
    import httpx2
    import starlette
    # Respect TMPDIR so the disposable database can live on a volume with space.
    with fixture_directory("ato-pg-", directory=tmpdir) as root:
        root.chmod(0o700)
        (root / "isolated-cluster-test").write_text("ephemeral synthetic database only\n")
        data = root / "data"
        env = {"PATH": os.environ.get("PATH", os.defpath), "HOME": str(root), "LC_ALL": "C",
               "ATO_HOME": str(root / "ato"), "CODEX_HOME": str(root / "codex")}
        # The private directory namespaces the fixed socket filename.
        port = 55432

        def run(argv):
            return subprocess.run(argv, env=env, check=True, capture_output=True, timeout=60)
        with private_postgres(data, Path(commands["initdb"]).parent, env, "ato_test", port,
                              extra=("-c", "max_connections=30")):
            run([commands["createdb"], "-h", str(root), "-p", str(port), "-U", "ato_test", "ato_synthetic"])
            dsn = make_conninfo(host=str(root), port=port, user="ato_test", dbname="ato_synthetic")
            caller_env = os.environ.copy()
            os.environ.clear()
            os.environ.update(env, ATO_ISOLATED_TEST_DSN=dsn, ATO_ISOLATED_TEST_ROOT=str(root))
            try:
                return run_tests()
            finally:
                os.environ.clear()
                os.environ.update(caller_env)


def main():
    if sys.version_info < (3, 12) or len(sys.argv) != 1:
        print("Usage: python3.12 scripts/run_cluster_tests.py (requires PostgreSQL server tools and .[cluster])")
        return 2

    def run():
        sys.path[:0] = [str(ROOT), str(ROOT / "tests"), str(ROOT / "tests" / "cluster")]
        suite = unittest.TestLoader().discover(str(ROOT / "tests" / "cluster"), pattern="test_*.py")
        result = unittest.TextTestRunner(verbosity=2).run(suite)
        return 0 if result.wasSuccessful() and result.testsRun and not result.skipped else 1

    return with_private_database(run)


if __name__ == "__main__":
    raise SystemExit(main())
