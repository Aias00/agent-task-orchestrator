"""Exact local process identities and PID-reuse-safe process-group cleanup."""
from __future__ import annotations

import ctypes
import errno
import hashlib
import os
from pathlib import Path
import signal
import subprocess
import sys
import time


class _BSDInfo(ctypes.Structure):
    _fields_ = [
        ("flags", ctypes.c_uint32), ("status", ctypes.c_uint32),
        ("xstatus", ctypes.c_uint32), ("pid", ctypes.c_uint32),
        ("ppid", ctypes.c_uint32), ("uid", ctypes.c_uint32),
        ("gid", ctypes.c_uint32), ("ruid", ctypes.c_uint32),
        ("rgid", ctypes.c_uint32), ("svuid", ctypes.c_uint32),
        ("svgid", ctypes.c_uint32), ("rfu", ctypes.c_uint32),
        ("comm", ctypes.c_char * 16), ("name", ctypes.c_char * 32),
        ("nfiles", ctypes.c_uint32), ("pgid", ctypes.c_uint32),
        ("pjobc", ctypes.c_uint32), ("tdev", ctypes.c_uint32),
        ("tpgid", ctypes.c_uint32), ("nice", ctypes.c_int32),
        ("start_sec", ctypes.c_uint64), ("start_usec", ctypes.c_uint64),
    ]


_libproc = ctypes.CDLL("/usr/lib/libproc.dylib", use_errno=True) if sys.platform == "darwin" else None
if _libproc is not None:
    _libproc.proc_pidinfo.argtypes = (ctypes.c_int, ctypes.c_int, ctypes.c_uint64, ctypes.c_void_p, ctypes.c_int)
    _libproc.proc_listpids.argtypes = (ctypes.c_uint32, ctypes.c_uint32, ctypes.c_void_p, ctypes.c_int)


def _darwin_info(pid: int) -> _BSDInfo:
    row = _BSDInfo()
    # XNU includes zombies for PROC_PIDTBSDINFO when arg is nonzero.
    # Keep the unreaped leader available as a PID/PGID ownership witness.
    size = _libproc.proc_pidinfo(pid, 3, 1, ctypes.byref(row), ctypes.sizeof(row))
    if size != ctypes.sizeof(row) or row.pid != pid or not row.start_sec:
        raise OSError(ctypes.get_errno() or errno.EACCES, "process birth unavailable")
    return row


def _linux_stat(pid: int) -> list[bytes]:
    return Path(f"/proc/{pid}/stat").read_bytes().rsplit(b")", 1)[1].split()


def observe(pid: int) -> tuple[int, bool, str]:
    if sys.platform == "darwin":
        row = _darwin_info(pid)
        return row.pgid, row.status == 5, f"{row.start_sec}:{row.start_usec}"
    if sys.platform == "linux":
        fields = _linux_stat(pid)
        boot = Path("/proc/sys/kernel/random/boot_id").read_text().strip()
        return int(fields[2]), fields[0] in (b"Z", b"X"), f"{boot}:{fields[19].decode('ascii')}"
    raise OSError("process birth unavailable")


def _birth(pid: int, stamp: str) -> str:
    return hashlib.sha256(f"{pid}:{stamp}".encode()).hexdigest()


def identity(pid: int | None) -> str | None:
    if type(pid) is not int or pid <= 0:
        return None
    try:
        _, zombie, stamp = observe(pid)
        return None if zombie else _birth(pid, stamp)
    except (OSError, ValueError, IndexError):
        return None


def darwin_zombie(pid: int) -> bool:
    if sys.platform != "darwin":
        return False
    try:
        status = subprocess.check_output(
            ["/bin/ps", "-p", str(pid), "-o", "stat=,lstart="],
            env={"PATH": "/usr/bin:/bin", "LC_ALL": "C", "TZ": "UTC"},
            text=True, stderr=subprocess.DEVNULL, timeout=2,
        ).strip()
        return status.startswith("Z")
    except (OSError, subprocess.SubprocessError):
        return False


def probe_exited(process: subprocess.Popen) -> bool:
    """Detect child exit WITHOUT reaping so killpg stays PID-reuse-safe."""
    if isinstance(process, subprocess.Popen):
        if process.returncode is not None:
            return True
        try:
            _, zombie, _ = observe(process.pid)
            return zombie
        except (OSError, ValueError, IndexError):
            if darwin_zombie(process.pid):
                return True
            return process.poll() is not None
    return process.poll() is not None


def disposition(pid: int | None, birth: str | None) -> str:
    if type(pid) is not int or pid <= 0 or not birth:
        return "unknown"
    observed = identity(pid)
    if observed:
        return "live" if observed == birth else "reused"
    unobserved = False
    try:
        _, zombie, stamp = observe(pid)
        if zombie:
            return "absent" if _birth(pid, stamp) == birth else "reused"
    except (OSError, ValueError, IndexError):
        unobserved = True
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return "absent"
    except OSError:
        pass
    return "absent" if unobserved and darwin_zombie(pid) else "unknown"


def _absent_group(group: int) -> bool:
    try:
        os.killpg(group, 0)
    except ProcessLookupError:
        return True
    except OSError:
        pass
    return False


def group_members(group: int) -> dict[int, str] | None:
    if _absent_group(group):
        return {}
    try:
        if sys.platform == "darwin":
            pids = (ctypes.c_int * 16384)()
            size = _libproc.proc_listpids(2, group, pids, ctypes.sizeof(pids))
            if size <= 0 or size >= ctypes.sizeof(pids):
                return {} if _absent_group(group) else None
            candidates = [p for p in pids[:size // ctypes.sizeof(ctypes.c_int)] if p]
        elif sys.platform == "linux":
            candidates = [int(name) for name in os.listdir("/proc") if name.isascii() and name.isdigit()]
        else:
            return None
        rows: dict[int, str] = {}
        for pid in candidates:
            try:
                if os.getpgid(pid) != group:
                    continue
                pgid, zombie, stamp = observe(pid)
                if pgid == group and not zombie:
                    rows[pid] = _birth(pid, stamp)
            except OSError as exc:
                if exc.errno not in (errno.ESRCH, errno.ENOENT):
                    try:
                        if os.getpgid(pid) == group:
                            return None
                    except ProcessLookupError:
                        pass
        return rows
    except (OSError, ValueError, IndexError):
        return {} if _absent_group(group) else None


def group_birth(pid: int) -> str | None:
    """Identify a detached root, including a matching root awaiting reap."""
    try:
        group, _, stamp = observe(pid)
        if group == pid and os.getsid(pid) == pid:
            return _birth(pid, stamp)
    except (OSError, ValueError, IndexError):
        pass
    return None


def parent_pid(pid: int) -> int | None:
    try:
        if sys.platform == "darwin":
            return _darwin_info(pid).ppid
        if sys.platform == "linux":
            return int(_linux_stat(pid)[1])
    except (OSError, ValueError, IndexError):
        pass
    return None


def owned_group_exited(pid: int, birth: str) -> bool:
    return disposition(pid, birth) in ("absent", "reused") and group_members(pid) == {}


def stop_owned_group(pid: int, birth: str, *, witnesses: dict[int, str] | None = None,
                     grace_seconds: float = 0.6) -> bool:
    """Sweep a detached group only while a birth-verified original member anchors it."""
    if owned_group_exited(pid, birth):
        return True
    witnesses = dict(witnesses or {})
    if group_birth(pid) == birth:
        members = group_members(pid) or {}
        if group_birth(pid) == birth:
            witnesses.update(members)

    def anchored() -> bool:
        if group_birth(pid) == birth:
            return True
        if not witnesses:
            return False
        current = group_members(pid)
        return bool(current and any(current.get(member) == stamp for member, stamp in witnesses.items()))

    if not anchored():
        return owned_group_exited(pid, birth)
    for sig in (signal.SIGTERM, signal.SIGKILL):
        if anchored():
            try:
                os.killpg(pid, sig)
            except (ProcessLookupError, PermissionError):
                pass
        deadline = time.monotonic() + grace_seconds
        while time.monotonic() < deadline:
            if owned_group_exited(pid, birth):
                return True
            time.sleep(0.03)
    return owned_group_exited(pid, birth)


def stop_pid_group(pid: int, birth: str, *, grace_seconds: float = 2.0) -> bool:
    """Stop a verified process group without signaling a reused PID."""
    state = disposition(pid, birth)
    if state == "unknown":
        return False
    if state == "live":
        try:
            group = os.getpgid(pid)
        except OSError:
            return owned_group_exited(pid, birth)
        if group != pid:
            for sig, grace in ((signal.SIGTERM, grace_seconds), (signal.SIGKILL, 2.0)):
                if disposition(pid, birth) == "live":
                    try:
                        os.kill(pid, sig)
                    except (ProcessLookupError, PermissionError):
                        pass
                deadline = time.monotonic() + grace
                while disposition(pid, birth) == "live" and time.monotonic() < deadline:
                    time.sleep(0.05)
            return disposition(pid, birth) in {"absent", "reused"}
    members = group_members(pid)
    if members is None:
        return False
    if state == "reused":
        return not members

    witnesses = members
    for sig, grace in ((signal.SIGTERM, grace_seconds), (signal.SIGKILL, 2.0)):
        state = disposition(pid, birth)
        members = group_members(pid)
        if state == "unknown" or members is None:
            return False
        if state != "live" and not members:
            return True
        if state == "reused":
            return False
        # Once the leader is gone, use birth-verified members to anchor the group.
        if state != "live" and not any(witnesses.get(member) == stamp for member, stamp in members.items()):
            return False
        witnesses = members
        try:
            os.killpg(pid, sig)
        except (ProcessLookupError, PermissionError):
            pass
        deadline = time.monotonic() + grace
        while time.monotonic() < deadline:
            state = disposition(pid, birth)
            members = group_members(pid)
            if state == "unknown" or members is None:
                return False
            if state != "live" and not members:
                return True
            if state == "reused":
                return False
            time.sleep(0.05)
    return False


def terminate_popen(process: subprocess.Popen, *, grace_seconds: float = 2.0) -> int | None:
    """Safely terminate a Popen created with start_new_session=True and sweep descendants before reaping."""
    if isinstance(process, subprocess.Popen) and process.returncode is not None:
        return process.returncode
    try:
        os.killpg(process.pid, signal.SIGTERM)
    except (ProcessLookupError, PermissionError):
        pass
    deadline = time.monotonic() + grace_seconds
    while time.monotonic() < deadline:
        if probe_exited(process):
            break
        time.sleep(0.05)
    if not (isinstance(process, subprocess.Popen) and process.returncode is not None):
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            pass
    return process.wait()
