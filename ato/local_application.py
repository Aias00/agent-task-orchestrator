"""Standalone task writes shared by the host CLI and authorized transports."""
from dataclasses import dataclass

from ato import executor, inbox, product, runtime_control, runtime_recovery
from ato.request_journal import Journal
from ato.spec import new_id, require, result_envelope


@dataclass(frozen=True)
class LocalRequest:
    journal: Journal
    actor: str
    key: str
    origin: str
    arguments: dict

    def perform(self, operation, task_id, prepare, effect):
        return self.journal.perform(
            self.actor, self.key, operation, self.arguments, task_id,
            lambda: result_envelope(data=effect()), prepare=prepare,
        )


def _execution_options(options, worker_environment):
    if worker_environment is None:
        return options
    return {**options, "child_env": worker_environment()}


def submit(store, normalize, *, request=None, worker_environment=None, present=None, **execution):
    task_id = new_id("task") if request else None
    if request:
        execution["task_id"] = task_id
    normalized = None

    def prepare():
        nonlocal normalized, execution
        with store.tx(write=False) as con:
            runtime_control.require_admission(con)
        normalized = normalize()
        execution = _execution_options(execution, worker_environment)
        executor.require_dsh_worker(normalized.document["worker_contract"], env=execution.get("child_env"))

    def effect():
        data = executor.submit_normalized(store, normalized, **execution)
        return present(data) if present else data

    if request:
        return request.perform("submit", task_id, prepare, effect)
    prepare()
    return result_envelope(data=effect())


def control(store, operation, task_id, args, *, request=None, acceptance_note=None,
            status_after_acceptance=False, worker_environment=None, present=None, **execution):
    note = None

    def prepare():
        nonlocal note, execution
        if operation == "resume":
            execution = _execution_options(execution, worker_environment)
            executor.validate_resume(store, task_id, args.get("timeout_seconds"), child_env=execution.get("child_env"))
        elif operation in {"stop", "recover"}:
            store.get_task(task_id)
        elif operation == "accept":
            note = acceptance_note()
            product.validate_acceptance(store.get_task(task_id), note)
        elif operation == "answer":
            store.validate_answer(args["question_id"], task_id, args["answer"])

    def effect():
        if operation == "resume":
            data = executor.resume(
                store, task_id, timeout_seconds=args.get("timeout_seconds"),
                **execution,
            )
        elif operation == "recover":
            data = runtime_recovery.record(store, task_id, actor=request.actor if request else "@local",
                                           **{k: args[k] for k in ("run_id", "recovery_token", "evidence_sha256")})
        elif operation == "stop":
            data = executor.request_stop(store, task_id)
        elif operation == "accept":
            data = inbox.record_acceptance(store, task_id, note_bytes=note if request else acceptance_note())
            if status_after_acceptance:
                data = executor.task_status_view(store, task_id)
        else:
            require(operation == "answer", "USAGE")
            if not request:
                require(store.get_question(args["question_id"])["task_id"] == task_id, "NOT_FOUND")
            data = inbox.record_answer(store, args["question_id"], args["answer"])
        if request:
            store.append_event(task_id, "transport_operation",
                               {"origin": request.origin, "principal": request.actor, "operation": operation})
        return present(data) if present else data

    if request:
        if operation == "recover":
            return request.journal.perform(request.actor, request.key, operation, request.arguments, task_id,
                lambda: result_envelope(data=effect()), prepare=prepare, retry_safe=True)
        return request.perform(operation, task_id, prepare, effect)
    return result_envelope(data=effect())


def material(store, operation, task, args, *, actor, origin, journal=None, protected_env=()):
    from ato import host_git, task_material
    from ato.spec import normalize_repository
    from ato.request_journal import Journal

    require(operation in {"input_add", "input_list"}, "TASK_CONTROL_UNSUPPORTED", task["id"])
    require(task["origin_kind"] != host_git.CLUSTER_ORIGIN
            and not (store.db_file.parent / "cluster-node" / "node-journal.db").exists(),
            "CLUSTER_TASK_CONFIG_REQUIRED", task["id"])
    bound = normalize_repository(task["repo_root"])
    require(task["repo_key"] == bound.key and task["repo_root"] == bound.root, "BINDING_CHANGED", task["id"])
    if operation == "input_list":
        return task_material.read_local(store, args)
    task_material.validate_material(args, protected_env=protected_env)
    return task_material.via_journal(
        journal or Journal.for_task_db(store.db_file), operation, args, actor, task["id"], binding=bound,
        effect=lambda: task_material.add_local(store, task["id"], args, actor=actor, origin=origin))
