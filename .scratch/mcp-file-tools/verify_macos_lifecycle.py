"""Run on macOS with /usr/bin/python3 verify_macos_lifecycle.py -v."""

import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace
import unittest


def fixture(ready, mode, job):
    # The entry waits for the grandchild to inherit both output pipes.
    read_fd, write_fd = os.pipe()
    child = os.fork()
    if child == 0:
        os.close(read_fd)
        grandchild = os.fork()
        if grandchild == 0:
            if job == "detached":
                try:
                    os.setsid()
                except PermissionError:
                    pass  # Still hold the pipes until the supervisor reclaims us.
            elif job == "spawn":
                try:
                    os.posix_spawn("/bin/echo", ["echo", "unexpected"], {}, setsid=True)
                except PermissionError:
                    pass
                else:
                    os._exit(1)
            elif job != "shared":
                try:
                    os.setpgid(0, 0)
                except PermissionError:
                    pass
                else:
                    os._exit(1)
            if job == "separate-closed":
                with open(os.devnull, "wb") as sink:
                    os.dup2(sink.fileno(), sys.stdout.fileno())
                    os.dup2(sink.fileno(), sys.stderr.fileno())
            os.write(write_fd, f"{os.getppid()} {os.getpid()}\n".encode())
        os.close(write_fd)
        # A finite lifetime bounds residue even if the probe is interrupted.
        time.sleep(8)
        os._exit(0)
    os.close(write_fd)
    pids = os.read(read_fd, 128)
    os.close(read_fd)
    print("entry ready", flush=True)
    ready.with_suffix(".tmp").write_bytes(pids)
    ready.with_suffix(".tmp").rename(ready)
    if mode == "hold":
        time.sleep(8)


def running(pid):
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    return True


def run(ready, mode="exit", timeout=2, cancel_requested=None, job="shared"):
    started = time.monotonic()
    profile = Path(__file__).resolve().parents[2] / "internal/mcp/macos_exec.sb"
    script = ready.parent / "fixture.py"
    script.write_bytes(Path(__file__).read_bytes())
    command = [
        "/usr/bin/sandbox-exec", "-D", f"WORK={ready.parent.resolve()}",
        "-D", f"PRIVATE={ready.parent.resolve()}", "-f", str(profile),
        "/Library/Developer/CommandLineTools/Library/Frameworks/Python3.framework/"
        "Versions/Current/Resources/Python.app/Contents/MacOS/Python",
        "-I", "fixture.py", "--fixture",
        ready.name, mode, job,
    ]
    with subprocess.Popen(
        command, cwd=ready.parent,
        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        start_new_session=True, text=True,
    ) as entry:
        deadline = started + timeout
        while entry.poll() is None:
            if cancel_requested is not None and cancel_requested():
                reason = "canceled"
                break
            if time.monotonic() >= deadline:
                reason = "timeout"
                break
            time.sleep(0.01)
        else:
            reason = "exit"
        # The entry can exit while its descendants still hold stdout and stderr.
        if entry.poll() is None:
            entry.kill()
            entry.wait(timeout=1)
        until = time.monotonic() + 0.5
        while True:
            try:
                os.killpg(entry.pid, signal.SIGKILL)
            except ProcessLookupError:
                break
            except PermissionError:
                pass  # A dying group may still exist until the kernel reaps it.
            if time.monotonic() >= until:
                raise AssertionError("process group exit unconfirmed")
            time.sleep(0.01)
        try:
            stdout, stderr = entry.communicate(timeout=1)
            pipe_timeout = False
        except subprocess.TimeoutExpired as exc:
            # Bound the probe when a surviving descendant still owns a pipe.
            stdout = (exc.stdout or b"").decode()
            stderr = (exc.stderr or b"").decode()
            pipe_timeout = True
    return SimpleNamespace(returncode=entry.returncode, stdout=stdout, stderr=stderr,
                           reason=reason, pipe_timeout=pipe_timeout,
                           elapsed=time.monotonic() - started)


class ProcessTreeLifecycle(unittest.TestCase):
    def test_entry_exit_reclaims_descendants_holding_output(self):
        self.verify("exit", "exit", 0)

    def test_timeout_reclaims_running_tree(self):
        self.verify("hold", "timeout", -signal.SIGKILL, timeout=1)

    def test_request_cancel_reclaims_running_tree(self):
        self.verify("hold", "canceled", -signal.SIGKILL, cancel_when_ready=True)

    def test_detached_grandchild(self):
        self.verify("exit", "exit", 0, job="detached")

    def test_spawn_cannot_start_a_new_session(self):
        self.verify("exit", "exit", 0, job="spawn")

    def test_reclaims_grandchild_after_denied_group_change(self):
        for job in ("separate-closed", "separate-open"):
            for mode, reason in (("exit", "exit"), ("hold", "timeout"), ("hold", "canceled")):
                with self.subTest(job=job, reason=reason):
                    self.verify(mode, reason, 0 if mode == "exit" else -signal.SIGKILL,
                                cancel_when_ready=reason == "canceled", timeout=1, job=job)

    def verify(self, mode, reason, returncode, cancel_when_ready=False, **options):
        with tempfile.TemporaryDirectory() as directory:
            ready = Path(directory) / "ready"
            if cancel_when_ready:
                options["cancel_requested"] = ready.exists
            result = run(ready, mode, **options)
            pids = [int(pid) for pid in ready.read_text().split()]
            self.assertEqual(len(pids), 2)
            survivors = [pid for pid in pids if running(pid)]
            print(f"{options.get('job', 'shared')}/{reason}: reason={result.reason} "
                  f"exit={result.returncode} elapsed={result.elapsed:.3f}s "
                  f"pipe_timeout={result.pipe_timeout} survivors={survivors}", flush=True)
            self.assertEqual(result.reason, reason)
            self.assertEqual(result.returncode, returncode)
            self.assertEqual(result.stdout, "entry ready\n")
            self.assertEqual(result.stderr, "")
            self.assertEqual((survivors, result.pipe_timeout), ([], False))
            self.assertLess(result.elapsed, 2)

if __name__ == "__main__":
    if sys.platform != "darwin":
        sys.exit("This probe requires macOS and /usr/bin/sandbox-exec.")
    if sys.argv[1:2] == ["--fixture"]:
        fixture(Path(sys.argv[2]), sys.argv[3], sys.argv[4])
    else:
        unittest.main()
