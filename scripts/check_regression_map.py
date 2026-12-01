#!/usr/bin/env python3
"""Audit the frozen Python baseline against native go test -json results."""
import argparse
from collections import Counter
from datetime import datetime
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys


ROOT = Path(__file__).resolve().parents[1]
COMPAT = ROOT / "testdata/compat"
BASELINE_COUNT = 415
BASELINE_DIGEST = "1c67d4b76ba8dca05c478e2e841882d0426770cfeb66e7954c0a351259ab60d5"
PLATFORMS = ("darwin", "linux")
STATUSES = ("existing-go", "added-go")
GO_TARGET = re.compile(r"[\w-]+(?:/[\w-]+)*::Test\w+(?:/\S+)*")
DECISION_FIELDS = {"python_id", "python_behavior", "go_behavior", "evidence", "decision"}


def duplicates(values):
    return sorted(value for value, count in Counter(values).items() if count > 1)


def passed_tests(events, module):
    """Count only exact test runs that settled successfully in a passing package."""
    packages = {}
    tests = {}
    for line_number, line in enumerate(events, 1):
        try:
            event = json.loads(line)
        except ValueError as exc:
            raise ValueError(f"line {line_number}: invalid Go test JSON") from exc
        if not isinstance(event, dict):
            raise ValueError(f"line {line_number}: expected a Go test event")
        action = event.get("Action")
        if action in ("fail", "build-fail"):
            subject = event.get("Test") or event.get("Package") or event.get("ImportPath")
            raise ValueError(f"line {line_number}: {action} for {subject}")
        if action == "build-output":
            if not isinstance(event.get("ImportPath"), str) or not isinstance(event.get("Output"), str):
                raise ValueError(f"line {line_number}: invalid Go build output")
            continue

        package, test = event.get("Package"), event.get("Test")
        if not isinstance(package, str) or not (package == module or package.startswith(module + "/")):
            raise ValueError(f"line {line_number}: unexpected Go package {package!r}")
        if "Test" in event and (not isinstance(test, str) or not test):
            raise ValueError(f"line {line_number}: invalid Go test name")
        try:
            timestamp = datetime.fromisoformat(event.get("Time"))
            if timestamp.tzinfo is None:
                raise ValueError("missing time zone")
        except (TypeError, ValueError) as exc:
            raise ValueError(f"line {line_number}: invalid Go event timestamp") from exc

        key = (package, test)
        top, _, _ = test.partition("/") if test is not None else (None, "", "")
        if action == "start" and test is None and package not in packages:
            packages[package] = "start"
        elif packages.get(package) != "start":
            raise ValueError(f"line {line_number}: {action} outside a running package {package}")
        elif action == "output":
            output = event.get("Output")
            if not isinstance(output, str):
                raise ValueError(f"line {line_number}: expected Go test output")
            if test is None and output.startswith("ok  \t" + package + "\t") and output.rstrip().endswith("\t(cached)"):
                raise ValueError(f"line {line_number}: cached Go result for {package}")
        elif action == "run" and test is not None and key not in tests:
            if top != test and tests.get((package, top)) not in ("run", "pause"):
                raise ValueError(f"line {line_number}: {test} ran outside its parent test")
            tests[key] = "run"
        elif action == "pause" and test is not None and tests.get(key) == "run":
            tests[key] = "pause"
        elif action == "cont" and test is not None and tests.get(key) == "pause":
            tests[key] = "run"
        elif action in ("pass", "skip") and test is None:
            packages[package] = action
        elif action in ("pass", "skip") and tests.get(key) == "run":
            if top != test and tests.get((package, top)) not in ("run", "pause"):
                raise ValueError(f"line {line_number}: {test} finished outside its parent test")
            tests[key] = action
        else:
            raise ValueError(f"line {line_number}: unexpected {action!r} event for {package} {test or ''}")

    for (package, test), result in tests.items():
        if result not in ("pass", "skip") or packages[package] != "pass":
            raise ValueError(f"incomplete Go test result for {package} {test}")
    if "start" in packages.values():
        raise ValueError("incomplete Go package results")
    # An aggregate result cannot stand in for a skipped subtest.
    skipped = {(package, test) for (package, test), result in tests.items() if result == "skip"}
    incomplete = set()
    for package, test in skipped:
        while "/" in test:
            test = test.rpartition("/")[0]
            incomplete.add((package, test))
    passed = {
        f"{package.removeprefix(module + '/')}::{test}"
        for (package, test), result in tests.items()
        if result == "pass"
        and (package, test) not in incomplete
        and not any(
            package == skipped_package and test.startswith(skipped_test + "/")
            for skipped_package, skipped_test in skipped
        )
    }
    if not passed:
        raise ValueError("expected a passing Go test from a completed package")
    return passed


def nonempty(value):
    return isinstance(value, str) and bool(value.strip())


def validate(rows, decisions, python_ids):
    if not isinstance(python_ids, list) or any(not nonempty(value) for value in python_ids):
        return ["Python discovery must contain an array of nonempty test IDs"]
    errors = []
    discovered = set(python_ids)
    if len(discovered) != len(python_ids):
        errors.append(f"duplicate Python discovery IDs: {', '.join(duplicates(python_ids))}")
    if not isinstance(rows, list) or not isinstance(decisions, list):
        return [*errors, "regression and decision files must each contain a JSON array"]

    mapped = []
    for index, row in enumerate(rows, 1):
        required = {"python_id", "status", "targets", "reason"}
        if not isinstance(row, dict) or not required <= row.keys() or row.keys() - required - {"platforms", "layer"}:
            errors.append(f"row {index}: expected python_id, status, targets and reason, with optional platforms and layer")
            continue
        python_id, status, targets, reason = (row[key] for key in ("python_id", "status", "targets", "reason"))
        if not nonempty(python_id):
            errors.append(f"row {index}: invalid python_id")
            continue
        mapped.append(python_id)
        if status not in STATUSES:
            errors.append(f"{python_id}: invalid status {status!r}")
            continue
        if not nonempty(reason):
            errors.append(f"{python_id}: empty reason")
        if not isinstance(targets, list) or not targets or any(not nonempty(target) for target in targets):
            errors.append(f"{python_id}: expected at least one nonempty target")
            continue
        if duplicates(targets):
            errors.append(f"{python_id}: duplicate targets: {', '.join(duplicates(targets))}")
        platforms = row.get("platforms", list(PLATFORMS))
        if not isinstance(platforms, list) or not platforms or any(p not in PLATFORMS for p in platforms) or duplicates(platforms):
            errors.append(f"{python_id}: invalid platforms {platforms!r}")
        if row.get("layer", "native") not in ("native", "postgres"):
            errors.append(f"{python_id}: invalid layer {row['layer']!r}")
        for target in targets:
            if not GO_TARGET.fullmatch(target):
                errors.append(f"{python_id}: expected an exact Go package::Test target: {target}")

    choices = []
    for index, decision in enumerate(decisions, 1):
        if not isinstance(decision, dict) or decision.keys() != DECISION_FIELDS or any(not nonempty(value) for value in decision.values()):
            errors.append(f"decision {index}: expected nonempty python_id, python_behavior, go_behavior, evidence and decision")
            continue
        choices.append(decision["python_id"])

    if mapped != sorted(mapped) or choices != sorted(choices):
        errors.append("regression and decision rows must each be sorted by python_id")
    # The two inventories identify the frozen tests. Discovery can grow, but
    # it must still contain every frozen ID and cannot redefine the inventory.
    accounted = mapped + choices
    digest = hashlib.sha256("\n".join(sorted(accounted)).encode()).hexdigest()
    if len(accounted) != BASELINE_COUNT or digest != BASELINE_DIGEST:
        errors.append(f"regression and decision IDs differ from the frozen baseline ({len(accounted)} IDs, SHA-256 {digest})")
    for label, values in (
        ("Duplicate IDs", duplicates(accounted)),
        ("Frozen IDs missing from Python discovery", sorted(set(accounted) - discovered)),
    ):
        if values:
            errors.append(f"{label} ({len(values)}):\n  " + "\n  ".join(values))
    return errors


def read_results(args, module):
    runs = {}
    errors = []
    sources = set()
    for layer, specs in (("native", args.go_results), ("postgres", args.postgres_results)):
        for spec in specs:
            platform, sep, path = spec.partition("=")
            if not sep or platform not in PLATFORMS or not path:
                raise ValueError(f"expected darwin=PATH or linux=PATH, got {spec!r}")
            key = (platform, layer)
            if key in runs:
                raise ValueError(f"duplicate {platform} {layer} evidence")
            runs[key] = None
            try:
                source = Path(path)
                stat = source.stat()
                identity = (stat.st_dev, stat.st_ino)
                if identity in sources:
                    raise ValueError("the same event file was supplied more than once")
                sources.add(identity)
                with source.open(encoding="utf-8") as events:
                    runs[key] = passed_tests(events, module)
            except (OSError, ValueError) as exc:
                errors.append(f"{platform} {layer} ({path}): {exc}")
    if args.require_both_platforms and any((platform, "native") not in runs for platform in PLATFORMS):
        errors.append("native Go evidence is required for darwin and linux")
    return runs, errors


def report(rows, decisions, runs):
    counts = Counter(row["status"] for row in rows)
    print(f"{len(rows) + len(decisions)} baseline IDs: "
          + ", ".join(f"{status}={counts[status]}" for status in STATUSES)
          + f", decisions={len(decisions)}\n")
    errors = []
    verified = set()
    for platform in PLATFORMS:
        for layer in ("native", "postgres"):
            eligible = [
                row for row in rows
                if row.get("layer", "native") == layer and platform in row.get("platforms", PLATFORMS)
            ]
            key = (platform, layer)
            passed = runs.get(key)
            covered = 0
            run = "run invalid" if key in runs else "run pending"
            if passed is not None:
                run = "passed events supplied"
                for row in eligible:
                    missing = set(row["targets"]) - passed
                    if missing:
                        errors.append(f"{platform} {layer} {row['python_id']}: missing passing events for {', '.join(sorted(missing))}")
                    else:
                        covered += 1
                        verified.add(row["python_id"])
            unmatched = len(eligible) - covered
            print(f"- {platform} {layer}: {run}, verified={covered}, pending={unmatched}")
    print(f"\nGo evidence on at least one applicable platform: verified={len(verified)}, pending={len(rows) - len(verified)}\n")
    for status in STATUSES:
        covered = sum(row["status"] == status and row["python_id"] in verified for row in rows)
        print(f"- {status}: verified={covered}, pending={counts[status] - covered}")
    return errors


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("go_results", nargs="+", metavar="PLATFORM=PATH", help="A fresh native Go JSON event log for each platform tested")
    parser.add_argument("--postgres-results", action="append", default=[], metavar="PLATFORM=PATH", help="A separate Go JSON event log from a disposable PostgreSQL fixture")
    parser.add_argument("--require-both-platforms", action="store_true", help="Require fresh native evidence for both darwin and linux")
    args = parser.parse_args()

    try:
        discovery = subprocess.check_output([sys.executable, "-B", str(ROOT / "scripts/run_tests.py"), "--list"], text=True)
        python_ids = json.loads(discovery)
        module = (ROOT / "go.mod").read_text(encoding="utf-8").splitlines()[0].split()[1]
        rows = json.loads((COMPAT / "python-go-regressions.json").read_text(encoding="utf-8"))
        decisions = json.loads((COMPAT / "python-go-decisions.json").read_text(encoding="utf-8"))
        errors = validate(rows, decisions, python_ids)
        if not errors:
            print(f"Python discovery: {len(python_ids)} IDs, {len(python_ids) - BASELINE_COUNT} added since the frozen baseline")
            runs, errors = read_results(args, module)
            errors.extend(report(rows, decisions, runs))
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        parser.exit(1, f"{exc}\n")
    if errors:
        print("\n".join(errors), file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
