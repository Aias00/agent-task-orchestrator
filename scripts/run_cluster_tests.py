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
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]


def with_private_database(run_tests, *, tmpdir=None):
    """Call a test runner while a fresh synthetic PostgreSQL database is available."""
    commands = {name: shutil.which(name) for name in ("initdb", "pg_ctl", "createdb")}
    if not all(commands.values()):
        print("Install local PostgreSQL tools before explicitly authorizing this suite; no automatic installation.")
        return 2
    if sys.platform == "darwin":
        subprocess.run([sys.executable, "-I", "-S", str(ROOT / "internal/testfixture/postgres/check_ipc.py")], check=True)
    import psycopg
    from psycopg.conninfo import make_conninfo
    import mcp
    import httpx2
    import starlette
    # Respect TMPDIR so the disposable database can live on a volume with space.
    with tempfile.TemporaryDirectory(prefix="ato-pg-", dir=tmpdir) as folder:
        root = Path(folder).resolve()
        root.chmod(0o700)
        (root / "isolated-cluster-test").write_text("ephemeral synthetic database only\n")
        data = root / "data"
        env = {"PATH": os.environ.get("PATH", os.defpath), "HOME": str(root), "LC_ALL": "C",
               "ATO_HOME": str(root / "ato"), "CODEX_HOME": str(root / "codex")}
        # The private directory namespaces the fixed socket filename.
        port = 55432

        def run(argv):
            return subprocess.run(argv, env=env, check=True, timeout=60)
        run([commands["initdb"], "-D", str(data), "-A", "trust", "-U", "ato_test", "--no-locale", "--encoding=UTF8"])
        try:
            run([commands["pg_ctl"], "-D", str(data), "-l", str(root / "postgres.log"), "-w", "-o",
                 f"-h '' -k {root} -p {port} -c max_connections=30", "start"])
            run([commands["createdb"], "-h", str(root), "-p", str(port), "-U", "ato_test", "ato_synthetic"])
            dsn = make_conninfo(host=str(root), port=port, user="ato_test", dbname="ato_synthetic")
            os.environ.clear()
            os.environ.update(env, ATO_ISOLATED_TEST_DSN=dsn, ATO_ISOLATED_TEST_ROOT=str(root))
            return run_tests()
        finally:
            if (data / "postmaster.pid").is_file():
                run([commands["pg_ctl"], "-D", str(data), "-w", "-m", "immediate", "stop"])


def main():
    if sys.version_info < (3, 12) or len(sys.argv) != 1:
        print("Usage: python3.12 scripts/run_cluster_tests.py (requires PostgreSQL initdb/pg_ctl and .[cluster])")
        return 2

    def run():
        sys.path[:0] = [str(ROOT), str(ROOT / "tests"), str(ROOT / "tests" / "cluster")]
        suite = unittest.TestLoader().discover(str(ROOT / "tests" / "cluster"), pattern="test_*.py")
        result = unittest.TextTestRunner(verbosity=2).run(suite)
        return 0 if result.wasSuccessful() and result.testsRun and not result.skipped else 1

    return with_private_database(run)


if __name__ == "__main__":
    raise SystemExit(main())
