"""Read-only admission check for disposable PostgreSQL on macOS."""
import ctypes
import os
import subprocess
import sys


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


if __name__ == "__main__":
    check_ipc()
