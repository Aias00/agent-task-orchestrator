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


ROOT = Path(__file__).resolve().parents[1]
MATRIX = ROOT / "docs/go/operation-matrix.json"
SUITES = {"go", "go_pg"}


def selector(case):
    suite, separator, target = case.partition(":")
    if not separator or suite not in SUITES or not target:
        raise ValueError(f"Invalid case selector {case!r}")
    package, separator, test = target.partition("#")
    if (not separator or not re.fullmatch(r"\./(?:internal|cmd)/[a-z0-9_/]+", package)
            or not re.fullmatch(r"Test\w+(?:/[\w.-]+)*", test)):
        raise ValueError(f"Invalid Go case selector {case!r}")
    return suite, package, test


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
    if not shutil.which("go", path=env["PATH"]):
        return "Go toolchain missing from PATH"
    if suite == "go_pg":
        if not pg_bin:
            return "Pass --postgres-bin to authorize the disposable socket-only PostgreSQL fixture"
        for binary in ("initdb", "pg_ctl", "createdb", "postgres", "pg_isready"):
            if not (pg_bin / binary).is_file() or not os.access(pg_bin / binary, os.X_OK):
                return f"Executable {binary} missing from --postgres-bin"
        try:
            with tempfile.TemporaryDirectory(prefix="ato-mx-", dir="/tmp") as folder:
                with socket.socket(socket.AF_UNIX) as listener:
                    listener.bind(str(Path(folder).resolve() / ".s.PGSQL.55432"))
                    listener.listen()
        except OSError as exc:
            return f"Private Unix socket unavailable: {exc.strerror}"
    if suite == "go_pg" and sys.platform == "darwin":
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
                else:
                    go_env = {**env, "ATO_INTEGRATION_POSTGRES": "1"} if suite == "go_pg" else env
                    results.update(run_go(suite, entries, go_env, log))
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
    raise SystemExit(main())
