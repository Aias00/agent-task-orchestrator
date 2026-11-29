"""Filesystem and signal ownership for the optional HTTP Unix listener."""
from __future__ import annotations

from contextlib import ExitStack, contextmanager
import errno
import fcntl
import os
import signal
import socket
import stat
import threading

from ato.spec import TaskError, require


def unix_path(path):
    # Leave room for the terminator in macOS's smaller sockaddr_un.sun_path.
    require(isinstance(path, str) and path.startswith("/") and len(os.fsencode(path)) <= 103
            and not any(ord(char) < 32 or ord(char) == 127 for char in path)
            and all(part not in {"", ".", ".."} for part in path[1:].split("/")),
            "USAGE", detail="--uds requires an absolute, normalized socket path of at most 103 bytes.")
    return path


def _directory(resources, path, uid):
    flags = os.O_DIRECTORY | os.O_NOFOLLOW | os.O_RDONLY
    fd = os.open("/", flags)
    resources.callback(os.close, fd)
    for name in filter(None, path.split("/")):
        fd = os.open(name, flags, dir_fd=fd)
        resources.callback(os.close, fd)
        entry = os.fstat(fd)
        # A sticky ancestor such as /tmp protects its root/service-owned children.
        require(entry.st_uid in {0, uid} and (not entry.st_mode & 0o022 or entry.st_mode & stat.S_ISVTX),
                "INVALID_SERVER_CONFIG", detail="Unsafe directory in --uds path.")
    entry = os.fstat(fd)
    require(entry.st_uid == uid and entry.st_mode & 0o700 == 0o700 and not entry.st_mode & 0o027,
            "INVALID_SERVER_CONFIG", detail="The --uds directory must be private and owned by the service user.")
    return fd, entry


def _entry(directory, name):
    try:
        return os.stat(name, dir_fd=directory, follow_symlinks=False)
    except FileNotFoundError:
        return None


def _same_inode(current, original):
    return current is not None and os.path.samestat(current, original)


def _signature(entry):
    return f"{entry.st_dev} {entry.st_ino} {entry.st_ctime_ns}\n".encode("ascii")


def _remove_owned(directory, name, original):
    current = _entry(directory, name)
    if _same_inode(current, original) and stat.S_ISSOCK(current.st_mode):
        os.unlink(name, dir_fd=directory)


def _stale_socket(path, directory, name, lock, directory_entry):
    entry = _entry(directory, name)
    if entry is None:
        return
    require(stat.S_ISSOCK(entry.st_mode) and entry.st_uid == directory_entry.st_uid and entry.st_nlink == 1,
            "INVALID_SERVER_CONFIG", detail="The --uds path is occupied by an unsafe filesystem entry.")
    # ECONNREFUSED alone also describes a foreign socket between bind and listen.
    require(lock.read(128) == _signature(entry), "BUSY", detail="An unrecognized socket occupies the --uds path.")
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as probe:
        probe.settimeout(0.2)
        try:
            probe.connect(path)
        except OSError as exc:
            if exc.errno != errno.ECONNREFUSED:
                raise TaskError("BUSY", detail="The --uds socket could not be verified as stale.") from None
        else:
            raise TaskError("BUSY", detail="The --uds socket is already listening.")
    current = _entry(directory, name)
    require(current is not None and _signature(current) == _signature(entry)
            and _same_inode(os.stat(os.path.dirname(path), follow_symlinks=False), directory_entry), "BUSY")
    os.unlink(name, dir_fd=directory)


@contextmanager
def unix_socket(path):
    """Hold a pathname lease until the pre-bound socket has been cleaned up."""
    parent, name = os.path.split(unix_path(path))
    uid = os.geteuid()
    lock_name = name + ".lock"
    with ExitStack() as resources:
        try:
            directory, directory_entry = _directory(resources, parent, uid)
            flags = os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK
            lock_fd = os.open(lock_name, flags, 0o600, dir_fd=directory)
            resources.callback(os.close, lock_fd)
            lock_entry = os.fstat(lock_fd)
            require(stat.S_ISREG(lock_entry.st_mode) and lock_entry.st_uid == uid and lock_entry.st_nlink == 1
                    and not lock_entry.st_mode & 0o077,
                    "INVALID_SERVER_CONFIG", detail="Unsafe lock file for the --uds path.")
            fcntl.flock(lock_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            require(_same_inode(_entry(directory, lock_name), lock_entry), "BUSY")
            os.fchmod(lock_fd, 0o600)
            lock = resources.enter_context(os.fdopen(lock_fd, "r+b", closefd=False))

            require(_same_inode(os.stat(parent, follow_symlinks=False), directory_entry), "BUSY")
            _stale_socket(path, directory, name, lock, directory_entry)
            sock = resources.enter_context(socket.socket(socket.AF_UNIX, socket.SOCK_STREAM))
            sock.bind(path)
            bound = _entry(directory, name)
            require(bound is not None and stat.S_ISSOCK(bound.st_mode) and bound.st_uid == uid, "BUSY")
            resources.callback(_remove_owned, directory, name, bound)
            require(_same_inode(os.stat(parent, follow_symlinks=False), directory_entry), "BUSY")
            require(not directory_entry.st_mode & 0o010 or bound.st_gid == directory_entry.st_gid,
                    "INVALID_SERVER_CONFIG", detail="Use a setgid --uds directory for Apache group access.")
            os.chmod(name, 0o660, dir_fd=directory)
            current = _entry(directory, name)
            require(_same_inode(current, bound), "BUSY")
            lock.seek(0)
            lock.write(_signature(current))
            lock.truncate()
            lock.flush()
        except OSError as exc:
            if exc.errno in {errno.EAGAIN, errno.EWOULDBLOCK, errno.EADDRINUSE}:
                raise TaskError("BUSY", detail="The --uds path is already in use.") from None
            raise TaskError("INVALID_SERVER_CONFIG", detail="Cannot prepare the --uds path or its lock.") from None
        yield sock


@contextmanager
def deferred_signals(server):
    # Uvicorn replays captured signals after its lifespan shutdown. Delay that
    # replay until after our socket context exits, including with default SIGTERM.
    pending = []
    if threading.current_thread() is not threading.main_thread():
        yield pending
        return

    def remember(signum, _frame):
        pending.append(signum)
        server.should_exit = True  # Also covers the gap before Uvicorn installs its handlers.

    original = {sig: signal.signal(sig, remember) for sig in (signal.SIGINT, signal.SIGTERM)}
    try:
        yield pending
    finally:
        for sig, handler in original.items():
            signal.signal(sig, handler)
        for sig in pending:
            signal.raise_signal(sig)
