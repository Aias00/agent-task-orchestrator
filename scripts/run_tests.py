#!/usr/bin/env python3
"""Run fast isolated ATO v2 offline test suite."""
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]


def test_ids(suite):
    for case in suite:
        if isinstance(case, unittest.TestSuite):
            yield from test_ids(case)
        else:
            yield case.id()


def main() -> int:
    if sys.version_info < (3, 12):
        print("Python 3.12+ is required.", file=sys.stderr)
        return 2
    os.chdir(ROOT)
    sys.path.insert(0, str(ROOT))
    optional = {"--server": "server", "--linux-sandbox": "linux", "--wheel": "distribution"}
    listing = sys.argv[1:] == ["--list"]
    if not listing and any(arg not in optional for arg in sys.argv[1:]):
        print("Usage: python3.12 scripts/run_tests.py [--server] [--linux-sandbox] [--wheel] | --list", file=sys.stderr)
        return 2
    with tempfile.TemporaryDirectory(prefix="ato-v2-test-") as folder:
        os.environ["ATO_HOME"] = str(Path(folder) / "ato")
        os.environ["CODEX_HOME"] = str(Path(folder) / "codex")
        for key in ("CODEX_THREAD_ID", "ATO_SUBMISSION_KIND", "ANTIGRAVITY_CONVERSATION_ID", "ATO_ACTOR_FILE"):
            os.environ.pop(key, None)
        if listing:
            os.environ.pop("ATO_TEST_ACPX_RUNTIME", None)
        loader = unittest.TestLoader()
        suite = loader.discover(str(ROOT / "tests"), pattern="test_*.py")
        if listing:
            if loader.errors:
                print("\n".join(loader.errors), file=sys.stderr)
                return 1
            print(json.dumps(sorted(test_ids(suite))))
            return 0
        print(f"Core/service/journal discovery: {suite.countTestCases()} tests", flush=True)
        for option, directory in optional.items():
            if option not in sys.argv[1:]:
                continue
            # Explicit opt-ins must fail on missing dependencies or missing tests.
            suite_path = ROOT / "tests" / directory
            extra = unittest.TestLoader().discover(str(suite_path), pattern="test_*.py")
            print(f"Optional {suite_path.relative_to(ROOT)} discovery: {extra.countTestCases()} tests", flush=True)
            if not extra.countTestCases():
                return 1
            suite.addTests(extra)
        result = unittest.TextTestRunner(verbosity=2).run(suite)
    return 0 if result.wasSuccessful() and not result.skipped else 1


if __name__ == "__main__":
    raise SystemExit(main())
