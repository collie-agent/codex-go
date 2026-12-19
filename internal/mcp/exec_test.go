package mcp_test

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	mcp "github.com/collie-agent/codex-go/internal/mcp"
)

func TestCommandExecutorRejectsUnapprovedEntrypoints(t *testing.T) {
	executor, err := mcp.NewCommandExecutor()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sh", "/usr/bin/python3", "./git", "GIT", ""} {
		if _, err := executor.Execute(context.Background(), t.TempDir(), name, nil); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
}

func TestCommandExecutorFindsGoInRuntimeBin(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(runtimeDir, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runtimeDir, "bin", "go"), []byte("#!/bin/sh\nprintf go-runtime"), 0700); err != nil {
		t.Fatal(err)
	}
	executor, err := mcp.NewCommandExecutor(runtimeDir)
	if err != nil {
		t.Fatal(err)
	}
	result, err := executor.Execute(context.Background(), t.TempDir(), "go", nil)
	if err != nil || result.ExitCode != 0 || result.Stdout != "go-runtime" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestCommandExecutorAllowsGo(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runtimeDir, "go"), []byte("#!/bin/sh\nprintf go-ok"), 0700); err != nil {
		t.Fatal(err)
	}
	executor, err := mcp.NewCommandExecutor(runtimeDir)
	if err != nil {
		t.Fatal(err)
	}
	result, err := executor.Execute(context.Background(), t.TempDir(), "go", nil)
	if err != nil || result.ExitCode != 0 || result.Stdout != "go-ok" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestCommandExecutorAllowsRust(t *testing.T) {
	for _, name := range []string{"cargo", "rustc"} {
		t.Run(name, func(t *testing.T) {
			runtimeDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(runtimeDir, name), []byte("#!/bin/sh\nprintf rust-ok"), 0700); err != nil {
				t.Fatal(err)
			}
			executor, err := mcp.NewCommandExecutor(runtimeDir)
			if err != nil {
				t.Fatal(err)
			}
			result, err := executor.Execute(context.Background(), t.TempDir(), name, nil)
			if err != nil || result.ExitCode != 0 || result.Stdout != "rust-ok" {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}

func TestCommandExecutorWorkspaceReadWrite(t *testing.T) {
	executor, err := mcp.NewCommandExecutor()
	if err != nil {
		t.Fatal(err)
	}
	result, err := executor.Execute(context.Background(), t.TempDir(), "python3", []string{"-c", `import pathlib,sys
p=pathlib.Path('example.txt'); p.write_text('workspace data'); print(p.read_text()); print('diagnostic', file=sys.stderr); assert sys.stdin.read()==''; sys.exit(7)`})
	if err != nil {
		t.Fatal(err)
	}
	if result.Stdout != "workspace data\n" || result.Stderr != "diagnostic\n" || result.ExitCode != 7 {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestCommandExecutorSharesHostTmpReadWrite(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS isolates temporary directories")
	}
	executor, err := mcp.NewCommandExecutor()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/tmp", "codex-exec-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "shared")
	if err := os.WriteFile(file, []byte("host"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := executor.Execute(context.Background(), t.TempDir(), "python3", []string{"-c", `import pathlib,sys
p=pathlib.Path(sys.argv[1]); assert p.read_text() == 'host'; p.write_text('sandbox')`, file})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != "sandbox" {
		t.Fatalf("data=%q err=%v", data, err)
	}
}

func TestCommandExecutorTreatsCommandStderrAsOutput(t *testing.T) {
	executor, err := mcp.NewCommandExecutor()
	if err != nil {
		t.Fatal(err)
	}
	result, err := executor.Execute(context.Background(), t.TempDir(), "python3", []string{"-c", `import sys; sys.stderr.write('bwrap: command diagnostic\n'); sys.exit(1)`})
	if err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != 1 || result.Stderr != "bwrap: command diagnostic\n" {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestCommandExecutorRejectsSystemWorkspaces(t *testing.T) {
	executor, err := mcp.NewCommandExecutor()
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{"/", "/usr", "/usr/bin", "/etc", "/proc", "/dev", "/sys", "/run"} {
		t.Run(root, func(t *testing.T) {
			if _, err := executor.Execute(context.Background(), root, "python3", []string{"-c", "print('must not run')"}); err == nil {
				t.Fatalf("accepted system workspace %s", root)
			}
		})
	}
}

func TestCommandExecutorIsolatesHostResources(t *testing.T) {
	executor, err := mcp.NewCommandExecutor()
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	secretDir, err := os.MkdirTemp(home, ".codex-exec-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(secretDir)
	secret := filepath.Join(secretDir, "secret")
	if err := os.WriteFile(secret, []byte("host secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(workspace, "outside")); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	t.Setenv("SANDBOX_SECRET", "host token")
	t.Setenv("SSH_AUTH_SOCK", secret)
	t.Setenv("HTTPS_PROXY", "http://host.invalid")
	t.Setenv("PATH", workspace)
	script := `import os,pathlib,socket,sys
assert pathlib.Path.cwd() == pathlib.Path(sys.argv[1]).resolve()
for p in [sys.argv[2], 'outside']:
 try: pathlib.Path(p).read_text()
 except (FileNotFoundError, PermissionError): pass
 else: raise AssertionError('host secret visible')
for key in ['SANDBOX_SECRET', 'SSH_AUTH_SOCK', 'HTTPS_PROXY']:
 assert key not in os.environ, key
first='/Library/Developer/CommandLineTools/usr/bin' if sys.platform=='darwin' else '/usr/local/bin'
assert os.environ['PATH'].split(':')[:3] == [first, '/usr/bin', '/bin']
assert sys.argv[1] not in os.environ['PATH'].split(':')
assert pathlib.Path(os.environ['HOME']).is_dir()
assert not list(pathlib.Path(os.environ['HOME']).iterdir())
for fd in range(3, 32):
 try: os.fstat(fd)
 except OSError: pass
 else: raise AssertionError('inherited fd '+str(fd))
for address in [('127.0.0.1', int(sys.argv[3])), ('1.1.1.1', 53)]:
 s=socket.socket(); s.settimeout(0.2)
 try: s.connect(address)
 except OSError: pass
 else: raise AssertionError('network available')
 finally: s.close()
try: pathlib.Path('/usr/sandbox-write-probe').write_text('bad')
except OSError: pass
else: raise AssertionError('writable runtime')
print('isolated')`
	port := strings.Split(listener.Addr().String(), ":")[1]
	result, err := executor.Execute(context.Background(), workspace, "python3", []string{"-c", script, workspace, secret, port})
	if err != nil || result.ExitCode != 0 || result.Stdout != "isolated\n" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestCommandExecutorCleansBackgroundProcesses(t *testing.T) {
	executor, err := mcp.NewCommandExecutor()
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	result, err := executor.Execute(context.Background(), workspace, "python3", []string{"-c", `import os,time,pathlib
if os.fork()==0:
 os.setsid(); time.sleep(0.2); pathlib.Path('escaped').write_text('alive'); os._exit(0)
print('parent exited')`})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	result, err = executor.Execute(context.Background(), workspace, "python3", []string{"-c", `import pathlib,time; time.sleep(0.4); assert not pathlib.Path('escaped').exists(); print('clean')`})
	if err != nil || result.ExitCode != 0 || result.Stdout != "clean\n" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestCommandExecutorCancellationCleansProcessTree(t *testing.T) {
	executor, err := mcp.NewCommandExecutor()
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	timeout := 200 * time.Millisecond
	if runtime.GOOS == "darwin" {
		timeout = time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	result, err := executor.Execute(ctx, workspace, "python3", []string{"-u", "-c", `import os,time,pathlib
print('started')
if os.fork()==0:
 os.setsid(); time.sleep(0.5); pathlib.Path('escaped').write_text('alive'); os._exit(0)
time.sleep(20)`})
	if !errors.Is(err, context.DeadlineExceeded) || result.Stdout != "started\n" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	result, err = executor.Execute(context.Background(), workspace, "python3", []string{"-c", `import pathlib,time; time.sleep(0.6); assert not pathlib.Path('escaped').exists()`})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestCommandExecutorPreservesLargeOutput(t *testing.T) {
	executor, err := mcp.NewCommandExecutor()
	if err != nil {
		t.Fatal(err)
	}
	result, err := executor.Execute(context.Background(), t.TempDir(), "python3", []string{"-c", `import os; os.write(1,b'x'*1048576); os.write(2,b'y'*1048576)`})
	if err != nil || result.ExitCode != 0 || len(result.Stdout) != 1048576 || len(result.Stderr) != 1048576 {
		t.Fatalf("stdout=%d stderr=%d exit=%d err=%v", len(result.Stdout), len(result.Stderr), result.ExitCode, err)
	}
}

func TestCommandExecutorDoesNotResolveWorkspaceCommands(t *testing.T) {
	for _, dir := range []string{"/usr/bin", "/bin"} {
		if _, err := os.Stat(filepath.Join(dir, "tsx")); err == nil {
			t.Skip("tsx is installed in system PATH")
		}
	}
	executor, err := mcp.NewCommandExecutor()
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "tsx"), []byte("#!/bin/sh\nprintf hijacked"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", workspace)
	result, err := executor.Execute(context.Background(), workspace, "tsx", nil)
	if err == nil || !strings.Contains(err.Error(), "command unavailable in controlled PATH") || result.Stdout != "" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestCommandExecutorNormalizesWorkspaceSymlinks(t *testing.T) {
	executor, err := mcp.NewCommandExecutor()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "runtime")
	if err := os.Symlink("/usr", link); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.Execute(context.Background(), link, "python3", []string{"-c", "print('must not run')"}); err == nil {
		t.Fatal("accepted symlink to runtime")
	}
	workspace := t.TempDir()
	link = filepath.Join(t.TempDir(), "workspace")
	if err := os.Symlink(workspace, link); err != nil {
		t.Fatal(err)
	}
	result, err := executor.Execute(context.Background(), link, "python3", []string{"-c", `import pathlib,sys; assert pathlib.Path.cwd() == pathlib.Path(sys.argv[1]).resolve()`, workspace})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestCommandExecutorSupportsExplicitCancellation(t *testing.T) {
	executor, err := mcp.NewCommandExecutor()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := executor.Execute(ctx, t.TempDir(), "python3", []string{"-c", `print('must not run')`})
	if !errors.Is(err, context.Canceled) || result.Stdout != "" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestCommandExecutorAllowsGitMetadataAndFileDeletion(t *testing.T) {
	executor, err := mcp.NewCommandExecutor()
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	result, err := executor.Execute(context.Background(), workspace, "git", []string{"init", "--quiet"})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	result, err = executor.Execute(context.Background(), workspace, "python3", []string{"-c", `import pathlib,subprocess
p=pathlib.Path('discard'); p.write_text('one'); p.write_text('two'); p.unlink()
assert not p.exists()
subprocess.run(['git','config','example.key','workspace'],check=True)
assert subprocess.check_output(['git','config','example.key']) == b'workspace\n'
assert pathlib.Path('.git/config').is_file()`})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	result, err = executor.Execute(context.Background(), workspace, "python3", []string{"-c", `import pathlib,subprocess
pathlib.Path('tracked.txt').write_text('workspace git metadata is writable\n')
subprocess.run(['git','add','tracked.txt'],check=True)
subprocess.run(['git','-c','user.name=Sandbox Test','-c','user.email=sandbox@example.invalid','-c','commit.gpgsign=false','commit','--quiet','-m','test workspace write'],check=True)
assert subprocess.check_output(['git','show','HEAD:tracked.txt']) == b'workspace git metadata is writable\n'
assert subprocess.check_output(['git','status','--porcelain']) == b''`})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("git add/commit result=%+v err=%v", result, err)
	}
}
