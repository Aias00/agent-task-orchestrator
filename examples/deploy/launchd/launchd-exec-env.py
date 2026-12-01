#!/usr/bin/env python3
"""Load a root-only KEY=VALUE environment file and exec a service as an unprivileged user.

Intended for macOS LaunchDaemons that need systemd-equivalent EnvironmentFile=
isolation: the daemon starts briefly as root, reads a root:wheel 0600 env file
without shell evaluation, closes the descriptor, drops supplementary groups,
GID, and UID to the target service account, and replaces itself via execve.
Processes spawned later by the service (such as workers or acceptance commands)
never hold filesystem read access to the credential file.
"""

import argparse
import grp
import os
from pathlib import Path
import pwd
import re
import stat
import sys

KEY_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")


def parse_env_file(path: Path) -> dict[str, str]:
    if not path.is_absolute():
        raise ValueError(f"env file must be an absolute path: {path}")
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
    fd = os.open(path, flags)
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            raise ValueError(f"env file must be a regular file: {path}")
        if st.st_uid != 0:
            raise PermissionError(f"env file must be owned by root (uid 0): {path}")
        if st.st_mode & 0o077:
            raise PermissionError(f"env file must not be accessible to group or others (expected 0600): {path}")
        with os.fdopen(fd, "r", encoding="utf-8") as fh:
            fd = -1
            content = fh.read(256 * 1024 + 1)
    finally:
        if fd >= 0:
            os.close(fd)
    if len(content) > 256 * 1024:
        raise ValueError(f"env file exceeds 256 KiB limit: {path}")

    loaded: dict[str, str] = {}
    for lineno, raw in enumerate(content.splitlines(), start=1):
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        if "=" not in line:
            raise ValueError(f"{path}:{lineno}: expected KEY=VALUE")
        key, value = line.split("=", 1)
        key = key.strip()
        if not KEY_RE.match(key):
            raise ValueError(f"{path}:{lineno}: invalid variable name {key!r}")
        if len(value) >= 2 and value[0] == value[-1] and value[0] in ("'", '"'):
            value = value[1:-1]
        loaded[key] = value
    return loaded


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description="Inject a root-only env file and drop privileges before exec.")
    parser.add_argument("--user", required=True, help="Target unprivileged user name")
    parser.add_argument("--group", required=True, help="Target unprivileged group name")
    parser.add_argument("--workdir", required=True, help="Working directory after privilege drop")
    parser.add_argument("--env-file", required=True, help="Absolute path to root:wheel 0600 KEY=VALUE file")
    parser.add_argument("command", nargs=argparse.REMAINDER, help="Command and arguments after --")
    args = parser.parse_args(argv)

    cmd = list(args.command)
    if cmd and cmd[0] == "--":
        cmd = cmd[1:]
    if not cmd or not os.path.isabs(cmd[0]):
        parser.error("an absolute command path is required after --")

    if os.geteuid() != 0:
        raise PermissionError("launchd-exec-env must be started as root to read the 0600 env file and drop privileges")

    pw = pwd.getpwnam(args.user)
    gr = grp.getgrnam(args.group)
    if pw.pw_uid == 0 or gr.gr_gid == 0:
        raise ValueError("target user and group must be unprivileged")

    env = dict(os.environ)
    env.update(parse_env_file(Path(args.env_file)))

    os.umask(0o077)
    os.initgroups(pw.pw_name, gr.gr_gid)
    os.setgid(gr.gr_gid)
    os.setuid(pw.pw_uid)
    if os.getuid() != pw.pw_uid or os.geteuid() != pw.pw_uid or os.getgid() != gr.gr_gid or os.getegid() != gr.gr_gid:
        raise PermissionError("privilege drop verification failed")

    os.chdir(args.workdir)
    os.execve(cmd[0], cmd, env)
    return 1


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except Exception as exc:
        sys.exit(f"launchd-exec-env: {exc}")
