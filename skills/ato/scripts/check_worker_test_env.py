"""Check local test prerequisites inside the worker that will run the suite."""
import argparse
from contextlib import closing
import ctypes
import json
import os
from pathlib import Path
import socket
import sys
import tempfile


def echo(kind, address):
    with socket.socket(kind) as listener, socket.socket(kind) as client:
        listener.settimeout(3)
        client.settimeout(3)
        listener.bind(address)
        listener.listen(1)
        client.connect(listener.getsockname())
        with closing(listener.accept()[0]) as peer:
            peer.settimeout(3)
            client.sendall(b"x")
            if peer.recv(1) != b"x":
                raise RuntimeError("local connection did not receive the test byte")


def check(name):
    if name == "unix":
        with tempfile.TemporaryDirectory(prefix="ato-s-") as tmp:
            echo(socket.AF_UNIX, str(Path(tmp) / "s"))
    elif name == "loopback":
        echo(socket.AF_INET, ("127.0.0.1", 0))
    elif sys.platform == "darwin":
        sandbox = ctypes.CDLL("/usr/lib/libsandbox.1.dylib", use_errno=True)
        query = sandbox.sandbox_check
        query.argtypes = [ctypes.c_int, ctypes.c_char_p, ctypes.c_int]
        query.restype = ctypes.c_int
        decision = query(os.getpid(), b"ipc-sysv-shm", 0)
        if decision < 0:
            raise OSError(ctypes.get_errno(), "sandbox_check failed")
        if decision:
            raise PermissionError("macOS sandbox denies ipc-sysv-shm before initdb")
    else:
        raise RuntimeError("macOS sandbox probe requires Darwin")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("capabilities", nargs="+", choices=("unix", "loopback", "darwin-pg-ipc"))
    failures = {}
    for name in dict.fromkeys(parser.parse_args().capabilities):
        try:
            check(name)
        except (OSError, RuntimeError) as error:
            failures[name] = str(error)
        print(json.dumps({"capability": name, "ok": name not in failures,
                          "error": failures.get(name)}), flush=True)
    return int(bool(failures))


if __name__ == "__main__":
    sys.exit(main())
