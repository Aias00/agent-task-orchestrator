"""Synthetic stdio peer for the Codex 0.171 app-server protocol. No provider."""
import json
import os
import sys

MODE = os.environ["ATO_FIXTURE_NATIVE_MODE"]
THREAD = "fixture-thread"
TURN = "fixture-turn"


def send(value):
    print(json.dumps(value), flush=True)


def reply(request, value):
    send({"id": request["id"], "result": value})


def event(method, **values):
    send({"method": method, "params": {"threadId": THREAD, **values}})


def terminal(status="completed"):
    if status == "completed":
        event("item/completed", turnId=TURN, completedAtMs=1, item={
            "id": "msg", "type": "agentMessage", "phase": "final_answer",
            "text": json.dumps({"status": "completed", "summary": "fixture completed",
                                "blocker": "", "next_step": ""}),
        })
    event("turn/completed", turn={"id": TURN, "status": status, "items": []})


for line in sys.stdin:
    request = json.loads(line)
    method, params = request.get("method"), request.get("params", {})
    if method == "initialize":
        assert params["clientInfo"]["name"] == "ato"
        reply(request, {"codexHome": os.environ["CODEX_HOME"], "platformFamily": "unix",
                        "platformOs": "fixture", "userAgent": "codex/0.171.0"})
    elif method == "thread/start":
        assert params["sandbox"] == "workspace-write" and params["approvalPolicy"] == "never"
        reply(request, {"thread": {"id": THREAD}, "cwd": params["cwd"], "approvalPolicy": "never",
                        "sandbox": {"type": "dangerFullAccess" if MODE == "unsafe" else "workspaceWrite",
                                    "networkAccess": False, "writableRoots": []}})
    elif method == "turn/start":
        assert params["threadId"] == THREAD and params["outputSchema"]["type"] == "object"
        assert params["sandboxPolicy"]["type"] == "workspaceWrite"
        if MODE == "unsupported":
            send({"id": request["id"], "error": {"code": -32601, "message": "fixture"}})
            continue
        reply(request, {"turn": {"id": TURN, "status": "inProgress", "items": []}})
        if MODE == "disconnect":
            break
        if MODE == "late":
            terminal()
        if MODE == "steer":
            usage = {"totalTokens": 6, "inputTokens": 4, "outputTokens": 2, "cachedInputTokens": 1,
                     "reasoningOutputTokens": 0}
            for _ in range(2):
                event("thread/tokenUsage/updated", turnId=TURN, tokenUsage={"total": usage, "last": usage})
    elif method == "turn/steer":
        assert params["threadId"] == THREAD and params["expectedTurnId"] == TURN
        assert params["clientUserMessageId"].startswith("input-")
        if MODE == "steer":
            reply(request, {"turnId": TURN})
        elif MODE == "reject":
            send({"id": request["id"], "error": {"code": -32601, "message": "fixture"}})
        elif MODE == "ack_unknown":
            terminal()
            continue
        else:
            raise AssertionError(method)
        terminal()
    elif method == "turn/interrupt":
        assert params == {"threadId": THREAD, "turnId": TURN}
        reply(request, {})
        if MODE != "interrupt_unknown":
            terminal("interrupted")
    elif method != "initialized":
        raise AssertionError(method)
