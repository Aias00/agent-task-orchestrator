#!/usr/bin/env python3
"""Execute exact operation-matrix selectors against disposable fixtures."""

import argparse
from collections import defaultdict
import json
import os
from pathlib import Path
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[1]
MATRIX = ROOT / "docs/go/operation-matrix.json"
SUITES = {"go", "go_pg", "python", "python_server", "python_socket", "python_pg"}


def selector(case):
    suite, separator, target = case.partition(":")
    if not separator or suite not in SUITES or not target:
        raise ValueError(f"Invalid case selector {case!r}")
    if suite in {"go", "go_pg"}:
        package, separator, test = target.partition("#")
        if (not separator or not re.fullmatch(r"\./(?:internal|cmd)/[a-z0-9_/]+", package)
                or not re.fullmatch(r"Test\w+(?:/[\w.-]+)*", test)):
            raise ValueError(f"Invalid Go case selector {case!r}")
        return suite, package, test
    if not re.fullmatch(r"test_\w+\.\w+\.test_\w+", target):
        raise ValueError(f"Invalid Python case selector {case!r}")
    return suite, None, target


def load_matrix():
    document = json.loads(MATRIX.read_text())
    rows = {row["operation"]: row for row in document["operations"]}
    if len(rows) != len(document["operations"]) or len(rows) != 129:
        raise ValueError("Expected 129 unique operation rows")
    for name, row in rows.items():
        validation = row["validation"]
        cases = validation["cases"]
        for case in cases:
            selector(case)
        if not cases and not validation.get("pending"):
            raise ValueError(f"{name} has neither cases nor a documented gap")
        for field in ("results", "differences"):
            if not set(validation.get(field, ())) <= cases.keys():
                raise ValueError(f"{name} has {field} without a matching case")
    return document, rows


def write_matrix(document):
    output = tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", dir=MATRIX.parent,
                                         prefix=".operation-matrix-", delete=False)
    path = Path(output.name)
    try:
        with output:
            json.dump(document, output, indent=2, ensure_ascii=False)
            output.write("\n")
        path.chmod(MATRIX.stat().st_mode & 0o777)
        path.replace(MATRIX)
    finally:
        path.unlink(missing_ok=True)


def isolated_environment(root, pg_bin):
    # Keep only toolchain settings. In particular, no inherited PG*, provider,
    # ATO or session credentials can reach a test. Go's module cache is supplied
    # by the caller. Its configured artifacts are the only dependency source.
    allowed = (
        "PATH", "DEVELOPER_DIR", "SDKROOT", "CC", "CXX", "CGO_ENABLED",
        "GOCACHE", "GOMODCACHE", "GOTMPDIR", "ATO_TEST_SOCKET_DIR",
    )
    env = {key: os.environ[key] for key in allowed if key in os.environ}
    env["PATH"] = env.get("PATH", os.defpath)
    if pg_bin:
        env["PATH"] = f"{pg_bin}{os.pathsep}{env['PATH']}"
    for key, name in (("HOME", "home"), ("ATO_HOME", "ato"),
                      ("CODEX_HOME", "codex"), ("TMPDIR", "tmp")):
        folder = root / name
        folder.mkdir(mode=0o700)
        env[key] = str(folder)
    env.update(GOENV="off", GOWORK="off", GOTOOLCHAIN="local", GOPROXY="off",
               GOSUMDB="off", GOFLAGS="-mod=readonly", XCRUN_NOCACHE="1",
               GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull,
               GIT_TERMINAL_PROMPT="0", ATO_INTEGRATION_GIT="1",
               ATO_MATRIX_PYTHON=sys.executable, PYTHONDONTWRITEBYTECODE="1",
               LC_ALL="en_US.UTF-8")
    return env


def prerequisites(suite, env, pg_bin):
    if suite.startswith("go") and not shutil.which("go", path=env["PATH"]):
        return "Go toolchain missing from PATH"
    if suite in {"python_server", "python_pg"}:
        modules = "import mcp, httpx2, starlette" + (", psycopg" if suite == "python_pg" else "")
        probe = subprocess.run([sys.executable, "-c", modules], env=env, capture_output=True, text=True)
        if probe.returncode:
            detail = probe.stderr.strip().splitlines()
            return f"Python fixture prerequisite: {detail[-1] if detail else probe.returncode}"
    if suite.endswith("_pg"):
        if not pg_bin:
            return "Pass --postgres-bin to authorize the disposable socket-only PostgreSQL fixture"
        for binary in ("initdb", "pg_ctl", "createdb", "postgres", "pg_isready"):
            if not (pg_bin / binary).is_file() or not os.access(pg_bin / binary, os.X_OK):
                return f"Executable {binary} missing from --postgres-bin"
    if suite.endswith("_pg") or suite == "python_socket":
        socket_root, prefix, socket_name = "/tmp", "ato-mx-", ".s.PGSQL.55432"
        if suite == "python_pg":
            socket_root = env["TMPDIR"]
        if suite == "python_socket":
            socket_root = env.get("ATO_TEST_SOCKET_DIR", env["TMPDIR"])
            if "ATO_TEST_SOCKET_DIR" not in env and len(os.fsencode(Path(socket_root) / "ato-uds-0123456789/alias/http.sock")) > 103:
                socket_root = "/tmp"
            prefix, socket_name = "ato-uds-", "http.sock"
        try:
            with tempfile.TemporaryDirectory(prefix=prefix, dir=socket_root) as folder:
                with socket.socket(socket.AF_UNIX) as listener:
                    listener.bind(str(Path(folder).resolve() / socket_name))
                    listener.listen()
        except OSError as exc:
            return f"Private Unix socket unavailable: {exc.strerror}"
    if suite.endswith("_pg") and sys.platform == "darwin":
        ipc = ROOT / "internal/testfixture/postgres/check_ipc.py"
        probe = subprocess.run([sys.executable, "-I", "-S", str(ipc)], env=env,
                               capture_output=True, text=True)
        if probe.returncode:
            return probe.stderr.strip() or "PostgreSQL IPC preflight failed"
    return None


def pattern(names):
    # go test splits patterns on slashes. Each batch shares its full parent path.
    paths = [name.split("/") for name in names]
    return "/".join(
        "^(?:" + "|".join(sorted({re.escape(path[i]) for path in paths})) + ")$"
        for i in range(len(paths[0]))
    )


def run_go(suite, entries, env, log):
    out = {}
    groups = defaultdict(list)
    for case, package, test in entries:
        groups[package, test.rpartition("/")[0]].append((case, test))
    module = (ROOT / "go.mod").read_text().splitlines()[0].split()[1]
    for (package, parent), batch in sorted(groups.items()):
        names = [test for _, test in batch]
        argv = ["go", "test", "-json", "-count=1", "-timeout=3m", "-run", pattern(names), package]
        print(f"# {suite}: {parent=} {argv}", file=log, flush=True)
        result = subprocess.run(argv, cwd=ROOT, env=env, text=True, capture_output=True)
        log.write(result.stdout)
        log.write(result.stderr)
        events = []
        for line in result.stdout.splitlines():
            try:
                events.append(json.loads(line))
            except json.JSONDecodeError:
                continue
        expected_package = module + package[1:]
        outcomes = {e["Test"]: e["Action"] for e in events if e.get("Package") == expected_package
                    and e.get("Test") and e.get("Action") in {"pass", "fail", "skip"}}
        for case, test in batch:
            state = outcomes.get(test, "missing")
            if state == "pass":
                if any(n.startswith(test + "/") and s == "skip" for n, s in outcomes.items()):
                    state = "skip"
                elif result.returncode and "fail" not in outcomes.values():
                    state = "fail"
            out[case] = {"status": state}
    return out


class PythonResults(unittest.TextTestResult):
    def __init__(self, *args):
        super().__init__(*args)
        self.outcomes = {}

    def addSuccess(self, test):
        super().addSuccess(test)
        self.outcomes.setdefault(test.id(), {"status": "pass"})

    def addError(self, test, err):
        super().addError(test, err)
        self.outcomes[test.id()] = {"status": "fail"}

    def addFailure(self, test, err):
        super().addFailure(test, err)
        self.outcomes[test.id()] = {"status": "fail"}

    def addSkip(self, test, reason):
        super().addSkip(test, reason)
        self.outcomes[getattr(test, "test_case", test).id()] = {"status": "skip", "reason": reason}

    def addSubTest(self, test, subtest, err):
        super().addSubTest(test, subtest, err)
        if err is not None:
            self.outcomes[test.id()] = {"status": "fail"}


def python_child(suite, output, names):
    sys.path[:0] = [str(ROOT), str(ROOT / "tests")]

    def execute():
        selected = unittest.TestLoader().loadTestsFromNames(names)
        result = unittest.TextTestRunner(verbosity=2, resultclass=PythonResults).run(selected)
        Path(output).write_text(json.dumps(result.outcomes), encoding="utf-8")
        return 0 if result.wasSuccessful() else 1

    if suite == "python_pg":
        from run_cluster_tests import with_private_database
        sys.path.insert(0, str(ROOT / "tests/cluster"))
        return with_private_database(execute, tmpdir=os.environ["TMPDIR"])
    if suite == "python_server":
        sys.path.insert(0, str(ROOT / "tests/server"))
    return execute()


def run_python(suite, entries, env, log, root):
    output = root / f"{suite}.json"
    argv = [sys.executable, __file__, "--python-child", suite, str(output),
            *(test for _, _, test in entries)]
    print(f"# {suite}: {argv}", file=log, flush=True)
    process = subprocess.run(argv, env=env, cwd=ROOT, stdout=log, stderr=log)
    results = json.loads(output.read_text()) if output.exists() else {}
    missing = {"status": "missing", "reason": f"Python fixture exited {process.returncode} without a case result"}
    outcomes = {case: results.get(test, missing) for case, _, test in entries}
    if process.returncode and all(result["status"] in {"pass", "skip"} for result in outcomes.values()):
        return {case: {"status": "fail", "reason": "Python fixture failed after its test results"}
                for case in outcomes}
    return outcomes


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--only", action="append", metavar="OPERATION", help="run selected rows; repeatable")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--plan", action="store_true", help="list row plans without running tests")
    mode.add_argument("--preflight", action="store_true", help="check selected suite prerequisites without running tests")
    parser.add_argument("--postgres-bin", type=Path, help="opt in to local temporary PostgreSQL with these binaries")
    parser.add_argument("--log", type=Path, help="write detailed command/test output to a file")
    parser.add_argument("--record", metavar="BASELINE", help="replace selected validation results with this run")
    args = parser.parse_args()
    document, rows = load_matrix()
    if args.only:
        missing = sorted(set(args.only) - rows.keys())
        if missing:
            parser.error(f"Unknown operation(s) {', '.join(missing)}")
        rows = {name: rows[name] for name in dict.fromkeys(args.only)}
    if args.plan:
        print(json.dumps({name: row["validation"] for name, row in rows.items()}, indent=2))
        return 0
    groups = defaultdict(list)
    for case in sorted({case for row in rows.values() for case in row["validation"]["cases"]}):
        suite, package, name = selector(case)
        groups[suite].append((case, package, name))
    pg_bin = args.postgres_bin.resolve() if args.postgres_bin else None
    results = {}
    with tempfile.TemporaryDirectory(prefix="ato-matrix-") as folder:
        root = Path(folder).resolve()
        env = isolated_environment(root, pg_bin)
        reasons = {suite: prerequisites(suite, env, pg_bin) for suite in sorted(groups)}
        if args.preflight:
            print(json.dumps(reasons, indent=2))
            return int(any(reasons.values()))
        log = args.log.open("w", encoding="utf-8") if args.log else sys.stderr
        try:
            for suite, entries in sorted(groups.items()):
                reason = reasons[suite]
                if reason:
                    results.update({case: {"status": "blocked", "reason": reason} for case, _, _ in entries})
                elif suite.startswith("go"):
                    go_env = {**env, "ATO_INTEGRATION_POSTGRES": "1"} if suite == "go_pg" else env
                    results.update(run_go(suite, entries, go_env, log))
                else:
                    results.update(run_python(suite, entries, env, log, root))
        finally:
            if args.log:
                log.close()
    report = {}
    for name, row in rows.items():
        validation = row["validation"]
        measured = {case: results[case] for case in validation["cases"]}
        statuses = {result["status"] for result in measured.values()}
        if statuses & {"missing", "fail"}:
            state = "failed"
        elif "pass" not in statuses:
            state = "blocked"
        elif any(measured[case]["status"] == "pass" for case in validation.get("differences", {})):
            state = "divergent"
        elif validation.get("pending") or statuses != {"pass"}:
            state = "partial"
        else:
            state = "checked"
        report[name] = {"status": state, "command": validation["command"], "results": measured}
        for optional in ("pending", "differences"):
            if optional in validation:
                report[name][optional] = validation[optional]
        if args.record:
            validation.update(status=state, tested_baseline=args.record, results=measured)
    if args.record:
        write_matrix(document)
    print(json.dumps(report, indent=2))
    return int(any(row["status"] == "failed" for row in report.values()))


if __name__ == "__main__":
    if sys.version_info < (3, 12):
        raise SystemExit("Python 3.12+ is required")
    if sys.argv[1:2] == ["--python-child"]:
        _, suite, output, *names = sys.argv[1:]
        fixture = Path(output).resolve().parent
        if (suite not in {"python", "python_server", "python_socket", "python_pg"}
                or not fixture.name.startswith("ato-matrix-")
                or any(Path(os.environ.get(key, "")) != fixture / name for key, name in
                       (("HOME", "home"), ("ATO_HOME", "ato"), ("CODEX_HOME", "codex"), ("TMPDIR", "tmp")))):
            raise SystemExit("Python test child requires the matrix runner's isolated environment")
        raise SystemExit(python_child(suite, output, names))
    raise SystemExit(main())
