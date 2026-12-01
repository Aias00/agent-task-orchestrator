"""Check audit behavior outside the frozen compatibility discovery."""
import contextlib
import io
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest

from scripts import check_regression_map as audit


MODULE = "fixture.invalid/ato"
PACKAGE = MODULE + "/internal/fixture"
TIMESTAMP = "2026-01-01T00:00:00Z"


def event(action, test=None, **fields):
    result = {"Time": TIMESTAMP, "Action": action, "Package": PACKAGE, **fields}
    if test is not None:
        result["Test"] = test
    return json.dumps(result)


class RegressionMapAuditTests(unittest.TestCase):
    def test_frozen_baseline_allows_additions_to_discovery(self):
        rows = json.loads((audit.COMPAT / "python-go-regressions.json").read_text(encoding="utf-8"))
        decisions = json.loads((audit.COMPAT / "python-go-decisions.json").read_text(encoding="utf-8"))
        baseline = [item["python_id"] for item in rows + decisions]
        added = "test_new_behavior.NewBehaviorTests.test_case"
        self.assertEqual(audit.validate(rows, decisions, [*baseline, added]), [])

        errors = audit.validate(rows, decisions, [*baseline[1:], added])
        self.assertTrue(any(baseline[0] in error for error in errors))

        replacement = [dict(rows[0], python_id=added), *rows[1:]]
        replacement.sort(key=lambda row: row["python_id"])
        errors = audit.validate(replacement, decisions, [*baseline, added])
        self.assertTrue(any("differ from the frozen baseline" in error for error in errors))

    def test_exact_results_come_from_completed_packages(self):
        tests = audit.passed_tests([
            event("start"),
            event("run", "TestCases"),
            event("run", "TestCases/passed"),
            event("pause", "TestCases/passed"),
            event("cont", "TestCases/passed"),
            event("pass", "TestCases/passed"),
            event("run", "TestCases/skipped"),
            event("skip", "TestCases/skipped"),
            event("pass", "TestCases"),
            event("pass"),
        ], MODULE)
        self.assertEqual(tests, {"internal/fixture::TestCases/passed"})

    def test_rejects_missing_run_failure_and_truncation(self):
        completed = [event("start"), event("run", "TestCases"), event("pass", "TestCases")]
        for events in (
            [event("start"), event("pass", "TestCases"), event("pass")],
            [*completed, event("run", "TestCases/late"), event("pass", "TestCases/late"), event("pass")],
            [*completed[:2], event("run", "TestCases/late"), *completed[2:], event("pass", "TestCases/late"), event("pass")],
            [*completed, event("fail")],
            [*completed, json.dumps({"ImportPath": PACKAGE, "Action": "build-fail"})],
            [*completed, event("start", Package=MODULE + "/unfinished"), event("pass")],
            [*completed, event("output", Output=f"ok  \t{PACKAGE}\t(cached)\n"), event("pass")],
            completed,
        ):
            with self.subTest(events=events), self.assertRaises(ValueError):
                audit.passed_tests(events, MODULE)

    def test_targets_must_pass_together_on_the_applicable_platform_and_layer(self):
        rows = [
            {"python_id": "shared", "status": "added-go", "targets": ["first", "second"]},
            {"python_id": "darwin", "status": "added-go", "targets": ["socket"], "platforms": ["darwin"]},
            {"python_id": "db", "status": "added-go", "targets": ["sql"], "layer": "postgres"},
        ]
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            errors = audit.report(rows, [], {
                ("darwin", "native"): {"first", "sql"},
                ("linux", "native"): {"second", "socket", "sql"},
            })
        self.assertEqual(len(errors), 3)
        self.assertIn("darwin native darwin: missing passing events for socket", errors)
        self.assertIn("Go evidence on at least one applicable platform: verified=0, pending=3", output.getvalue())

    def test_same_result_cannot_supply_evidence_for_two_platforms(self):
        with tempfile.TemporaryDirectory() as directory:
            log = Path(directory) / "go.jsonl"
            log.write_text("\n".join([
                event("start"), event("run", "TestCases"), event("pass", "TestCases"), event("pass"),
            ]), encoding="utf-8")
            args = SimpleNamespace(
                go_results=[f"darwin={log}", f"linux={log}"],
                postgres_results=[],
                require_both_platforms=True,
            )
            runs, errors = audit.read_results(args, MODULE)
            self.assertEqual(runs, {
                ("darwin", "native"): {"internal/fixture::TestCases"},
                ("linux", "native"): None,
            })
            self.assertEqual(len(errors), 1)
            self.assertIn("same event file", errors[0])


if __name__ == "__main__":
    unittest.main()
