#!/usr/bin/env python3
"""Run the retired Python compatibility suite against this checkout's ato package."""

import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile


ROOT = Path(__file__).resolve().parents[1]
# Last commit before the Python suites moved out of the active test tree.
SUITE = "1c9bbff53424d5b44673ccdcebf1deaf364498b6"


def main() -> int:
    if sys.version_info < (3, 12):
        print("Python 3.12+ is required.", file=sys.stderr)
        return 2
    with tempfile.TemporaryDirectory(prefix="ato-python-compat-") as temp:
        root = Path(temp)
        archive = root / "suite.tar"
        with archive.open("wb") as output:
            result = subprocess.run(["git", "archive", SUITE], cwd=ROOT, stdout=output)
        if result.returncode:
            print(f"The historical compatibility suites require local Git object {SUITE}.", file=sys.stderr)
            return result.returncode
        clean = root / "checkout"
        with tarfile.open(archive) as tar:
            tar.extractall(clean, filter="data")
        shutil.rmtree(clean / "ato")
        shutil.copytree(ROOT / "ato", clean / "ato", ignore=shutil.ignore_patterns("__pycache__"))
        home = root / "home"
        home.mkdir(mode=0o700)
        env = os.environ.copy()
        for name in ("PYTHONPATH", "ATO_REPO_ROOT", "ATO_REPO_ALIAS", "ATO_REPO_KEY", "ATO_QUEUE_BIN", "CTASK_QUEUE_BIN"):
            env.pop(name, None)
        env["HOME"] = str(home)
        env["PYTHONNOUSERSITE"] = "1"
        return subprocess.run(
            [sys.executable, str(clean / "scripts" / "run_tests.py"), *sys.argv[1:]],
            cwd=clean, env=env,
        ).returncode


if __name__ == "__main__":
    raise SystemExit(main())
