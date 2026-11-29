"""Local workflow driver. OS-owned leader lock, durable state, restart by serve/observer."""
from __future__ import annotations

import fcntl
import os
from pathlib import Path
import signal
import subprocess
import sys
from threading import Event

from ato import config
from ato.spec import TaskError
from ato.store import Store
from ato.workflows.engine import Engine
from ato.workflows.backend import execution_environment


def recover(db_file, *, child_env=None):
    """Startup hook: no workflow DB means no driver and no new persistent state."""
    path = Path(db_file)
    if path.with_name(path.stem + "-workflows.db").exists():
        start(Store(path), child_env=child_env)


def _open_private(path, mode):
    stream = open(path, mode, opener=lambda name, flags: os.open(name, flags, 0o600))
    try:
        os.fchmod(stream.fileno(), 0o600)
    except OSError:
        stream.close()
        raise
    return stream


def start(tasks, *, child_env=None):
    engine = Engine(tasks)
    with _open_private(engine.store.locks / "driver.lock", "a+") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return
    env = execution_environment(child_env)
    env.update(ATO_HOME=str(config.ato_home()), CODEX_HOME=str(config.codex_home()))
    path = config.ensure_private_dir(Path(tasks.db_file).parent)
    with _open_private(path / "workflows.log", "ab") as log:
        subprocess.Popen([sys.executable, "-m", "ato.workflows.daemon", str(tasks.db_file)],
                         stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT,
                         start_new_session=True, close_fds=True, env=env)


def serve(tasks, *, stop_event=None, poll_seconds=2):
    engine = Engine(tasks)
    with _open_private(engine.store.locks / "driver.lock", "a+") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return
        stop = stop_event or Event()
        if stop_event is None:
            for sig in (signal.SIGINT, signal.SIGTERM):
                signal.signal(sig, lambda *_: stop.set())
        while not stop.is_set():
            before = None
            while not stop.is_set():
                rows = engine.store.list_active(limit=100, before=before)
                for row in rows:
                    if stop.is_set():
                        break
                    try:
                        engine.tick(row["id"], return_status=False)
                    except TaskError as exc:
                        if exc.code != "BUSY":
                            print(f"{row['id']}: {exc.code}", flush=True)
                    except Exception:
                        print(f"{row['id']}: SCHEDULER_ERROR", flush=True)
                if len(rows) < 100:
                    break
                before = rows[-1]["created_at"], rows[-1]["id"]
            stop.wait(poll_seconds)


if __name__ == "__main__":
    serve(Store(Path(sys.argv[1])))
