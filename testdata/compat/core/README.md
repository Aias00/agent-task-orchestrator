# Core compatibility fixtures

These fixtures and the Go tests that consume them are unrun. All data is synthetic. The checks shown in the contract are strings for validation and digest comparisons.

- `spec-input.json` exercises normalized default and omitted fields, a Codex app-server worker, an ACP reviewer, sorted guardrails, Unicode, and literal argv. The injected design doc digest stands in for the hash of the fixture blob. The two golden files freeze the canonical v2.4.0 output bytes with and without the historical default timeouts. The trailing file newline is outside the hashed document.
- `digests.json` supplies the v2.4.0 local request journal digest domain and an example of a stored digest that stops replay after a JSONB representation loses the sign of zero. The JSONB examples model the reader inputs for this case. A later authorized differential run must check actual PostgreSQL behavior and the original receipt path.
- `../contracts/vectors.json` supplies the shared numeric, Unicode, encoding and strict-input vectors. The contract tests compare exact bytes and digest inputs to the hand-authored oracle.

The compatibility scenarios use Python v2.4.0 at `7e9e1f8` as the reference. See `ato/spec.py`, `ato/cluster/node.py`, `ato/request_journal.py`, and `ato/product.py`.
