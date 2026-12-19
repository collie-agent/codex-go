"""Trusted launcher run by the isolated Command Line Tools interpreter."""
import json
import os
import subprocess
import sys


def check_group_policy():
    # A session leader cannot change its own group even without the sandbox.
    # Test a fresh child before allowing any user command to run.
    pid = os.fork()
    if pid == 0:
        for operation in (os.setsid, lambda: os.setpgid(0, 0),
                          lambda: os.posix_spawn("/usr/bin/true", ["true"], {})):
            try:
                operation()
            except PermissionError:
                continue
            os._exit(1)
        os._exit(0)
    if os.waitpid(pid, 0)[1] != 0:
        raise RuntimeError("sandbox process group isolation unavailable")


check_group_policy()
env = json.loads(os.environ["COMMAND_ENV"])
# Popen's exec error pipe distinguishes a failed exec from a real exit 127.
# fd 3 is private to this launcher and never inherited by the target.
child = subprocess.Popen(sys.argv[1:], env=env, close_fds=True)
os.write(3, b"1")
os.close(3)
code = child.wait()
sys.exit(code if code >= 0 else 128 - code)
