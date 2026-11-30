"""Exercise the guest shell and tar locally, with synthetic SSH and kernel identity."""
import json
import os
from pathlib import Path
import shlex
import sys


fixture = Path(os.environ["ATO_TEST_SSH_FIXTURE"])
shell, flag, script = shlex.split(sys.argv[-1])
phase = "run" if "mktemp" in script else "probe"
with (fixture / "ssh.jsonl").open("a") as stream:
    stream.write(json.dumps({"phase": phase, "argv": sys.argv[1:]}) + "\n")
if os.environ.get("ATO_TEST_SSH_FAIL") == phase:
    sys.exit(255)
script = (script.replace("/usr/bin/uname", shlex.quote(str(fixture / "uname")))
          .replace("/usr/sbin/sysctl", shlex.quote(str(fixture / "sysctl")))
          .replace("/private/tmp/ato-guest-test.XXXXXXXXXX",
                   shlex.quote(str(fixture / "guest" / "ato-guest-test.XXXXXXXXXX"))))
os.execv(shell, [shell, flag, script])
