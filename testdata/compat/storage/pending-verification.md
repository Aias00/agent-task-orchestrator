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
