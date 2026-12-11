# Configure an MCP controller

Use a private controller identity with the repository grants for its tasks. Start a local stdio service or connect to the deployed HTTP endpoint. Configure the client from the matching [controller templates](../skills/ato/templates). The service setup is in the [MCP operator guide](mcp-api.md).

For DSH, merge the stdio or HTTP patch into the dedicated controller profile. The headless profile needs its credentials service enabled. Provision the template’s token reference in the private DSH credential store. The stdio patch forwards the token and selects the service state directories.

The [intent journal](../skills/ato/scripts/dsh_intent.mjs) records the service, principal, operation and exact arguments before a mutation. Prepare the request in a directory owned by the controller with mode 0700. After a lost reply, retrieve the saved request with `show` and use its existing key on the same service. Node.js 22.13 or newer runs the helper.

```sh
node dsh_intent.mjs --store "$intent_db" prepare "$service" "$principal" submit < args.json
node dsh_intent.mjs --store "$intent_db" show "$request_id"
```

Before putting a DSH controller into service, verify the worker cannot read a harmless sentinel beside its private intent store. Run the check with the deployed worker identity and sandbox. A controller on a separate device or OS account can provide this boundary.

Controllers can use MCP for discovery, validate/submit, list/status/diff/trace/inbox, and STOP/resume. HTTP REST and CLI remain available for operators and scripts. New MCP/API tasks do not bind or wake native conversations. Verified Codex-origin completion notifications remain supported; AGY session notifications remain unsupported.

## Task submission origins

| Origin | How it works |
| --- | --- |
| Codex | Submit with `ato run` from a Codex session. The Observer can deliver completion notifications to a verified origin session. |
| DeepSeek Harness (DSH) | Submit through ATO MCP using a dedicated controller profile (enable the `credentials` plugin for headless token resolution). Resume the DSH session to query evidence. |
| AGY (Antigravity) | Prefix submission with `ATO_SUBMISSION_KIND=agy` and inspect progress via `ato status TASK_ID`. Session notifications are currently unsupported. |
| Terminal or script | Use `ato run` and query by Task ID. Set `ATO_SUBMISSION_KIND=cursor` from a Cursor terminal to record the origin. |

Worker and reviewer kinds are in [Workers and reviewers](workers.md).

## Qualification matrix

| Layer | Evidence | What is not established |
| --- | --- | --- |
| Existing native Worker/Reviewer adapters | Prior implementation retained; [Codex qualification](https://github.com/Aias00/agent-task-orchestrator/blob/8d703524bbf2cb4491aca7dfeca7b351af710732/docs/history/records/codex-mcp-validation.md) adds one bounded real Codex worker and independent marker check | Other providers/reviewers are not newly qualified |
| Service + official MCP SDK | Prior 126-test report plus [current regression](https://github.com/Aias00/agent-task-orchestrator/blob/8d703524bbf2cb4491aca7dfeca7b351af710732/docs/history/records/mcp-controller-validation.md); actual SDK in-process calls including packaged examples | Does not establish any native client UI/tool approval behavior |
| Actual loopback + stdio | Bounded HTTP/MCP socket and CLI stdio harness with temporary stores, synthetic credentials and intercepted dispatch | Public network, reverse proxy/TLS, deployment load, OS/power crash recovery |
| Codex CLI 0.171.0 controller | [Native qualification](https://github.com/Aias00/agent-task-orchestrator/blob/8d703524bbf2cb4491aca7dfeca7b351af710732/docs/history/records/codex-mcp-validation.md): actual stdio + loopback HTTP tool calls, exact replay, one real worker, synthetic STOP/resume and offline evidence verification | Requires an available mutation approval route; does not qualify Work/app, public TLS/proxy or push wakeup |
| Cursor controller config | Official schema + installed help; template syntax, install and SDK contract tests | Actual client connection not exercised |
| DeepSeek Harness controller | Mac mini, DSH 0.2.2-rc.2: stdio discovery, validation, submission to a real Codex worker and status/diff after session resume | DSH over HTTP and lost-submit-reply replay pending |
| AGY controller | Official transport fields + installed help; manual setup checklist | Secure token reference/forwarding and actual connection not exercised |
| Grok Bot (`https://x.ai/bot`) | Product-specific official docs; manual capability checklist | Exact ATO-compatible client config/auth, durable keys, network access and actual connection not established |
| Native notification delivery | Existing origin-aware mechanisms preserved | New MCP/API task origin does not bind/wake a native session; polling is not push |
