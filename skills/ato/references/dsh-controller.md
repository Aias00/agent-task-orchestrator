# DeepSeek Harness as an ATO controller

DSH `0.2.2-rc.2` submitted a real Codex task over stdio MCP on a Mac mini.
The same DSH session resumed and inspected the passing check and diff. The
controller used Magpie and the Codex worker used `gpt-6.2-sol`. The HTTP
transport and lost-submit-reply exercise still need a DSH-specific run.

## Configure the controller profile

Use a dedicated `DSH_HOME` in a private controller workspace, outside Git and
worker worktrees. These example paths are on the controller's device. Replace
them with the approved local paths. For a new `ato-controller` profile, the
source build can initialize it from the shipped `web` template without booting:

```sh
install -d -m 700 "$HOME/.local/share/ato-controller" "$HOME/.local/share/ato-controller/dsh"
export DSH_HOME="$HOME/.local/share/ato-controller/dsh"
dsh --profile ato-controller --from-default-profile web --dump-default-config >/dev/null
```

Use `--from-default-profile` only for initial creation. It replaces an existing
custom profile directory. Merge one template's top-level `insert` operation into
`$DSH_HOME/profiles/ato-controller/cordis.patch.yml`, preserving the other entries.
The CLI distribution includes `@deepseek-ai/dsh-mcp-client`; base-backed profiles
supply `tools` and `credentials`. DSH applies bundle, profile, home and explicit
`--patch` layers in that order. Keep this patch scoped to the controller profile
and check later layers for an `mcp-ato` or `serverName: ato` collision.

| Connection | Template | Configure |
| --- | --- | --- |
| Deployed standalone or cluster service | [Streamable HTTP patch](../templates/dsh-http.patch.yml) | Use the approved `https://…/mcp` URL and a bearer credential bound to the controller principal. Host/Origin policy stays with the service. |
| Local standalone ATO | [stdio patch](../templates/dsh-stdio.patch.yml) | Supply the absolute ATO executable, host config and existing cwd, plus paths to the intended persistent `ATO_HOME` and `CODEX_HOME`. The [bot-only host example](../templates/server-stdio.example.json) sets `stdio_principal` to `coordinator`. |

For a controller based on the `headless` profile, include this operation in
the controller patch. That profile disables the credentials service by default,
and the MCP entry waits for it before registering its tools.

```yaml
- id: credentials
  disabled: false
```

The templates resolve `${credential:ATO_CONTROLLER_TOKEN}` at connection time.
Provision the reference through the controller's DSH credential store. The local
provider accepts `version: 1` and a `refs` mapping in the owner-only
`$DSH_HOME/.credentials.yaml` file. An operator can add `ATO_CONTROLLER_TOKEN`
to that mapping with a private editor or through the DSH credentials API. Keep
values out of commands, patches, specs, the intent store and session messages.
Stdio scrubs inherited credential-shaped variables, so its patch explicitly maps
the DSH reference to `ATO_SERVER_TOKEN_BOT` in the child's `env`. ATO requires
this variable at startup even though stdio calls use `stdio_principal` as their
identity. Match the environment name to the host config's `token_env`. The
configured secret must be 32–4096 printable non-space ASCII characters.

Grant `read` for inspection only, or `read` and `control` to a controller
authorized to submit and manage tasks. Restrict repository aliases and, on a
cluster, node/repository grants to the authorized work. `control` can dispatch
worker code and executable independent checks. Human answers and acceptance use
a separate authorized human channel with `human` scope and the required
repository grants. Keep that credential with the human operator.

Keep the private workspace, `DSH_HOME`, credential store and intent store beyond
worker read access. A different worker OS account with a private controller
directory, or a controller on a different device, provides this separation.
Local stdio starts ATO under the invoking user, so same-account workers require
an independently enforced and verified read boundary. Mode `0700` and scrubbed
child environments alone leave same-user disk reads possible. Use HTTP to an
isolated worker service when this boundary is unavailable. Include an authorized
worker read attempt against a harmless controller sentinel in qualification.

Install or copy the whole `ato` skill to `$DSH_HOME/skills/ato`. DSH discovers
that root. Launch `dsh --profile ato-controller` after provisioning the selected
profile, then open a controller session with the private directory as its
workspace. Make the skill and its `scripts/dsh_intent.py` available there and
allow the controller to run the helper with an approved Python 3 interpreter
through `bash` or an operator terminal. Give the helper write access to the
private workspace under the applicable DSH tool policy. Keep the ATO patch,
controller skill and journal outside worker profiles and workspaces.

Source at `e8f7b93a34`: `apps/cli/src/{args,profile-boot,dump-config}.ts`,
`vendor/include/src/patch.ts`, `packages/bundle/base/cordis.patch.yml`,
`packages/skill/skill-filesystem/src/index.ts`,
`packages/credentials/credentials-local/README.md` and
`packages/mcp/mcp-client/src/{index,credentials,templates,transport,tools}.ts`.

## Discover and submit

1. Wait for DSH MCP discovery. Use direct Native tools for the first
   qualification. The bridge publishes `mcp__ato__ato_submit` for raw `ato_submit`
   and passes its advertised input schema through. Inspect the connected server's
   actual tool schemas. Missing or rejected tools require checking the connection,
   grants, active profile and client/provider handling before a mutation.
2. Call `mcp__ato__ato_repositories({})` and use an allowed alias as both `repo`
   and `spec.repo`. Call `mcp__ato__ato_validate` with the inline spec from the
   agreed task. Inspect `data.valid`, the base commit, worker kind, sandbox and
   execution policy before preparing `mcp__ato__ato_submit`. Existing
   [example arguments](../templates/controller-calls.example.json) cover
   standalone and parent submissions. Use `worker_contract.agent.kind: codex`
   for the initial standalone exercise and omit legacy timeouts.
3. For a parent include `children`, sibling `depends_on` and `max_parallel`.
   The Observer policy covers each child, configured reviewer and final check. On a cluster discover
   placement through `mcp__ato__ato_nodes`. Use a full base commit present on
   all selected nodes, `execution_node_id` on each child, and the parent's
   `integration_node_id` and `final_node_id`. A standalone cluster request uses
   the top-level `node` field on validate/submit. Parent placement is in `spec`.
4. Save each new control mutation using the steps below and call its discovered
   DSH tool with the saved `arguments`. Treat successful admission as queued
   or pending dispatch. Follow the returned task ID with fresh status.

The ATO [controller contract](controller.md) defines the response envelope. DSH
Native tool output renders MCP text, and the bridge projects MCP `isError` as a
tool error with the upstream text. Parse the ATO `{schema_version, ok, data,
error}` object from the visible result. Use `structuredContent` when exposed by
the client. A truncated or unparseable mutation reply leaves delivery unknown.

## Persist the intent before a write

The helper uses a local SQLite store at an explicit path, for example
`$HOME/.local/share/ato-controller/intents.sqlite3`. The directory must be owned
by the controller user and mode `0700`. Keep the database and its SQLite side
files together on a local filesystem. The helper commits the exact arguments
and key in a synchronous transaction before returning them. It makes no network
calls. On helper failure keep the write pending until the intent can be recovered
or durably saved. An existing controller store with the same guarantees can
serve the same purpose.

Use the service identity supplied by the operator, including its persistent
store identity. For example, `standalone-demo-01` identifies a specific ATO
store, or use the cluster ID for that cluster. A DSH `serverName`, an endpoint
URL or a stdio process PID alone can be reused by another store. Use the ATO
principal's actual name, such as `coordinator`. Keep the binding to the actual
service and principal available on restart. Use the same store path on every
controller restart.

For a new submission, save the validated inline arguments without `request_id`
as private `submit-args.json`. Add any applicable top-level `node` before
preparing a cluster standalone submission. Use the full absolute paths in a
DSH `bash` call or in the controller operator's terminal.

```sh
intent_script="$HOME/.local/share/ato-controller/dsh/skills/ato/scripts/dsh_intent.py"
intent_db="$HOME/.local/share/ato-controller/intents.sqlite3"
python3 "$intent_script" --store "$intent_db" \
  prepare standalone-demo-01 coordinator submit \
  < "$HOME/.local/share/ato-controller/submit-args.json"
```

1. `prepare SERVICE PRINCIPAL OPERATION` reads a JSON object on stdin and returns
   `request_id` and `arguments` with the new key included. Use `submit`, `stop`,
   `resume` or `resolve` as applicable. A separately authorized STOP or resume
   gets its own key and its own exact argument object, including `task_id`.
   Send the saved `arguments` directly to `mcp__ato__ato_<operation>`. Preserve
   omitted fields, JSON types and any `child_task_id` selector.
2. After the call use `record KEY` with the canonical ATO reply JSON on stdin.
   The helper retains the outcome, error code and known `data.task_id` or
   `error.task_id`. Use JSON `null` for unknown delivery. Keep temporary
   input/reply files in the private workspace. If the process exits before recording the response,
   `prepared` is treated as potentially sent on restart.
3. On restart use `list` with the same `--store` to find existing keys, outcomes
   and task IDs. Read `show KEY` to recover the exact saved arguments. If the
   shell output truncates a large argument object, direct `show` to a file in
   the private workspace and read the full object before calling MCP.

With the paths above set, replace the illustrative `intent_key` with the saved
key. Set the paths again when using a new DSH shell tool call.

```sh
python3 "$intent_script" --store "$intent_db" list
intent_key='submit-00000000000000000000000000000000'
python3 "$intent_script" --store "$intent_db" show "$intent_key"
```

Record the reply when present, or pipe `null` when delivery is unknown.

```sh
python3 "$intent_script" --store "$intent_db" record "$intent_key" \
  < "$HOME/.local/share/ato-controller/reply.json"
# Unknown delivery
printf '%s\n' null | python3 "$intent_script" --store "$intent_db" record "$intent_key"
```

## Reconnect and follow the task

For `prepared` or `unknown` after interruption, mark delivery unknown with
`record KEY` and `null`. Reconnect to the same persistent service and principal,
rediscover, then replay the same operation with the saved `arguments`, including
the original `request_id`. A successful replay can be a historical receipt.
Record it and read fresh status. If local schema validation rejects the original
payload, preserve it and use authorized host reconciliation.

`REQUEST_UNRESOLVED` requires host inspection of the original journal,
task/run/worktree and process evidence. Preserve the saved intent and report the
service, principal, key and known task ID to the operator. Query fresh status
and trace by the known ID. `NOT_FOUND` can occur before a reserved task ID is
persisted. For `IDEMPOTENCY_CONFLICT`, check the saved operation and arguments
against the intended call and refer the conflict to the host if they match.
Keep the original key and service binding during reconciliation. A CLI submit
would create a separate operation. See the [host recovery contract](controller.md#durable-intent-and-recovery).

- Use `ato_status` with `check_history:true`, `ato_diff`, `ato_reviews` and
  `ato_trace` (with the DSH prefix) to report the task ID, current state, diff
  and independent check evidence. A parent admission, a child passing and a
  parent completing are distinct milestones. Follow child pages with
  `ato_list({"parent_task_id": ID})` and inspect `final_acceptance` on the parent.
- For a parent, use `ato_evidence` on the current final verifier ID with
  `section: "manifest"` and `section: "execution"` with `check_history:true` for
  execution. Match the current generation, run, manifest/input digest and
  integrated artifact commit with the parent product. Inspect final verifier
  checks, configured review and any required product-bound human acceptance.
  Report completion when fresh parent status is `completed` and the current
  final verifier has passed with the matching evidence.
- Send an authorized `ato_stop` to the parent ID. After the receipt, check the
  parent's `stop_requested` and fresh status, then read execution evidence for
  launched children and the final verifier to confirm cleanup. Escalate an
  unknown execution state or `CLEANUP_BLOCKED`. For pending input, use the
  question's owning task ID and inbox `request_id` (`question_id` for the human
  answer). The authorized human channel records answers and product-bound
  acceptance. Recheck the inbox before a separate authorized `ato_resume`.
- Poll during the active controller session. After disconnect or a later
  session start, use the stored task ID and a fresh status query to continue.

## Receive parent exceptions in the controller session

For Go ATO, register the exact existing DSH root conversation under its dedicated
ATO principal in the local server config or cluster controller config. The
principal needs `read`, `control`, and the existing repository grants. Set
`dsh_session_id` alongside `token_env`, using the conversation's native ID, for
example `session-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa`. Standard DSH Web sessions
use `session-<UUID>`. Obtain the ID from that conversation's trusted Host view
or URL. Use a private controller Host/profile serving only that controller
conversation. Give only that conversation's connector the principal credential
(or its private stdio command with the configured principal). ATO verifies the
authenticated MCP principal against the operator's registration and the immutable
submission origin. The DSH MCP client sends tool arguments and ordinary MCP
connection metadata. It supplies no independently authenticated native session ID.
Sharing the connector or credential across conversations defeats that boundary.

Load the updated ATO server config before submitting the parent. A cluster
registration is part of the controller policy and uses the existing
`ato cluster configure` procedure. Keep the same registered identity and
persistent ATO service across reconnects. Replacing the registration does not
move old notices to the new conversation. A parent submitted without a session
registration still has its own authorized status and human-question inbox.

Call `mcp__ato__ato_status({"task_id":"<parent-id>"})` and read
`data.parent_exception_inbox` in the text envelope. `available` means the parent
authority durably recorded the exception. Use the parent ID and notice `id` as
the dedupe key, and act on rows with `current: true` after checking the current
task status and human-question inbox. Old generations, changed runs and stopped
parents remain in history with `current: false`. Read and reconnect operations
leave notice IDs stable. A successful poll carries the notice IDs, while ATO
keeps no read acknowledgement and records no native DSH queue receipt. The
authority serving status applies `notifications_enabled` and repository mutes.

In the DSH Web Automation tasks UI, create a recurring reminder with
**Current linked conversation** pointing to this exact session. In its
instruction, include the saved parent ID and ask the session to call `ato_status`,
report newly seen current notice IDs, and retain those IDs for dedupe. Treat a
failed status call as an outage and poll again after reconnect. The reminder may
be paused or removed when the parent reaches a terminal state. Keep polling
manually from the original session in profiles without Host Schedule.

DSH 0.2.2-rc.2 has native prompt admission. The SDK's `session/prompt` returns
`messageId` over the SDK runtime's own stdio connection. Web Host exposes its own
authorized `prompt` API and can place an existing-session scheduled reminder in
the conversation inbox after Host restart. The ATO connector is a DSH MCP
client-to-ATO-server connection, with no access to either native prompt surface.
The reminder runs inside DSH and pulls from ATO. Interface references in the
shipped package are `dsh-sdk-protocol/README.md`, `dsh-mcp-client/lib/types/tools.js`,
`docs/subsystems/session.md`, and `docs/user/guide/schedule.md`.

## Recovery exercise after authorization

1. In an authorized disposable repository, validate and submit one minimal
   Codex change with a unique marker and an independent command that checks the
   marker's contents. Retain the saved request and the pre-submit task listing.
2. Suppress the first submit reply before it is recorded by the controller.
   Use a separate authorized read client to observe admission, then close the
   controller session with the journal entry still `prepared` or `unknown`.
   Record how the reply was withheld. Discarding the reply exercises the same
   controller state as an interrupted response.
3. Reopen the controller under the same profile, store and principal. Load the
   saved key and exact arguments, replay and record the task ID. Compare it with
   the independent admission observation. Page through tasks and inspect the
   trace to confirm one new task ID and one admission for the exercise.
4. Read fresh status, bounded diff and independent checks. Retain the task ID,
   actual marker diff, check results and replay outcome as evidence. In a
   separate recovery case, route any `REQUEST_UNRESOLVED` to the host with the
   original request details and verify the controller retains the intent.
