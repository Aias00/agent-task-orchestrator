# Storage differential and fault fixtures

All databases are synthetic and disposable. SQLite tests use temporary files. PostgreSQL cases require a fresh dedicated fixture database.

| Case | Fixture and interruption | Expected result |
| --- | --- | --- |
| S01 | Version-5 notifications with legacy pending, claimed, sent, unknown and retired workflow origin. Interrupt before schema version update. | DDL and quarantine roll back together. Reapply with drain and both locks. Historical sent and unknown retain payload and receipt. Legacy pending and claimed become unknown. A late version-5 insert is quarantined. |
| S02 | Five notification kinds, stale targets and parent witnesses. Kill between claim and begin, after begin and after sender acknowledgement. | Only pending and expired claims are eligible. Begin persists unknown. The original attempt and receipt settle once. An unrelated attempt cannot overwrite the witness. |
| S03 | Open a Codex-origin question with an aborting outbox trigger, then answer between claim and begin. | Trigger failure rolls back question, task revision and event. Answered question cannot cross the send fence. |
| S04 | Lose response after business write. Replay same key with matching and different digests. | The first request is unresolved until reconciled. Different digest conflicts. Large integers survive round-trip. |
| S05 | Crash node after reserve, prepared or recorded, then restore an older authority epoch. | Retain original command digest and run, disallow re-reserve, and reject stale authority. |
| S06 | Concurrent standalone and DAG capacity claims for one slot. Then expire heartbeat and active lease before settlement. | Node-row lock serializes reservation. Unknown capacity remains occupied. |
| S07 | Inject failure inserting PG request receipt after command or material insertion. | Entire transaction rolls back including reservation, STOP epoch and command. |
| S08 | Race an input append with the PG publication seal and local ref CAS. | PG then SQLite serializes publication and STOP. Stale input coverage blocks completion. |
| S09 | Interrupted checks and cross-review responses, with STOP or a changed candidate. | Old attempt cannot overwrite evidence or settle a new run. Independent checks and mutation witness remain required. |
| S10 | Persist an ACP launch with a different ID in the pre-launch bridge document. Reopen before dispatch, and supply conflicting typed or native IDs. | Recovery returns the ID from the durable launch plus the process identity. Conflicting launch or dispatch bindings fail. |
| S11 | Change the owner, set STOP after ACK intent, or fail the ACK evidence insert after the write callback. | No write on stale owner or STOP. The attempted write remains unknown after the insert fault and executes only once across retries. |
| S12 | Finish cross-review with an absent witness, stale revision, changed product or mismatched stored fingerprint. Repeat with a valid witness, then abort the next group after STOP. | Only the valid witness settles an aggregate. Abort records an incomplete group without approval. |
| S13 | Read legacy timeout provenance and checks with SQL NULL, JSON null, missing fields, or a negative returncode from synthetic historical rows. | Preserve source columns, raw diagnostic bytes and receipt IDs. Partial invocations remain raw evidence. No execution deadline is derived. |
| S14 | Migrate synthetic PG v4 with an active retired workflow and a missing command table, then mark that workflow completed. | The first attempt rolls back DDL and keeps version 4. The explicit retry upgrades to version 5 while preserving the historical spec digest. |
| S15 | Reserve a launch. Mark without the token, claim before registration, try a different token after registration, then claim twice with the correct token. | Only the original registered process with the durable token acquires ownership, once. |
| S16 | Page terminal and active parent IDs. Race standalone input append and STOP with a short node callback, then attempt an old epoch and a damaged input prefix. | History remains visible in ID order. The PG task lock serializes changes. Stale or damaged inputs block the callback and unknown capacity stays reserved. |
| S17 | Prepare a child resume and race parent STOP with the fenced spawn, including callback error or cancellation. | Parent STOP and spawn serialize. A stale member, generation, run or manifest blocks launch. Lost results use the original run for reconciliation. |
