"""Future C01 oracle. Run explicitly against an isolated v2.4.0 source checkout."""
from __future__ import annotations

import argparse
import hashlib
import json
from pathlib import Path
import sys


def input_bytes(case: dict) -> bytes:
    if "input_hex" in case:
        return bytes.fromhex(case["input_hex"])
    if "repeat" in case:
        return (case["prefix"] + case["repeat"] * case["repeat_count"] + case["suffix"]).encode("utf-8")
    return case["input"].encode("utf-8")


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("python_baseline", type=Path)
    args = parser.parse_args()
    sys.path.insert(0, str(args.python_baseline.resolve()))
    from ato.spec import TaskError, canonical_json, sha256_bytes, strict_json

    vectors = json.loads(Path(__file__).with_name("vectors.json").read_text(encoding="utf-8"))
    digests = {}
    for case in vectors["canonical"]:
        actual = canonical_json(strict_json(input_bytes(case)))
        expected = case["expected_utf8"].encode("utf-8")
        expected_hash = hashlib.sha256(expected).hexdigest()
        if actual != expected or sha256_bytes(actual) != expected_hash:
            raise AssertionError((case["id"], actual, expected))
        digests[case["id"]] = expected_hash

    for case in vectors["rejected"]:
        try:
            strict_json(input_bytes(case))
        except TaskError as exc:
            if exc.code != case["code"]:
                raise AssertionError((case["id"], exc.code, case["code"])) from exc
        else:
            raise AssertionError((case["id"], "unexpected acceptance"))

    for case in vectors["digest_only"]:
        expected = case["expected_utf8"].encode("utf-8")
        wrapped = b'{"payload":' + expected + b"}"
        actual = canonical_json(strict_json(wrapped)["payload"])
        if actual != expected:
            raise AssertionError((case["id"], actual, expected))
        digests[case["id"]] = sha256_bytes(actual)

    print(json.dumps(digests, sort_keys=True, indent=2))


if __name__ == "__main__":
    main()
