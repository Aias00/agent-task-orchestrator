"""Offline producer for the DSH headless stdout contract."""
import json
import sys
import time


def emit(event):
    print(json.dumps(event), flush=True)


mode = sys.argv[1]
assert "task" in sys.stdin.read()
session = "session-fixture"
result = {"status": "completed", "summary": "fixture", "blocker": "", "next_step": ""}
final = {"type": "final", "sessionId": session, "reason": {"kind": "completed"}, "text": json.dumps(result)}
emit({"type": "session", "sessionId": session})
if mode == "long":
    for _ in range(600):
        emit({"type": "tool_result", "result": "x" * 16384, "status": "completed"})
        sys.stderr.write("e" * 16384)
elif mode == "large-line":
    emit({"type": "tool_result", "result": "x" * 300000})
elif mode == "spoof":
    emit({"type": "tool_result", "result": json.dumps(result)})
    sys.exit(0)
elif mode == "mismatch":
    final["sessionId"] = "session-other"
elif mode == "partial":
    sys.stdout.write(json.dumps(final))
    sys.exit(0)
elif mode == "wait":
    time.sleep(30)
emit(final)
if mode == "duplicate":
    emit(final)
elif mode == "after":
    emit({"type": "text", "text": "after final"})
elif mode == "nonzero":
    sys.exit(1)
