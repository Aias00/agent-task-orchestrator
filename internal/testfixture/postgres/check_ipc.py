"""Check IPC admission and track System V segments for a private PostgreSQL fixture."""
from contextlib import ExitStack, contextmanager
import ctypes
import json
import os
from pathlib import Path
import pwd
import shutil
import signal
import subprocess
import sys
import tempfile
import time


def check_ipc():
    if sys.platform != "darwin":
        return
    sandbox = ctypes.CDLL("/usr/lib/libsandbox.1.dylib", use_errno=True)
    check = sandbox.sandbox_check
    check.argtypes = [ctypes.c_int, ctypes.c_char_p, ctypes.c_int]
    check.restype = ctypes.c_int
    # Darwin sandbox_check is variadic. SANDBOX_FILTER_NONE needs no other args.
    decision = check(os.getpid(), b"ipc-sysv-shm", 0)
    if decision < 0:
        error = ctypes.get_errno()
        raise OSError(error, "cannot query ipc-sysv-shm: " + os.strerror(error))
    if decision:
        raise SystemExit("PostgreSQL fixture: macOS sandbox denies ipc-sysv-shm; initdb was not started.")

    limit = int(subprocess.check_output(["/usr/sbin/sysctl", "-n", "kern.sysv.shmmni"], text=True))
    table = subprocess.check_output(["/usr/bin/ipcs", "-m"], text=True, env={**os.environ, "LC_ALL": "C"})
    used = sum(line.split()[:1] == ["m"] for line in table.splitlines())
    if used >= limit:
        raise SystemExit(f"PostgreSQL fixture: all {used}/{limit} System V shared memory slots are occupied; "
                         "inspect ipcs -m -a before retrying.")


def segments():
    """Return id -> (key, creator pid, owner, attachments) from a single kernel snapshot."""
    if sys.platform == "linux":
        lines = Path("/proc/sysvipc/shm").read_text().splitlines()
        rows = [dict(zip(lines[0].split(), line.split(), strict=True)) for line in lines[1:]]
        return {int(r["shmid"]): (int(r["key"]) & 0xffffffff, int(r["cpid"]),
                                  int(r["uid"]), int(r["nattch"])) for r in rows}
    output = subprocess.check_output(["/usr/bin/ipcs", "-m", "-a"], text=True, env={**os.environ, "LC_ALL": "C"})
    own_name = pwd.getpwuid(os.getuid()).pw_name
    result = {}
    for line in output.splitlines():
        fields = line.split()
        if fields[:1] == ["m"]:
            # ipcs on Darwin reports the user name, not the numeric UID.
            uid = os.getuid() if fields[4] == own_name else -1
            result[int(fields[1])] = (int(fields[2], 16), int(fields[10]), uid, int(fields[8]))
    return result


def begin(data):
    check_ipc()
    before = list(segments())
    data.mkdir(mode=0o700)
    return {"before": before, "inode_key": data.stat().st_ino & 0xffffffff, "witness": None}


def observe(data, state):
    """Read PostgreSQL's own PID, absolute directory and IPC key/id from its lock file."""
    try:
        lines = (data / "postmaster.pid").read_text().splitlines()
    except FileNotFoundError:
        return
    if len(lines) < 7 or not lines[6].strip():
        return  # Startup has not published a segment.
    if Path(lines[1]).resolve() != data.resolve():
        raise RuntimeError(f"postmaster.pid does not belong to {data}")
    key, shmid = map(int, lines[6].split())
    pid = int(lines[0])
    if shmid not in state["before"] and pid > 0:
        witness = [shmid, key & 0xffffffff, pid]
        if state["witness"] is not None and state["witness"] != witness:
            raise RuntimeError(f"postmaster identity changed at {data}")
        state["witness"] = witness


def creator_gone(pid):
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return True
    except PermissionError:
        pass
    return False


def finish(data, state):
    before = set(state["before"])
    witness = state["witness"]
    for shmid, row in segments().items():
        key, pid, uid, attached = row
        if shmid in before or (key != state["inode_key"] and not (witness and witness[0] == shmid)):
            continue
        description = f"PGDATA={data} shmid={shmid} key={key:#x} creator={pid} attachments={attached}"
        # An inode-derived key alone is not proof. Keys can collide across volumes.
        if witness != [shmid, key, pid] or uid != os.getuid() or not creator_gone(pid):
            raise RuntimeError(f"unresolved PostgreSQL test segment: {description}")
        current = segments().get(shmid)
        # Backends detach asynchronously after an abnormal postmaster exit.
        deadline = time.monotonic() + 5
        while current and current[:3] == row[:3] and current[3] and time.monotonic() < deadline:
            time.sleep(0.1)
            current = segments().get(shmid)
        if current is None:
            continue
        if current != (key, pid, uid, 0) or not creator_gone(pid):
            raise RuntimeError(f"PostgreSQL test segment changed during cleanup: {description}")
        subprocess.run(["/usr/bin/ipcrm", "-m", str(shmid)], check=True)
        if shmid in segments():
            raise RuntimeError(f"PostgreSQL test segment still present: {description}")
        print(f"Removed orphaned PostgreSQL test segment: {description}", file=sys.stderr)


class FixtureCleanupError(RuntimeError):
    """The fixture directory must remain available for diagnosis."""


@contextmanager
def fixture_directory(prefix, directory=None):
    root = Path(tempfile.mkdtemp(prefix=prefix, dir=directory)).resolve()
    try:
        yield root
    except FixtureCleanupError:
        print(f"Preserved fixture for inspection: {root}", file=sys.stderr)
        raise
    except BaseException:
        shutil.rmtree(root)
        raise
    else:
        shutil.rmtree(root)


def initialize(argv, env, root):
    # initdb forks bootstrap backends. Stop this private process group if the
    # controller is interrupted while initdb is still starting the database.
    proc = subprocess.Popen(argv, env=env, cwd=root, start_new_session=True,
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    try:
        output, _ = proc.communicate(timeout=60)
    except BaseException:
        # communicate() can reap the leader while handling KeyboardInterrupt.
        if proc.returncode is None:
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        proc.communicate()
        raise
    if proc.returncode:
        raise subprocess.CalledProcessError(proc.returncode, argv, output=output)


@contextmanager
def private_postgres(data, pg_bin, env, user, port, extra=()):
    """Keep a live process handle even when startup never writes postmaster.pid."""
    root = data.parent
    state = begin(data)
    with ExitStack() as cleanup:
        def verify():
            try:
                finish(data, state)
            except Exception as err:
                raise FixtureCleanupError(str(err)) from err

        cleanup.callback(verify)
        initialize([pg_bin / "initdb", "-D", data, "--username", user, "--auth=trust",
                    "--no-locale", "--encoding=UTF8"], env, root)
        log = cleanup.enter_context((root / "postgres.log").open("w"))
        server = subprocess.Popen([pg_bin / "postgres", "-D", data, "-k", root, "-p", str(port),
                                   "-c", "listen_addresses=", *extra], env=env, cwd=root,
                                  stdin=subprocess.DEVNULL, stdout=log, stderr=log)

        def stop():
            try:
                if server.poll() is None:
                    server.send_signal(signal.SIGINT)  # PostgreSQL fast shutdown.
                    try:
                        server.wait(timeout=10)
                    except subprocess.TimeoutExpired:
                        server.send_signal(signal.SIGQUIT)  # PostgreSQL immediate shutdown.
                        server.wait(timeout=10)
            except Exception as err:
                raise FixtureCleanupError(f"could not stop private PostgreSQL PID {server.pid}: {err}") from err

        cleanup.callback(stop)
        cleanup.callback(observe, data, state)
        deadline = time.monotonic() + 30
        while server.poll() is None and time.monotonic() < deadline:
            ready = subprocess.run([pg_bin / "pg_isready", "-q", "-h", root, "-p", str(port),
                                    "-U", user, "-d", "postgres"], env=env, timeout=5)
            if ready.returncode == 0:
                observe(data, state)
                break
            time.sleep(0.1)
        else:
            raise RuntimeError(f"PostgreSQL startup failed: {(root / 'postgres.log').read_text()[-2048:]}")
        yield


if __name__ == "__main__":
    if len(sys.argv) == 1:
        check_ipc()
    else:
        phase, path = sys.argv[1:]
        data = Path(path)
        if phase == "begin":
            print(json.dumps(begin(data)))
        elif phase == "observe":
            state = json.load(sys.stdin)
            observe(data, state)
            print(json.dumps(state))
        elif phase == "finish":
            finish(data, json.load(sys.stdin))
        else:
            raise SystemExit("unknown fixture phase")
