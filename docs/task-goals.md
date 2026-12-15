# Follow an original task goal

Use an existing local task or workflow as the anchor. Its frozen objective and
acceptance criteria stay in scope when related tasks use different wording,
implementations, or criterion IDs.

## Link and inspect tasks

Copy the task IDs from `ato list --all`. In this example, the original task
defines the criterion `behavior`, and the rewrite checks it under `regression`.

```sh
original=task-00000000000000000000000000000001
rewrite=task-00000000000000000000000000000002
support=task-00000000000000000000000000000003

ato goal link "$rewrite" --after "$original" --covers behavior=regression
ato goal link "$support" --with "$rewrite"
ato goal show "$support"
ato goal show "$original"
```

`--after` records that the new task continues the previous task. The previous
task stays in the goal and its evidence is shown as stale. `--with` records
an association that preserves the previous task's evidence eligibility. Both
forms can be used across repositories on the same local authority. The linked
task must be standalone. A workflow can be an anchor or a predecessor, and
`show` accepts any of its current member IDs.

Repeat `--covers ORIGINAL_ID=TASK_CRITERION_ID` for each criterion the new
task verifies. The IDs refer to the anchor and the linked task, respectively.
The criterion kinds must agree. A criterion marked `final_only` remains bound
to the workflow final. A link without mappings adds progress and decisions.
Matching objective text, criterion IDs, and check commands carry no mapping.
Repeating an identical link returns the saved association. A different explicit
link for the same task is rejected.

Local retry submissions and current `ato supersede` receipts already establish
continuations. They can lead back to the anchor without a goal write. If a
replacement verifies an original criterion, record its mapping with
`ato goal link`. Read the existing lifecycle receipts with
[`ato history`](task-history.md).

## Read the projection

- `anchor_task_id` identifies the visible origin. `tasks` contains current
  ledger progress, run and generation IDs when available, archive visibility,
  and decision references. The `next` operation and task ID identify the
  existing `ato status` or `ato inbox` entry point.
- `criteria` follows the original frozen order. `covered` requires applicable
  passing evidence. A current negative receipt yields `failed`, while
  competing current passes and failures yield `conflict`. A workflow child
  supplies a contribution. Its pass yields `final_pending` until applicable
  final evidence is available. `uncovered` includes missing and stale
  evidence. A stale receipt still carries its available task, run, product,
  and receipt references.
- Checks are tied to their current spec, run, attempt, product, and input
  witness. Human decisions are tied to their current run and product.
  A changed or unavailable checkout can leave a retained receipt visible
  as stale. A current failed check can apply to a witnessed checkout even
  when the failed candidate was never retained as a product.
- A withdrawn or replaced task keeps its evidence for history. Archive changes
  visibility. Goal reads have no delivery verdict and perform no execution,
  acceptance, publication, or scheduling. Read the task or workflow's own
  status for those decisions.
- A local broken link, conflicting origin, or cycle yields an entry in
  `issues` and withholds the anchor and criteria. Mappings pin both frozen
  specs and the recorded anchor. A later change of origin cannot reuse those
  mappings.

## Integrate a read-only view

Use the same response for a brief and the workbench. In Go, a local query
backend can be used through `ports.TaskGoalReader`.

```go
view, err := reader.TaskGoal(ctx, caller, taskID)
```

For example, a local server with the existing REST read grant supports the
following request. Set `ATO_URL` and `ATO_TOKEN` for your configured local
server and principal.

```sh
curl --fail --silent --show-error \
  -H "Authorization: Bearer $ATO_TOKEN" \
  "$ATO_URL/api/v1/tasks/$rewrite/goal"
```

The signed-in workbench uses the corresponding
`GET /workbench/api/v1/tasks/{task_id}/goal` path. Both routes return the usual
ATO envelope with a `TaskGoalView` in `data`. The caller must be able to read
the selected task. The reader follows only authorized endpoints and omits
inaccessible tasks, relations, and evidence. Origin and coverage describe the
caller-visible graph. Human decision references require the existing decision
read grant. Free-text reasons, input material, prompts, raw commands, paths,
and check output are excluded. Objective and criterion descriptions are
bounded excerpts with sensitive-looking lines omitted.

This view is a single bounded document. A request can return `INPUT_LIMIT`
for a graph over 100 visible tasks, 256 visible relations, 64 original
criteria, or 4,096 evidence rows. There are separate internal traversal and
read limits, and each link accepts up to 32 mappings. Reads use the existing
task and parent ledgers. A legacy ledger without explicit links can still
show a task and its existing lineage. The first link write adds a table
without changing the ledger schema version. Cluster controllers and execution
nodes keep their existing interfaces.
