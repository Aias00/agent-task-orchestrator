"""Run worker tests in a pinned macOS VM without leaving the worker sandbox."""
from __future__ import annotations

import base64
from contextlib import contextmanager
from dataclasses import dataclass
import errno
import io
import os
from pathlib import Path
import re
import shlex
import shutil
import stat
import subprocess
import sys
import tarfile

from ato import config, worktree
from ato.spec import TaskError


SETTING = "macos_test_guest"
_GONE = {errno.ENOENT, errno.ENOTDIR, errno.ELOOP}
_DIRECTORY_FLAGS = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
_VERIFY_GUEST = """
if [ "$(/usr/bin/uname -s)" != Darwin ] ||
    ! /usr/sbin/sysctl -n hw.model | /usr/bin/grep -Eq '^VirtualMac[0-9]+,[0-9]+$'; then
    echo 'ato guest-test: expected Darwin with a VirtualMac hw.model' >&2
    exit 2
fi
"""
_RUN_GUEST = _VERIFY_GUEST + """
umask 077
directory=$(/usr/bin/mktemp -d /private/tmp/ato-guest-test.XXXXXXXXXX) || exit 2
cleanup() {
    cd / && /bin/rm -rf -- "$directory" || echo "ato guest-test: cleanup failed for $directory" >&2
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
/bin/mkdir "$directory/source" || exit 2
/usr/bin/tar -xkf - --no-same-owner --no-same-permissions -C "$directory" || exit 2
if [ ! -f "$directory/command.sh" ]; then
    echo 'ato guest-test: incomplete source transfer' >&2
    exit 2
fi
cd "$directory/source" || exit 2
/bin/bash "$directory/command.sh" </dev/null
"""


class GuestTestError(Exception):
    pass


@dataclass(frozen=True)
class Guest:
    port: int
    user: str
    identity: Path
    known_hosts: Path

    @property
    def host_key_alias(self) -> str:
        return f"[127.0.0.1]:{self.port}"


def _auth_file(home: Path, value, field: str, forbidden_mode: int) -> Path:
    error = GuestTestError(f"{SETTING}.{field} must be a regular file under ATO_HOME with restricted permissions")
    if not isinstance(value, str) or not value or "\0" in value:
        raise error
    try:
        path = (home / value).resolve(strict=True)
        metadata = path.stat()
    except (OSError, RuntimeError):
        raise error from None
    if (not path.is_relative_to(home) or not stat.S_ISREG(metadata.st_mode)
            or metadata.st_mode & forbidden_mode):
        raise error
    # OpenSSH expands tokens and parses its known_hosts pathname as a config value.
    if re.search(r'[%$"\\\x00-\x1f\x7f]', str(path)):
        raise GuestTestError(f"{SETTING}.{field} contains characters unsupported in SSH paths")
    return path


def _guest() -> Guest:
    settings = config.load_settings().get(SETTING)
    if settings is None:
        raise GuestTestError(f"no macOS test guest configured. Set {SETTING} in {config.settings_path()}")
    if not isinstance(settings, dict) or set(settings) != {"port", "user", "identity_file", "known_hosts_file"}:
        raise GuestTestError(f"{SETTING} requires port, user, identity_file and known_hosts_file")
    port, user = settings["port"], settings["user"]
    if type(port) is not int or not 1 <= port <= 65535:
        raise GuestTestError(f"{SETTING}.port must be an integer between 1 and 65535")
    if not isinstance(user, str) or not re.fullmatch(r"[a-zA-Z_][a-zA-Z0-9_.-]*", user):
        raise GuestTestError(f"{SETTING}.user must be a guest account name")
    home = config.ato_home()
    guest = Guest(port, user, _auth_file(home, settings["identity_file"], "identity_file", 0o077),
                  _auth_file(home, settings["known_hosts_file"], "known_hosts_file", 0o022))
    with guest.known_hosts.open("rb") as stream:
        pin = stream.read(4097)
    lines = [line.split() for line in pin.splitlines() if line.strip() and not line.lstrip().startswith(b"#")]
    if (len(pin) <= 4096 and len(lines) == 1 and len(lines[0]) >= 3
            and lines[0][:2] == [guest.host_key_alias.encode(), b"ssh-ed25519"]):
        try:
            key = base64.b64decode(lines[0][2], validate=True)
        except ValueError:
            key = b""
        if len(key) == 51 and key.startswith(b"\0\0\0\x0bssh-ed25519\0\0\0\x20"):
            return guest
    raise GuestTestError(f"{SETTING}.known_hosts_file must pin one ssh-ed25519 key for {guest.host_key_alias}")


def _ssh_argv(guest: Guest) -> list[str]:
    ssh = shutil.which("ssh", path=os.defpath)
    if not ssh:
        raise GuestTestError("system OpenSSH client is unavailable")
    options = (
        "BatchMode=yes", "ConnectionAttempts=1", "ConnectTimeout=5", "ServerAliveInterval=10",
        "ServerAliveCountMax=2", "StrictHostKeyChecking=yes", "UpdateHostKeys=no", "VerifyHostKeyDNS=no",
        "CheckHostIP=no", "GlobalKnownHostsFile=none", f'UserKnownHostsFile="{guest.known_hosts}"',
        f"HostKeyAlias={guest.host_key_alias}", "HostKeyAlgorithms=ssh-ed25519", "IdentitiesOnly=yes",
        "IdentityAgent=none", "CertificateFile=none", "PreferredAuthentications=publickey",
        "ForwardAgent=no", "ForwardX11=no", "ClearAllForwardings=yes",
    )
    return [ssh, "-F", os.devnull, "-T", "-4", "-p", str(guest.port), "-l", guest.user, "-i", str(guest.identity),
            *(argument for option in options for argument in ("-o", option)), "127.0.0.1"]


def _source_paths() -> tuple[set[bytes], set[bytes]]:
    # Keep the user's standard ignore rules, while using the current worktree and its real index.
    env = {**worktree.GIT_ENV, "HOME": str(Path.home())}
    env.pop("GIT_CONFIG_GLOBAL")
    for name in ("XDG_CONFIG_HOME", "TMPDIR"):
        if name in os.environ:
            env[name] = os.environ[name]
    try:
        root, _ = worktree.git_run(".", "rev-parse", "--is-inside-work-tree", "--show-prefix", env=env)
    except (ValueError, TaskError, subprocess.TimeoutExpired):
        root = b""
    if root != b"true\n\n":
        raise GuestTestError("run from the root of a Git working tree")
    try:
        index, _ = worktree.git_run(".", "ls-files", "--cached", "--stage", "-z", env=env)
        others, _ = worktree.git_run(".", "ls-files", "--others", "--exclude-standard", "-z", env=env)
    except (ValueError, subprocess.TimeoutExpired):
        raise GuestTestError("Git could not list the current worktree files") from None
    paths = set(others.split(b"\0"))
    gitlinks = set()
    for record in index.split(b"\0"):
        if record:
            metadata, name = record.split(b"\t", 1)
            (gitlinks if metadata.startswith(b"160000 ") else paths).add(name)
    return paths, gitlinks


def _exists_at(parent: int, name: str) -> bool:
    try:
        os.stat(name, dir_fd=parent, follow_symlinks=False)
        return True
    except FileNotFoundError:
        return False


@contextmanager
def _source_parent(root: int, parts: list[bytes]):
    parent = os.dup(root)
    try:
        for part in parts:
            try:
                child = os.open(part, _DIRECTORY_FLAGS, dir_fd=parent)
            except OSError as exc:
                if exc.errno not in _GONE:
                    raise
                yield None
                return
            os.close(parent)
            parent = child
            if _exists_at(parent, ".git") or all(_exists_at(parent, entry) for entry in ("HEAD", "objects", "refs")):
                yield None
                return
        yield parent
    finally:
        os.close(parent)


def _archive_entry(archive: tarfile.TarFile, relative: bytes, parent: int, leaf: bytes) -> None:
    try:
        metadata = os.stat(leaf, dir_fd=parent, follow_symlinks=False)
        if stat.S_ISLNK(metadata.st_mode):
            target = os.readlink(leaf, dir_fd=parent)
        elif stat.S_ISREG(metadata.st_mode) and metadata.st_nlink == 1:
            target = None
            fd = os.open(leaf, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=parent)
        else:
            return
    except OSError as exc:
        if exc.errno not in _GONE:
            raise
        return
    entry = tarfile.TarInfo("source/" + os.fsdecode(relative))
    if target is not None:
        if not target.startswith(b"/") and not {b"..", b".git"}.intersection(target.lower().split(b"/")):
            entry.type = tarfile.SYMTYPE
            entry.linkname = os.fsdecode(target)
            archive.addfile(entry)
        return
    with os.fdopen(fd, "rb") as stream:
        current = os.fstat(stream.fileno())
        if stat.S_ISREG(current.st_mode) and current.st_nlink == 1:
            entry.size = current.st_size
            entry.mode = stat.S_IMODE(current.st_mode) & 0o777
            entry.mtime = int(current.st_mtime)
            archive.addfile(entry, stream)


def _send_source(stream, paths: set[bytes], gitlinks: set[bytes], command: list[str]) -> None:
    root = os.open(".", _DIRECTORY_FLAGS)
    try:
        with tarfile.open(fileobj=stream, mode="w|") as archive:
            for relative in sorted(paths):
                parts = relative.split(b"/")
                if any(part.lower() in {b"", b".", b"..", b".git"} for part in parts):
                    continue
                if any(b"/".join(parts[:depth]) in gitlinks for depth in range(1, len(parts) + 1)):
                    continue
                with _source_parent(root, parts[:-1]) as parent:
                    if parent is not None:
                        _archive_entry(archive, relative, parent, parts[-1])
            # Keep argv out of the SSH login shell. The final member also marks a complete upload.
            script = os.fsencode("exec -- " + shlex.join(command) + "\n")
            entry = tarfile.TarInfo("command.sh")
            entry.size = len(script)
            archive.addfile(entry, io.BytesIO(script))
    finally:
        os.close(root)


def _remote(script: str) -> str:
    return "/bin/sh -c " + shlex.quote(script)


def _run(command: list[str]) -> int:
    guest = _guest()
    cwd = Path.cwd()
    if any(path.is_relative_to(cwd) for path in (guest.identity, guest.known_hosts)):
        raise GuestTestError("keep guest SSH credentials outside the source worktree")
    paths, gitlinks = _source_paths()
    ssh = _ssh_argv(guest)
    try:
        probe = subprocess.run([*ssh, _remote(_VERIFY_GUEST)], stdin=subprocess.DEVNULL, timeout=15)
    except subprocess.TimeoutExpired:
        raise GuestTestError("timed out verifying the macOS test guest") from None
    if probe.returncode:
        raise GuestTestError(f"could not verify the macOS test guest on 127.0.0.1:{guest.port} (SSH status {probe.returncode})")
    with subprocess.Popen([*ssh, _remote(_RUN_GUEST)], stdin=subprocess.PIPE) as process:
        try:
            with process.stdin as stream:
                _send_source(stream, paths, gitlinks, command)
        except BrokenPipeError:
            if not process.wait():
                raise GuestTestError("SSH closed the source stream early") from None
        except OSError as exc:
            raise GuestTestError(f"could not archive the source worktree: {exc}") from None
        status = process.wait()
    if status == 255:
        print("ato guest-test: SSH failed or the guest command exited 255. Verify guest state before retrying.", file=sys.stderr)
    return status if status >= 0 else 128 - status


def cli(argv: list[str]) -> int:
    if len(argv) < 2 or argv[0] != "--" or not argv[1]:
        print("Usage: ato guest-test -- COMMAND [ARG ...]", file=sys.stderr)
        return 2
    try:
        return _run(argv[1:])
    except (GuestTestError, OSError, tarfile.TarError) as exc:
        print(f"ato guest-test: {exc}", file=sys.stderr)
        return 2
    except KeyboardInterrupt:
        return 130
