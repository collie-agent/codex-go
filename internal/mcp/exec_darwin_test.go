package mcp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	hostconfig "github.com/collie-agent/codex-go/internal/config"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func macSession(t *testing.T, workspace string) *sdk.ClientSession {
	t.Helper()
	return execToolSession(t, Config{Workspace: workspace, Timeout: 5 * time.Second, ExecCommands: []string{"python3"}})
}

func TestMacExecWorkspace(t *testing.T) {
	s := macSession(t, t.TempDir())
	outside := t.TempDir()
	writeFixture(t, outside, "secret", "private")
	r := fileToolCall(t, s, "exec", map[string]any{"command": "python3", "args": []string{"-c", `
import os,sys
from pathlib import Path
def check():
 for mode in ("r","w"):
  try: open(sys.argv[1]+"/secret",mode)
  except PermissionError: continue
  raise AssertionError(mode)
check()
Path("parent").write_text("workspace")
pid=os.fork()
if not pid:
 check()
 Path("child").write_text(Path("parent").read_text()+" read/write")
 os._exit(0)
assert os.waitpid(pid,0)[1]==0
print(Path("child").read_text())
`, outside}})
	out := decodeExecResult(t, r)
	if r.IsError || out.ExitCode != 0 || out.Stdout != "workspace read/write\n" {
		t.Fatalf("%+v", out)
	}
}

func TestMacExecPrivateDirectories(t *testing.T) {
	s := macSession(t, t.TempDir())
	seen := map[string]bool{}
	for range 2 {
		r := fileToolCall(t, s, "exec", map[string]any{"command": "python3", "args": []string{"-c", `
import os,tempfile
from pathlib import Path
home,tmp=Path(os.environ["HOME"]),Path(os.environ["TMPDIR"])
assert home!=tmp and Path(tempfile.gettempdir())==tmp
for d in (home,tmp):
 assert not (d/"marker").exists()
 (d/"marker").touch()
 print(d)
`}})
		out := decodeExecResult(t, r)
		if r.IsError || out.ExitCode != 0 || len(strings.Fields(out.Stdout)) != 2 {
			t.Fatalf("%+v", out)
		}
		for _, dir := range strings.Fields(out.Stdout) {
			if seen[dir] {
				t.Fatalf("reused directory %s", dir)
			}
			seen[dir] = true
		}
	}
}

func TestMacExecNetwork(t *testing.T) {
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	dir, err := os.MkdirTemp("/tmp", "sock-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket, err := net.Listen("unix", filepath.Join(dir, "service"))
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	// Keep the socket inside Workspace so filesystem isolation alone cannot pass the test.
	for _, mode := range []string{"", "none", "host"} {
		t.Run("network="+mode, func(t *testing.T) {
			s := execToolSession(t, Config{Workspace: dir, ExecNetwork: mode, ExecCommands: []string{"python3"}, Timeout: 5 * time.Second})
			r := fileToolCall(t, s, "exec", map[string]any{"command": "python3", "args": []string{"-c", `
import socket,sys,os
assert os.path.exists("service")
host = sys.argv[2] == "host"
for family,address in [(socket.AF_INET,("127.0.0.1",int(sys.argv[1]))),(socket.AF_UNIX,"service")]:
 allowed = host and family == socket.AF_INET
 try:
  with socket.socket(family) as client:
   client.settimeout(1)
   client.connect(address)
 except PermissionError:
  if allowed: raise
 else:
  assert allowed, address
if host:
 assert socket.getaddrinfo("localhost", 80)
 with socket.socket() as server:
  server.bind(("127.0.0.1", 0))
  server.listen()
  with socket.create_connection(server.getsockname(), timeout=1) as client:
   server.settimeout(1)
   peer, _ = server.accept()
   peer.close()
 with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as udp:
  udp.settimeout(1)
  udp.bind(("127.0.0.1", 0))
  udp.sendto(b"ping", udp.getsockname())
  assert udp.recv(4) == b"ping"
print("ok")
`, fmt.Sprint(tcp.Addr().(*net.TCPAddr).Port), mode}})
			out := decodeExecResult(t, r)
			if r.IsError || out.Stdout != "ok\n" || out.ExitCode != 0 {
				t.Fatalf("%+v", out)
			}
		})
	}
}

func TestMacExecArgumentsAndExit(t *testing.T) {
	s := macSession(t, t.TempDir())
	rejected := fileToolCall(t, s, "exec", map[string]any{"command": "sh"})
	if !rejected.IsError || decodeExecResult(t, rejected).ErrorKind != "parameter" {
		t.Fatal("unapproved entrypoint")
	}
	r := fileToolCall(t, s, "exec", map[string]any{"command": "python3", "args": []string{"-c", `
import sys
assert sys.stdin.read()==""
print(sys.argv[1:])
print("diagnostic",file=sys.stderr)
sys.exit(7)
`, "two words", "", "$HOME", "*"}})
	out := decodeExecResult(t, r)
	if r.IsError || out.ExitCode != 7 || out.ErrorKind != "" || out.Stdout != "['two words', '', '$HOME', '*']\n" || out.Stderr != "diagnostic\n" {
		t.Fatalf("%+v", out)
	}
}

func TestMacExecLifecycle(t *testing.T) {
	for _, kind := range []string{"exit", "timeout", "canceled"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			server := sdk.NewServer(&sdk.Implementation{Name: "mac-lifecycle"}, nil)
			timeout := 5 * time.Second
			if kind == "timeout" {
				timeout = time.Second
			}
			t.Cleanup(registerExecTool(server, root, Config{Workspace: root, Timeout: timeout, ExecCommands: []string{"python3"}}))
			if kind == "canceled" {
				// Cancel the server request after output is flushed. Canceling the client
				// itself would discard the MCP response we need to inspect.
				server.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
					return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
						if method != "tools/call" {
							return next(ctx, method, req)
						}
						ctx, cancel := context.WithCancel(ctx)
						defer cancel()
						go func() {
							for ctx.Err() == nil {
								if _, err := os.Stat(filepath.Join(root, "ready")); err == nil {
									cancel()
									return
								}
								time.Sleep(10 * time.Millisecond)
							}
						}()
						return next(ctx, method, req)
					}
				})
			}
			s := connectExecTestServer(t, server)
			start := time.Now()
			r := fileToolCall(t, s, "exec", map[string]any{"command": "python3", "args": []string{"-c", `
import os,sys,time
from pathlib import Path
child=os.fork()
if not child:
 try: os.setpgid(0,0)
 except PermissionError: pass
 else: os._exit(1)
 print(os.getpid(),flush=True)
 print("diagnostic",file=sys.stderr,flush=True)
 Path("ready").touch()
 time.sleep(3)
 os._exit(0)
while not Path("ready").exists(): time.sleep(.01)
if sys.argv[1]!="exit": time.sleep(3)
sys.exit(7)
`, kind}})
			out := decodeExecResult(t, r)
			pid, err := strconv.Atoi(strings.TrimSpace(out.Stdout))
			if err != nil || pid <= 1 || out.Stderr != "diagnostic\n" {
				t.Fatalf("lost output: %+v", out)
			}
			if syscall.Kill(pid, 0) != syscall.ESRCH || time.Since(start) > 2*time.Second {
				t.Errorf("late return or surviving child: %+v", out)
			}
			if kind == "exit" {
				if r.IsError || out.ExitCode != 7 {
					t.Fatalf("%+v", out)
				}
			} else if !r.IsError || out.ErrorKind != kind {
				t.Fatalf("%+v", out)
			}
		})
	}
}

func TestMacExecStartup(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runtimeDir, "broken"), []byte("#!/missing/interpreter\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s := execToolSession(t, Config{Workspace: t.TempDir(), RuntimeDirs: []string{runtimeDir}, ExecCommands: []string{"broken"}})
	r := fileToolCall(t, s, "exec", map[string]any{"command": "broken"})
	out := decodeExecResult(t, r)
	if !r.IsError || out.ErrorKind != "sandbox_startup" || out.ExitCode != -1 || out.Stdout != "" || out.Stderr != "" {
		t.Fatalf("%+v", out)
	}
}

func TestMacExecCleanup(t *testing.T) {
	// Force the confirmation deadline after signaling a background child.
	cmd := exec.Command(macPython, "-I", "-c", `import os,time,sys
os.write(3,b"1")
print("started",flush=True)
print("diagnostic",file=sys.stderr,flush=True)
if not os.fork():
 time.sleep(3)
 os._exit(0)
sys.exit(7)`)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	result, err := runMacCommand(t.Context(), cmd, 0)
	if !errors.Is(err, ErrCommandCleanup) || result.ExitCode != 7 || result.Stdout != "started\n" || result.Stderr != "diagnostic\n" {
		t.Fatalf("%+v %v", result, err)
	}
}

func TestMacExecSignalAndExit127(t *testing.T) {
	s := macSession(t, t.TempDir())
	for code, want := range map[string]int{"import sys;sys.exit(127)": 127, "import signal;signal.raise_signal(signal.SIGTERM)": 143} {
		r := fileToolCall(t, s, "exec", map[string]any{"command": "python3", "args": []string{"-c", "print('started',flush=True);" + code}})
		out := decodeExecResult(t, r)
		if r.IsError || out.ExitCode != want || out.Stdout != "started\n" {
			t.Fatalf("%+v", out)
		}
	}
}

func TestMacExecHostPolicy(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	t.Setenv("MCP_GRANTED", "snapshot")
	t.Setenv("MCP_PRIVATE", "secret")
	t.Setenv("PATH", root)
	writeFixture(t, dir, "data", "runtime")
	if err := os.WriteFile(filepath.Join(root, "local-only"), []byte("#!/bin/sh\nexit 0"), 0700); err != nil {
		t.Fatal(err)
	}
	s := execToolSession(t, Config{Workspace: root, RuntimeDirs: []string{dir}, ExecCommands: []string{"python3", "local-only"}, ExecEnv: []string{"MCP_GRANTED"}})
	t.Setenv("MCP_GRANTED", "changed")
	for _, name := range []string{"git", "local-only"} {
		r := fileToolCall(t, s, "exec", map[string]any{"command": name})
		if out := decodeExecResult(t, r); !r.IsError || out.ErrorKind != "parameter" {
			t.Fatalf("accepted %s: %+v", name, out)
		}
	}
	r := fileToolCall(t, s, "exec", map[string]any{"command": "python3", "args": []string{"-c", `import os,sys,pathlib
assert os.environ["MCP_GRANTED"]=="snapshot" and "MCP_PRIVATE" not in os.environ
assert os.getcwd() not in os.environ["PATH"].split(":")
p=pathlib.Path(sys.argv[1])/"data"
assert p.read_text()=="runtime"
try: p.write_text("changed")
except PermissionError: pass
else: raise AssertionError("runtime writable")
`, dir}})
	if out := decodeExecResult(t, r); r.IsError || out.ExitCode != 0 {
		t.Fatalf("%+v", out)
	}
}

func TestMacExecOfflineGo(t *testing.T) {
	cache, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOMODCACHE", cache)
	writeFixture(t, cache, "data", "cache")
	for _, grant := range []bool{false, true} {
		cfg := Config{Workspace: t.TempDir()}
		if grant {
			cfg.RuntimeDirs = []string{cache}
		}
		s := execToolSession(t, cfg)
		r := fileToolCall(t, s, "exec", map[string]any{"command": "go", "args": []string{"env", "GOROOT", "GOPROXY", "GOMODCACHE"}})
		out := decodeExecResult(t, r)
		lines := strings.Split(strings.TrimSpace(out.Stdout), "\n")
		if r.IsError || out.ExitCode != 0 || len(lines) != 3 || lines[0] == "" || lines[1] != "off" || (lines[2] == cache) != grant {
			t.Fatalf("grant=%t %+v", grant, out)
		}
		r = fileToolCall(t, s, "exec", map[string]any{"command": "python3", "args": []string{"-c", `import sys,pathlib
root,cache=map(pathlib.Path,sys.argv[1:3])
assert (root/"bin/go").is_file()
try: data=(cache/"data").read_text()
except PermissionError: assert sys.argv[3]=="false"
else: assert sys.argv[3]=="true" and data=="cache"
for d in [root,cache]:
 try: (d/"write-probe").touch()
 except PermissionError: pass
 else: raise AssertionError(d)
`, lines[0], cache, strconv.FormatBool(grant)}})
		if out := decodeExecResult(t, r); r.IsError || out.ExitCode != 0 {
			t.Fatalf("%+v", out)
		}
	}
}

func TestMacExecUnsupportedPolicies(t *testing.T) {
	for key, cfg := range map[string]Config{
		"discover_host_commands": {DiscoverHostCommands: true},
		"exec_caches":            {ExecCaches: []hostconfig.ExecCache{{Name: "cache", Directory: t.TempDir()}}},
		"exec_go_proxy":          {ExecGoProxy: "direct"},
	} {
		cfg.Workspace = t.TempDir()
		s := execToolSession(t, cfg)
		r := fileToolCall(t, s, "exec", map[string]any{"command": "git", "args": []string{"--version"}})
		if out := decodeExecResult(t, r); !r.IsError || out.ErrorKind != "sandbox_startup" || out.ExitCode != -1 || !strings.Contains(out.Error, key) {
			t.Fatalf("%s: %+v", key, out)
		}
	}
}

func TestMacExecSessionsUnavailable(t *testing.T) {
	s := macSession(t, t.TempDir())
	for _, name := range []string{"exec_start", "exec_poll", "exec_stop"} {
		args := map[string]any{"session_id": "unknown"}
		if name == "exec_start" {
			args = map[string]any{"command": "python3"}
		}
		r := fileToolCall(t, s, name, args)
		if !r.IsError || !strings.Contains(r.Content[0].(*sdk.TextContent).Text, "macOS") {
			t.Fatalf("%s: %+v", name, r)
		}
	}
}

// The descendant keeps forking briefly while the entry exits. No pipe
// remains open to alert the executor if a later generation survives.
func TestMacExecForkDuringCleanup(t *testing.T) {
	root := t.TempDir()
	s := macSession(t, root)
	r := fileToolCall(t, s, "exec", map[string]any{"command": "python3", "args": []string{"-c", `import os,time
from pathlib import Path
if os.fork():
 while not Path("pids").exists(): time.sleep(.001)
 os._exit(0)
os.close(1)
os.close(2)
with open("pids","a") as f:
 for i in range(12):
  print(os.getpid(),file=f,flush=True)
  if os.fork(): os._exit(0)
 time.sleep(.5)
 Path("late").touch()
`}})
	if out := decodeExecResult(t, r); r.IsError || out.ExitCode != 0 {
		t.Fatalf("%+v", out)
	}
	data, err := os.ReadFile(filepath.Join(root, "pids"))
	if err != nil || len(data) == 0 {
		t.Fatalf("missing child PIDs: %v", err)
	}
	for _, line := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(line)
		if err != nil || pid <= 1 || syscall.Kill(pid, 0) != syscall.ESRCH {
			t.Fatalf("child %q still present", line)
		}
	}
	time.Sleep(600 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(root, "late")); !os.IsNotExist(err) {
		t.Fatal("late descendant write")
	}
}
