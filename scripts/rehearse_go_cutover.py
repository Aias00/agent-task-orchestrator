#!/usr/bin/env python3
"""Rehearse a Go Node v2 cutover using only disposable local processes and data."""

import argparse
from contextlib import ExitStack, closing
import hashlib
import http.client
import json
import os
from pathlib import Path
import secrets
import signal
import socket
import sqlite3
import subprocess
import sys
import time

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "internal/testfixture/postgres"))
from check_ipc import FixtureCleanupError, fixture_directory, private_postgres

NODES = ("edge-a", "edge-b")
PORT = "55432"  # Only the name of a Unix socket in the private fixture.


def run(argv, env, *, cwd=None, stdin=None, check=True):
    return subprocess.run(argv, env=env, cwd=cwd, input=stdin, text=True,
                          capture_output=True, timeout=45, check=check)


def result(response, error=None):
    doc = json.loads(response.stdout)
    if error:
        assert response.returncode != 0 and doc["error"]["code"] == error, doc
    else:
        assert response.returncode == 0 and doc["ok"], doc
    return doc["data"]


def fixture_env(root, name):
    paths = {key: root / name / leaf for key, leaf in (
        ("HOME", "home"), ("ATO_HOME", "ato"), ("CODEX_HOME", "codex"), ("TMPDIR", "tmp"))}
    for path in paths.values():
        path.mkdir(parents=True, mode=0o700)
    env = {key: str(path) for key, path in paths.items()}
    env.update(PATH="/usr/bin:/bin", LC_ALL="C", GIT_CONFIG_NOSYSTEM="1",
               GIT_CONFIG_GLOBAL=os.devnull, GIT_TERMINAL_PROMPT="0",
               PYTHONDONTWRITEBYTECODE="1")
    return env


def write_json(path, doc):
    path.write_text(json.dumps(doc), encoding="utf-8")
    return path


def git(env, repo, *args):
    return run(["/usr/bin/git", "-C", repo, *args], env).stdout.strip()


def worker(objective, files):
    # Verifies file contents in the host's task checkout, separately from the
    # synthetic provider's declared completion.
    check = "import json,sys; from pathlib import Path; files=json.loads(sys.argv[1]); " \
            "assert all(Path(p).read_text() == v + '\\n' for p,v in files.items())"
    command = [sys.executable, "-I", "-c", check, json.dumps(files)]
    return {
        "objective": objective, "scope": "Only the synthetic checkout.", "authorization": "Fixture edits and checks only.",
        "agent": {"kind": "codex"}, "sandbox": "workspace-write",
        "permissions": {"network_access": False, "writable_roots": []},
        "acceptance": [{"id": "content", "kind": "command", "description": "Verify fixture files.", "checks": [command]}],
    }


def make_provider(env, node):
    stub = Path(env["HOME"]) / ".local/share/ctask-agent-clis/node_modules/.bin/codex"
    stub.parent.mkdir(parents=True, mode=0o700)
    upstream = 'test "$(cat edge-a.txt)" = edge-a' if node == NODES[1] else ":"
    stub.write_text(f"""#!/bin/sh
set -eu
test "$1" = exec
cat >/dev/null
while test "$1" != -o; do shift; done
{upstream}
printf '%s\n' '{node}' > '{node}.txt'
printf '%s\n' '{{"status":"completed","summary":"Synthetic file written.","blocker":"","next_step":""}}' > "$2"
""", encoding="utf-8")
    stub.chmod(0o700)


def request(port, path, token, body=None):
    client = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
    try:
        client.request("GET" if body is None else "POST", path,
                       None if body is None else json.dumps(body),
                       {"Authorization": "Bearer " + token, "Content-Type": "application/json"})
        reply = client.getresponse()
        raw = reply.read()
        return reply.status, json.loads(raw) if reply.getheader("Content-Type", "").startswith("application/json") else None
    finally:
        client.close()


def eventually(read, ready, label, timeout=40):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        try:
            last = read()
        except OSError:
            time.sleep(0.2)
            continue
        if ready(last):
            return last
        time.sleep(0.2)
    raise RuntimeError(f"{label} did not become ready: {last}")


def start(stack, root, name, argv, env):
    log = stack.enter_context((root / f"{name}.log").open("w+"))
    process = subprocess.Popen(argv, env=env, cwd=root, stdin=subprocess.DEVNULL, stdout=log, stderr=log)

    def stop():
        stopping = process.poll() is None
        if stopping:
            process.terminate()
            try:
                process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=5)
                raise
        if process.returncode and not (stopping and process.returncode == -signal.SIGTERM):
            log.seek(0)
            raise RuntimeError(f"{name} exited {process.returncode}: {log.read(8192)}")
    stack.callback(stop)
    return process


def legacy_ids(node):
    number = NODES.index(node) + 1
    return tuple(f"{kind}-{number:032x}" for kind in ("task", "command", "run"))


def seed_python_journal(binary, env, node):
    # Keep the v1 identity and a completed command from the Python journal API.
    path = Path(env["ATO_HOME"]) / "v2/cluster-node"
    source = """
import sys
from ato.cluster.journal import NodeJournal
from ato.request_journal import Journal
from ato.store import Store
from ato.workflows.store import WorkflowStore
path, node, task, command, run = sys.argv[1:]
store = Store()
WorkflowStore(store.db_file)
Journal.for_task_db(store.db_file)
journal = NodeJournal(path)
journal.bind("cutover", node)
intent = {"command_id": command, "task_id": task, "digest": "a" * 64, "version": 1, "kind": "submit"}
journal.reserve(intent, 1)
journal.prepared(command, run)
journal.finish(command, {"run_id": run})
print(journal.instance_id)
"""
    instance = run([sys.executable, "-c", source, path, node, *legacy_ids(node)],
                   env, cwd=ROOT).stdout.strip()
    result(run([binary, "system", "initialize", "--target", "node", "--confirm"], env))
    write_json(path.parent / "settings.json", {"notifications_enabled": False})
    return instance


def check_journal_receipt(env, node):
    db = Path(env["ATO_HOME"]) / "v2/cluster-node/node-journal.db"
    task, command, run_id = legacy_ids(node)
    with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as connection:
        row = connection.execute("SELECT state,run_id,result FROM commands WHERE id=? AND task_id=?",
                                 (command, task)).fetchone()
    assert row and row[:2] == ("recorded", run_id) and json.loads(row[2]) == {"run_id": run_id}, row


def host_check(env, member):
    db = Path(env["ATO_HOME"]) / "v2/ato.db"
    with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as connection:
        rows = connection.execute("SELECT state, receipt_id FROM checks WHERE task_id=? AND run_id=? AND criterion_id='content'",
                                  (member["task_id"], member["run_id"])).fetchall()
    assert len(rows) == 1 and rows[0][0] == "passed" and rows[0][1], rows
    return rows[0][1]


def member_witness(env, member, checkpoint, node_runtime=None):
    task, run_id = member["task_id"], member["run_id"]
    state = Path(env["ATO_HOME"]) / "v2"
    db = state / "ato.db"
    with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as connection:
        connection.row_factory = sqlite3.Row
        checks = connection.execute(
            "SELECT id,attempt,state,receipt_id,product_id FROM checks WHERE task_id=? AND run_id=? AND criterion_id='content'",
            (task, run_id)).fetchall()
        run = connection.execute("SELECT phase,outcome,error_code AS error,pid,pid_identity AS birth "
                                 "FROM runs WHERE task_id=? AND id=?", (task, run_id)).fetchone()
        row = connection.execute("SELECT active_run_id,product_json FROM tasks WHERE id=?", (task,)).fetchone()
        product = json.loads(row["product_json"] or "null") if row else None
        events = connection.execute(
            "SELECT id,kind,detail_json FROM events WHERE task_id=? AND "
            "((kind='dependency_manifest' AND run_id IS NULL) OR (kind='checks_finished' AND run_id=?)) ORDER BY id",
            (task, run_id)).fetchall()
    commands = []
    if node_runtime is not None:
        journal = state / "cluster-node/node-journal.db"
        with closing(sqlite3.connect(journal.as_uri() + "?mode=ro", uri=True)) as connection:
            commands = [{"command_id": command, "state": status, "run_id": bound_run,
                         "receipt": json.loads(receipt or "null")}
                        for command, status, bound_run, receipt in connection.execute(
                            "SELECT id,state,run_id,result FROM commands WHERE task_id=? ORDER BY id", (task,))]
    admission = []
    verification = []
    for event_id, kind, detail in events:
        values = json.loads(detail)
        if kind == "dependency_manifest":
            admission.append({"event_id": event_id, "generation": values["generation"], "sha256": values["input_digest"],
                              "parent_task_id": values["parent_task_id"], "child_key": values["child_name"]})
        else:
            verification.append({"event_id": event_id, "binding": values["check_binding"], "passed": values["passed"],
                                 "attempt": values["attempt"], "dispatch_id": values["dispatch_id"],
                                 "check_row_ids": values["check_row_ids"], "product_id": values["product_id"]})
    return {"task_id": task, "run_id": run_id, "generation": member["generation"], "node": member["execution_node_id"],
            "child_key": member["child_key"], "parent_task_id": member["parent_task_id"],
            "node_runtime": node_runtime, "state": checkpoint["state"], "error": checkpoint["error"],
            "checkpoint_run_id": checkpoint["run_id"], "checkpoint_generation": checkpoint["generation"],
            "observed_product_id": checkpoint.get("observed_product_id"),
            "artifact": checkpoint["artifact"]["product_id"] if checkpoint["artifact"] else None,
            "active_run_id": row["active_run_id"] if row else None, "commands": commands,
            "product": {key: product.get(key) for key in ("product_id", "run_id", "checks_sha256")} if product else None,
            "run": dict(run) if run else None, "checks": [dict(row) for row in checks],
            "admission": admission, "verification": verification}


def verify_member(witness):
    assert witness["state"] == "passed" and witness["error"] is None, witness
    assert witness["run"]["phase"] == "settled" and witness["run"]["outcome"] == "completed", witness
    assert witness["run"]["pid"] > 0 and witness["run"]["birth"], witness
    check, = witness["checks"]
    verification, = witness["verification"]
    admission, = witness["admission"]
    product = witness["product"]
    run_id = witness["run_id"]
    assert run_id == witness["checkpoint_run_id"] == witness["active_run_id"] == product["run_id"], witness
    assert check["state"] == "passed" and check["receipt_id"] and check["attempt"] == verification["attempt"], witness
    assert 0 < admission["event_id"] < verification["dispatch_id"] < verification["event_id"], witness
    assert check["id"] in verification["check_row_ids"] and verification["passed"], witness
    assert check["product_id"] == verification["product_id"] == witness["artifact"], witness
    assert product["product_id"] == witness["artifact"] == witness["observed_product_id"], witness
    receipt_digest = hashlib.sha256(json.dumps([check["receipt_id"]]).encode()).hexdigest()
    assert product["checks_sha256"] == receipt_digest, witness
    assert admission["parent_task_id"] == witness["parent_task_id"] and admission["child_key"] == witness["child_key"], witness
    assert admission["generation"] == witness["generation"] == verification["binding"]["generation"], witness
    assert witness["checkpoint_generation"] == witness["generation"], witness
    if witness["node_runtime"] is not None:
        command, = witness["commands"]
        assert command["state"] == "recorded" and command["run_id"] == run_id == command["receipt"]["run_id"], witness
        assert verification["binding"]["node"] == {"Cluster": "cutover", "Node": witness["node"],
                                                  "Instance": witness["node_runtime"]["instance_id"]}, witness


def local_parent(root, binary, base):
    env = fixture_env(root, "local")
    result(run([binary, "system", "initialize", "--target", "local", "--confirm"], env))
    state = Path(env["ATO_HOME"]) / "v2"
    write_json(state / "settings.json", {"notifications_enabled": False})
    node = NODES[0]
    make_provider(env, node)
    repo = root / f"{node}-repo"
    contract = worker("Create the local fixture file.", {f"{node}.txt": node})
    spec = write_json(root / "local-parent.json", {"schema_version": 1, "repo": str(repo), "base_ref": base,
                      "worker_contract": contract, "max_parallel": 1, "children": [
                          {"child_key": node, "depends_on": [], "worker_contract": contract}]})
    args = ["--repo", repo, "--spec", spec]
    preview = result(run([binary, "project", "validate", *args], env))
    submit = [binary, "run", *args, "--request-id", "local-parent"]
    receipt = result(run(submit, env))
    assert preview["role"] == "parent" and result(run(submit, env)) == receipt

    def checkpoint():
        db = state / "ato-workflows.db"
        with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as connection:
            return connection.execute("SELECT status,spec_digest,state_json FROM workflows WHERE id=?",
                                      (receipt["task_id"],)).fetchone()

    with ExitStack() as scheduler:
        start(scheduler, root, "local-parent-scheduler", [binary, "system", "parent-scheduler"], env)
        terminal, digest, state_json = eventually(checkpoint, lambda row: row[0] in {"completed", "blocked", "stopped"},
                                                  "local parent", timeout=45)
    status = result(run([binary, "status", receipt["task_id"], "--check-history"], env))
    members = [*status["children"], status["final_acceptance"]]
    checkpoint_nodes = json.loads(state_json)["nodes"]
    witnesses = [member_witness(env, member, checkpoint_nodes[member["child_key"]]) for member in members]
    if terminal != "completed" or status["status"] != "completed":
        print(json.dumps({"parent_task_id": receipt["task_id"], "members": witnesses}), file=sys.stderr)
    assert terminal == "completed" and status["status"] == "completed" and digest == preview["spec_sha256"], status
    for witness in witnesses:
        verify_member(witness)
    return [host_check(env, member) for member in members], witnesses


def prepare(root, binary, ports):
    env = fixture_env(root, "controller")
    env.update(ATO_CLUSTER_FIXTURE_DSN=f"host={root} port={PORT} dbname=postgres user=fixture sslmode=disable",
               ATO_SERVER_TOKEN_FIXTURE=secrets.token_hex(24))
    options = {"cluster_id": "cutover", "dsn_env": "ATO_CLUSTER_FIXTURE_DSN"}
    control = {**options, "allowed_hosts": [f"127.0.0.1:{ports[-1]}"], "stdio_principal": "fixture",
               "nodes": {}, "principals": {"fixture": {"token_env": "ATO_SERVER_TOKEN_FIXTURE",
                   "grants": {node: ["demo"] for node in NODES}, "scopes": ["read", "control", "maintain"]}}}
    host_envs, instances = {}, {}
    for node, port in zip(NODES, ports[:-1], strict=True):
        node_env = host_envs[node] = fixture_env(root, node)
        token_env = "ATO_CLUSTER_" + node.upper().replace("-", "_")
        env[token_env] = node_env[token_env] = secrets.token_hex(24)
        node_env["ATO_CLUSTER_FIXTURE_DSN"] = env["ATO_CLUSTER_FIXTURE_DSN"]
        control["nodes"][node] = {"url": f"http://127.0.0.1:{port}", "token_env": token_env,
                                  "repositories": ["demo"], "capacity": 1, "allow_http": True}
        repo = root / f"{node}-repo"
        if node == NODES[0]:
            repo.mkdir()
            git(node_env, repo, "init", "-q")
            git(node_env, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                "commit", "--allow-empty", "-qm", "base")
            base = git(node_env, repo, "rev-parse", "HEAD")
        else:
            run(["/usr/bin/git", "clone", "-q", "--no-local", root / f"{NODES[0]}-repo", repo], node_env)
        make_provider(node_env, node)
        instances[node] = seed_python_journal(binary, node_env, node)
        write_json(root / f"{node}.json", {**options, "node_id": node, "token_env": token_env, "capacity": 1,
                    "repositories": {"demo": str(repo)}, "allowed_hosts": [f"127.0.0.1:{port}"]})
    config = write_json(root / "controller.json", control)
    return env, host_envs, instances, config, base


def python_schema(config, env, instances):
    # Use the existing Python schema and policy codec without an online Python
    # service or an optional psycopg installation. psql executes this SQL later.
    source = """
import sys
from ato.cluster import SCHEMA_VERSION
from ato.cluster.config import ClusterConfig, NodeConfig
from ato.cluster.store import DDL, COLLABORATION_DDL, RUNTIME_DDL, packed, policy_document
from ato.cluster.workflow_store import DDL as WORKFLOW_DDL
config = ClusterConfig.load(sys.argv[1])
def lit(text):
    return "'" + str(text).replace("'", "''") + "'"
print("BEGIN;")
print(DDL, COLLABORATION_DDL, RUNTIME_DDL, WORKFLOW_DDL)
print("INSERT INTO ato_cluster.meta (version, cluster_id, policy_sha256, policy, draining) VALUES "
      f"({SCHEMA_VERSION},{lit(config.cluster_id)},{lit(config.policy_sha256)},{lit(packed(policy_document(config.policy)))},true);")
for node, instance, path in zip(sys.argv[2::3], sys.argv[3::3], sys.argv[4::3], strict=True):
    cfg = NodeConfig.load(path)
    binding = {k: {"root": r.root, "key": r.key} for k, r in cfg.repositories.items()}
    repos, capabilities = packed(["demo"]), packed({"protocol": 1})
    print("INSERT INTO ato_cluster.nodes (node_id,capacity,repositories,instance_id,binding,heartbeat,capabilities) VALUES "
          f"({lit(node)},1,{lit(repos)},{lit(instance)},{lit(packed(binding))},clock_timestamp(),{lit(capabilities)});")
print("COMMIT;")
"""
    args = [value for node in NODES for value in (node, instances[node], config.parent / f"{node}.json")]
    return run([sys.executable, "-c", source, config, *args], env, cwd=ROOT).stdout


def rehearse(root, binary, previous, pg_bin, prepare_only):
    # Probe the worker's socket policy before starting PostgreSQL or child roles.
    ports = [37800, 37801, 37802]
    if not prepare_only:
        with ExitStack() as sockets:
            listeners = [sockets.enter_context(socket.socket()) for _ in range(3)]
            for listener in listeners:
                listener.bind(("127.0.0.1", 0))
            ports = [listener.getsockname()[1] for listener in listeners]
        with socket.socket(socket.AF_UNIX) as probe:
            probe.bind(str(root / "probe"))
        (root / "probe").unlink()
    env, node_envs, instances, config, base = prepare(root, binary, ports)
    for node, node_env in node_envs.items():
        check_journal_receipt(node_env, node)
    schema = python_schema(config, env, instances)
    if prepare_only:
        checks, witnesses = local_parent(root, binary, base)
        return {"fixture": "prepared", "python_schema": 5, "node_journals": list(instances),
                "local_parent": "completed", "host_check_receipts": checks, "members": witnesses}

    def pg(command, *args, stdin=None):
        return run([pg_bin / command, *args], env, cwd=root, stdin=stdin).stdout

    def sql(statement):
        return pg("psql", "-XAt", "-v", "ON_ERROR_STOP=1", "-h", root, "-p", PORT, "-U", "fixture",
                  "-d", "postgres", stdin=statement).strip()

    def cli(ato, action, *args, error=None):
        return result(run([ato, "cluster", action, "--config", config, *args], env, check=error is None), error)

    def nodes(stack, ato, phase):
        runtimes = {}
        for node, port in zip(NODES, ports[:-1], strict=True):
            node_env = node_envs[node]
            stack.callback(lambda env=node_env: result(run([ato, "system", "observer-stop"], env)))
            proc = start(stack, root, f"{phase}-{node}", [ato, "node", "serve", "--config", root / f"{node}.json",
                         "--port", str(port)], node_env)
            wire = {"protocol": 2, "cluster_id": "cutover", "node_id": node, "instance_id": instances[node],
                    "operation": "health", "arguments": {}}
            token = env["ATO_CLUSTER_" + node.upper().replace("-", "_")]
            def health():
                if proc.poll() is not None:
                    raise RuntimeError(f"{node} exited before publishing health")
                return request(port, "/node/v2/rpc", token, wire)
            _, response = eventually(health, lambda pair: pair[0] == 200, node)
            assert response["ok"] and response["protocol"] == 2 and response["instance_id"] == instances[node], response
            process = response["data"]["Runtime"]["Process"]
            assert process["PID"] == proc.pid and process["Birth"], response
            runtimes[node] = {"pid": process["PID"], "birth": process["Birth"], "instance_id": instances[node]}
            assert request(port, "/node/v1/rpc", token, wire)[0] == 404
            assert request(port, "/node/v2/rpc", token, {**wire, "protocol": 1})[1]["error"]["code"] == "UNSUPPORTED_VERSION"
            assert request(port, "/node/v2/rpc", token, {**wire, "instance_id": "other"})[1]["error"]["code"] == "NODE_IDENTITY_MISMATCH"
        assert sql("SELECT count(*) FROM ato_cluster.nodes WHERE capabilities->>'protocol'='2'"
                   " AND heartbeat > clock_timestamp()-interval '20 seconds';") == "2"
        inventory = cli(ato, "nodes")["nodes"]
        assert {row["node_id"] for row in inventory if row["ready"]} == set(NODES), inventory
        return runtimes

    def rollback_check(ato, error=None):
        return cli(ato, "rollback-check", "--target-schema", "5", "--confirm", error=error)

    def controller(stack, ato, phase):
        port = ports[-1]
        start(stack, root, f"{phase}-api", [ato, "cluster", "serve", "--config", config, "--port", str(port)], env)
        eventually(lambda: request(port, "/health", env["ATO_SERVER_TOKEN_FIXTURE"]),
                   lambda pair: pair[0] == 200 and pair[1]["ok"], f"{phase} controller HTTP")

    data = root / "pg"
    with private_postgres(data, pg_bin, env, "fixture", PORT):
        sql(schema)
        assert sql("SELECT count(*) FROM ato_cluster.nodes WHERE capabilities->>'protocol'='1';") == "2"
        cli(binary, "migrate", "--confirm")
        assert rollback_check(binary)["Status"] == "pg_preflight_passed"

        # First stage the candidate, then actually restart the previous Go binary
        # against the same authority and journals before any new task admission.
        with ExitStack() as roles:
            nodes(roles, binary, "first")
            controller(roles, binary, "first")
        with ExitStack() as roles:
            nodes(roles, previous, "backout")
            controller(roles, previous, "backout")
            assert rollback_check(previous)["Status"] == "pg_preflight_passed"

        files = {f"{node}.txt": node for node in NODES}
        spec = write_json(root / "parent.json", {"schema_version": 1, "repo": "demo", "base_ref": base,
            "worker_contract": worker("Check the integrated fixture files.", files), "max_parallel": 1,
            "integration_node_id": NODES[0], "final_node_id": NODES[1], "children": [
                {"child_key": node, "execution_node_id": node, "depends_on": list(NODES[:index]),
                 "worker_contract": worker(f"Create {node}.txt.", {f"{node}.txt": node})}
                for index, node in enumerate(NODES)]})
        submit = ("--repo", "demo", "--spec", spec, "--request-id", "cutover-parent")
        with ExitStack() as roles:
            runtimes = nodes(roles, binary, "forward")
            controller(roles, binary, "forward")
            preview = cli(binary, "validate", "--repo", "demo", "--spec", spec)
            assert preview["valid"] and preview["role"] == "parent" and preview["base_commit"] == base
            cli(binary, "submit", *submit, error="RUNTIME_DRAINING")
            cli(binary, "runtime-drain", "--mode", "open", "--request-id", "cutover-open")
            receipt = cli(binary, "submit", *submit)
            task = receipt["task_id"]
            start(roles, root, "scheduler", [binary, "cluster", "scheduler", "--config", config], env)
            eventually(lambda: sql("SELECT state->>'status' FROM ato_cluster.workflows;"),
                       lambda state: state in {"completed", "blocked", "stopped"}, "cluster parent", 90)
            status = cli(binary, "status", "--task-id", task)
            checkpoint = json.loads(sql("SELECT state FROM ato_cluster.workflows;"))
            final = status["final_acceptance"]
            members = [*status["children"], final]
            witnesses = [member_witness(node_envs[member["execution_node_id"]], member,
                                        checkpoint["nodes"][member["child_key"]], runtimes[member["execution_node_id"]])
                         for member in members]
            if status["status"] != "completed":
                print(json.dumps({"parent_task_id": task, "members": witnesses}), file=sys.stderr)
            assert status["status"] == "completed", status
            assert {child["execution_node_id"] for child in status["children"]} == set(NODES), status
            assert final["execution_node_id"] == NODES[1] and final["run_id"], final
            check_receipts = {member["task_id"]: host_check(node_envs[member["execution_node_id"]], member)
                              for member in members}
            for witness in witnesses:
                verify_member(witness)
            cli(binary, "runtime-drain", "--mode", "drain", "--request-id", "cutover-drain")
            eventually(lambda: sql("SELECT count(*) FROM ato_cluster.workflows WHERE lease_until > clock_timestamp();"),
                       lambda count: count == "0", "parent lease release")
        assert cli(binary, "submit", *submit) == receipt
        rollback_check(binary, "RUNTIME_HANDOVER_INCOMPATIBLE")
        for node, node_env in node_envs.items():
            check_journal_receipt(node_env, node)
    return {"cutover": "passed", "node_protocol": 2, "node_instances_preserved": 2,
                      "previous_go_backout": "passed", "python_rollback_after_parent": "denied",
                      "parent_task_id": task, "host_check_receipts": check_receipts, "members": witnesses}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--ato", type=Path, required=True, help="trusted candidate Go binary")
    parser.add_argument("--previous-ato", type=Path, help="trusted previous Go Node v2 binary")
    parser.add_argument("--pg-bin", type=Path, help="directory with local PostgreSQL tools")
    parser.add_argument("--prepare-only", action="store_true",
                        help="prepare offline fixtures and verify the local parent without opening sockets")
    args = parser.parse_args()
    if not __debug__:
        parser.error("run without Python optimization so that assertions execute")
    if not args.prepare_only and (args.previous_ato is None or args.pg_bin is None):
        parser.error("--previous-ato and --pg-bin are required for the process rehearsal")
    if args.previous_ato and args.ato.samefile(args.previous_ato):
        parser.error("use distinct candidate and previous executables")

    def terminate(signum, _frame):
        raise SystemExit(128 + signum)

    signal.signal(signal.SIGTERM, terminate)
    try:
        with fixture_directory("ato-v2-", Path("/tmp").resolve()) as tmp:
            report = rehearse(tmp, args.ato.resolve(strict=True),
                              args.previous_ato.resolve(strict=True) if args.previous_ato else None,
                              args.pg_bin.resolve(strict=True) if args.pg_bin else None, args.prepare_only)
    except FixtureCleanupError as exc:
        print(exc, file=sys.stderr)
        return 1
    except subprocess.CalledProcessError as exc:
        print(exc.stdout, exc.stderr, file=sys.stderr)
        return 1
    except PermissionError as exc:
        print(f"Cutover fixture needs private loopback and Unix sockets: {exc}", file=sys.stderr)
        return 1
    print(json.dumps(report))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
