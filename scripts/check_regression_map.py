#!/usr/bin/env python3
"""Validate the Python-to-Go regression inventory against discovered and executed tests."""
import argparse
from collections import Counter
import hashlib
import json
from pathlib import Path
import subprocess
import sys


ROOT = Path(__file__).resolve().parents[1]
MAPPING = ROOT / "testdata/compat/python-go-regressions.json"
DECISIONS = ROOT / "testdata/compat/python-go-decisions.json"
BASELINE_COUNT = 415
BASELINE_DIGEST = "1c67d4b76ba8dca05c478e2e841882d0426770cfeb66e7954c0a351259ab60d5"
STATUSES = {"existing-go", "added-go"}
DECISION_FIELDS = {"python_id", "python_behavior", "go_behavior", "evidence", "decision"}


def duplicates(values):
    return sorted(value for value, count in Counter(values).items() if count > 1)


def passed_tests(events, module):
    tests = set()
    completed = set()
    failed = set()
    for line in events:
        event = json.loads(line)
        package = event.get("Package", "")
        test = event.get("Test")
        action = event.get("Action")
        if action in {"fail", "build-fail"}:
            failed.add(package or event.get("ImportPath") or "unknown package")
        if action == "pass" and package.startswith(module + "/"):
            if test:
                tests.add((package, test))
            else:
                completed.add(package)
    if failed:
        raise ValueError("failed Go results for " + ", ".join(sorted(failed)))
    incomplete = {package for package, _ in tests} - completed
    if incomplete or not tests:
        raise ValueError("expected complete, passing Go package results")
    return {f"{package.removeprefix(module + '/')}::{test}" for package, test in tests}


def validate(rows, decisions, python_ids, go_passed):
    errors = []
    discovered = set(python_ids)
    if len(discovered) != len(python_ids):
        errors.append(f"duplicate Python discovery IDs: {', '.join(duplicates(python_ids))}")
    digest = hashlib.sha256("\n".join(sorted(python_ids)).encode()).hexdigest()
    if len(python_ids) != BASELINE_COUNT or digest != BASELINE_DIGEST:
        errors.append(f"default Python discovery differs from the frozen baseline ({len(python_ids)} IDs, SHA-256 {digest})")
    if not isinstance(rows, list):
        return [*errors, "regression map must be a JSON array"]
    if not isinstance(decisions, list):
        return [*errors, "decisions must be a JSON array"]

    mapped = []
    for index, row in enumerate(rows, 1):
        if not isinstance(row, dict) or set(row) != {"python_id", "status", "targets", "reason"}:
            errors.append(f"row {index}: expected python_id, status, targets and reason")
            continue
        python_id, status, targets, reason = (row[key] for key in ("python_id", "status", "targets", "reason"))
        if not isinstance(python_id, str) or not python_id.strip():
            errors.append(f"row {index}: invalid python_id")
            continue
        mapped.append(python_id)
        if not isinstance(status, str) or status not in STATUSES:
            errors.append(f"{python_id}: invalid status {status!r}")
            continue
        if not isinstance(reason, str) or not reason.strip():
            errors.append(f"{python_id}: empty reason")
        if not isinstance(targets, list) or not targets or any(not isinstance(x, str) or not x.strip() for x in targets):
            errors.append(f"{python_id}: expected at least one nonempty target")
            continue
        if duplicates(targets):
            errors.append(f"{python_id}: duplicate targets: {', '.join(duplicates(targets))}")
        for target in targets:
            if target not in go_passed:
                errors.append(f"{python_id}: target missing from passing Go tests: {target}")
    decided = []
    for index, row in enumerate(decisions, 1):
        if (not isinstance(row, dict) or set(row) != DECISION_FIELDS
                or any(not isinstance(value, str) or not value.strip() for value in row.values())):
            errors.append(f"decision {index}: expected nonempty python_id, python_behavior, go_behavior, evidence and decision")
            continue
        decided.append(row["python_id"])
    for label, ids in (("regression map", mapped), ("decisions", decided)):
        if ids != sorted(ids):
            errors.append(f"{label} must be sorted by python_id")
    covered = mapped + decided
    for label, values in (
        ("Duplicate IDs", duplicates(covered)),
        ("Missing IDs", sorted(discovered - set(covered))),
        ("Unexpected IDs", sorted(set(covered) - discovered)),
    ):
        if values:
            errors.append(f"{label} ({len(values)}):\n  " + "\n  ".join(values))
    return errors


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("go_results", nargs="+", type=Path, help="One go test -json file per successful platform or integration run")
    args = parser.parse_args()
    discovery = subprocess.check_output([sys.executable, "-B", str(ROOT / "scripts/run_tests.py"), "--list"], text=True)
    python_ids = json.loads(discovery)
    module = (ROOT / "go.mod").read_text(encoding="utf-8").splitlines()[0].split()[1]
    go_passed = set()
    for result_path in args.go_results:
        try:
            with result_path.open(encoding="utf-8") as events:
                go_passed.update(passed_tests(events, module))
        except (OSError, ValueError) as exc:
            parser.exit(1, f"{result_path}: {exc}\n")
    rows = json.loads(MAPPING.read_text(encoding="utf-8"))
    decisions = json.loads(DECISIONS.read_text(encoding="utf-8"))
    errors = validate(rows, decisions, python_ids, go_passed)
    if errors:
        print("\n".join(errors), file=sys.stderr)
        return 1
    counts = Counter(row["status"] for row in rows)
    print(f"{len(rows) + len(decisions)} baseline IDs accounted for, {len(rows)} mapped and {len(decisions)} decisions")
    print(", ".join(f"{status}={counts[status]}" for status in sorted(STATUSES)))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
