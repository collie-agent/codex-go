package mcp

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	macSandbox = "/usr/bin/sandbox-exec"
	macTools   = "/Library/Developer/CommandLineTools"
	macPython  = macTools + "/Library/Frameworks/Python3.framework/Versions/Current/Resources/Python.app/Contents/MacOS/Python"
)

//go:embed macos_exec.sb
var macProfile string

//go:embed macos_launcher.py
var macLauncher string

func newPlatformExecutor(config Config) (*CommandExecutor, error) {
	var unsupported []string
	if config.DiscoverHostCommands {
		unsupported = append(unsupported, "discover_host_commands")
	}
	if len(config.ExecCaches) > 0 {
		unsupported = append(unsupported, "exec_caches")
	}
	if defaultGoProxy(config.ExecGoProxy) != "off" {
		unsupported = append(unsupported, "exec_go_proxy")
	}
	if len(unsupported) > 0 {
		return nil, fmt.Errorf("%w: unsupported on macOS: %s", ErrSandboxStartup, strings.Join(unsupported, ", "))
	}
	for _, program := range []string{macSandbox, macPython} {
		if _, err := exec.LookPath(program); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrSandboxStartup, err)
		}
	}
	e := &CommandExecutor{
		path:   []string{macTools + "/usr/bin", "/usr/bin", "/bin"},
		mounts: []string{macTools, "/usr/bin", "/usr/lib", "/bin", "/System/Library", "/private/etc"},
	}
	dirs, err := validateRuntimeDirs(config.RuntimeDirs, e.mounts)
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		if strings.Contains(dir, ":") {
			return nil, fmt.Errorf("runtime_dirs cannot contain ':' on macOS: %q", dir)
		}
		e.path = append(e.path, dir, filepath.Join(dir, "bin"))
	}
	e.runtime = dirs
	e.configureMacGo()
	e.mounts = append(e.mounts, e.runtime...)
	e.gitIdentity, err = readGitIdentity()
	return e, err
}

func (e *CommandExecutor) configureMacGo() {
	root, err := filepath.EvalSymlinks(runtime.GOROOT())
	if err != nil || !filepath.IsAbs(root) || root == "/" || strings.Contains(root, ":") {
		return
	}
	goBin := filepath.Join(root, "bin", "go")
	if _, err := exec.LookPath(goBin); err != nil {
		return
	}
	// An external module cache needs an exact, explicit runtime grant.
	if len(e.runtime) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, goBin, "env", "GOMODCACHE")
		cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOPROXY=off")
		if out, err := cmd.Output(); err == nil {
			if cache, err := filepath.EvalSymlinks(strings.TrimSpace(string(out))); err == nil && slices.Contains(e.runtime, cache) {
				e.goModCache = cache
			}
		}
	}
	e.path = append(e.path, filepath.Join(root, "bin"))
	if !slices.Contains(e.runtime, root) {
		e.runtime = append(e.runtime, root)
	}
}

func (e *CommandExecutor) macEnvironment(private string) (string, error) {
	home, tmp := filepath.Join(private, "home"), filepath.Join(private, "tmp")
	for _, dir := range []string{home, tmp} {
		if err := os.Mkdir(dir, 0700); err != nil {
			return "", err
		}
	}
	env := map[string]string{
		"PATH": strings.Join(e.path, ":"), "HOME": home, "TMPDIR": tmp,
		"XDG_CACHE_HOME": home + "/.cache", "LANG": "en_US.UTF-8",
		"GIT_CONFIG_NOSYSTEM": "1", "PYTHONDONTWRITEBYTECODE": "1",
		"GOPROXY": "off", "GOSUMDB": "off", "GOTOOLCHAIN": "local",
	}
	if e.goModCache != "" {
		env["GOMODCACHE"] = e.goModCache
	}
	for _, values := range [][]string{e.environment, e.gitIdentity} {
		for _, pair := range values {
			name, value, _ := strings.Cut(pair, "=")
			env[name] = value
		}
	}
	data, err := json.Marshal(env)
	return string(data), err
}

func (e *CommandExecutor) runSandbox(ctx context.Context, root, executable string, args []string, output func(bool, []byte)) (CommandResult, error) {
	if output != nil {
		return CommandResult{}, fmt.Errorf("process sessions are not supported on macOS")
	}
	private, err := os.MkdirTemp("", "mac-exec-")
	if err != nil {
		return CommandResult{}, err
	}
	defer os.RemoveAll(private)
	private, err = filepath.EvalSymlinks(private)
	if err != nil {
		return CommandResult{}, err
	}
	env, err := e.macEnvironment(private)
	if err != nil {
		return CommandResult{}, err
	}
	if filepath.Base(executable) == "go" {
		// Go telemetry attempts to create a detached background process. Disable
		// it only in this command's private HOME, leaving the host untouched.
		dir := filepath.Join(private, "home", "Library", "Application Support", "go", "telemetry")
		if err := os.MkdirAll(dir, 0700); err != nil {
			return CommandResult{}, err
		}
		if err := os.WriteFile(filepath.Join(dir, "mode"), []byte("off\n"), 0600); err != nil {
			return CommandResult{}, err
		}
	}
	argv, err := e.macSandboxArgs(root, private)
	if err != nil {
		return CommandResult{ExitCode: -1}, err
	}
	// The system Python shim uses posix_spawn, which the policy must deny.
	if executable == macTools+"/usr/bin/python3" {
		executable = macPython
	}
	argv = append(argv, macPython, "-I", "-B", "-S", "-c", macLauncher, executable)
	cmd := exec.CommandContext(ctx, macSandbox, append(argv, args...)...)
	cmd.Dir = root
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + private + "/home", "TMPDIR=" + private + "/tmp", "COMMAND_ENV=" + env}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return runMacCommand(ctx, cmd, time.Second)
}

func (e *CommandExecutor) macSandboxArgs(root, private string) ([]string, error) {
	// Only parameter names enter the profile. Paths remain literal data.
	profile := macProfile
	if e.network == "host" {
		// Keep named Unix sockets blocked except for the system DNS resolver.
		// An unrestricted network grant would also expose local services like Docker.
		profile += `
(allow network-outbound (remote ip))
(allow network-bind network-inbound (local ip))
(allow network-outbound (literal "/private/var/run/mDNSResponder"))
`
	}
	argv := []string{"-D", "WORK=" + root, "-D", "PRIVATE=" + private}
	// Git stats each parent of the workspace. Permit only the exact
	// ancestors' metadata, without exposing their contents or siblings.
	for dir, i := filepath.Dir(root), 0; dir != "/"; dir, i = filepath.Dir(dir), i+1 {
		key := fmt.Sprintf("PARENT%d", i)
		argv = append(argv, "-D", key+"="+dir)
		profile += fmt.Sprintf("\n(allow file-read-metadata (literal (param %q)))", key)
	}
	for i, dir := range e.runtime {
		// Recheck grants before use. A replaced symlink must not redirect a grant.
		current, err := resolveWorkspace(dir)
		if err != nil || current != dir {
			return nil, fmt.Errorf("%w: runtime directory changed: %s", ErrSandboxStartup, dir)
		}
		key := fmt.Sprintf("RUNTIME%d", i)
		argv = append(argv, "-D", key+"="+dir)
		profile += fmt.Sprintf("\n(allow file-read* file-map-executable (subpath (param %q)))", key)
	}
	return append(argv, "-p", profile), nil
}

// Own all readers so Wait observes the entry's exit even with inherited writers.
type macPipe struct {
	reader, writer *os.File
	data           bytes.Buffer
	done           chan error
}

func openMacPipe() (*macPipe, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	p := &macPipe{reader: r, writer: w, done: make(chan error, 1)}
	go func() { _, err := io.Copy(&p.data, r); p.done <- err }()
	return p, nil
}

func (p *macPipe) close() { p.writer.Close(); p.reader.Close() }

func runMacCommand(ctx context.Context, cmd *exec.Cmd, budget time.Duration) (CommandResult, error) {
	var pipes [3]*macPipe
	for i := range pipes {
		p, err := openMacPipe()
		if err != nil {
			return CommandResult{ExitCode: -1}, err
		}
		defer p.close()
		pipes[i] = p
	}
	cmd.Stdout, cmd.Stderr = pipes[0].writer, pipes[1].writer
	cmd.ExtraFiles = []*os.File{pipes[2].writer}
	if err := cmd.Start(); err != nil {
		return CommandResult{ExitCode: -1}, err
	}
	for _, p := range pipes {
		p.writer.Close()
	}
	waitErr := cmd.Wait()
	cleanup := reapMacGroup(cmd.Process.Pid, budget)
	deadline := time.Now().Add(time.Second)
	for _, p := range pipes {
		if err := p.reader.SetReadDeadline(deadline); err != nil {
			p.reader.Close()
		}
		if err := <-p.done; err != nil && cleanup == nil {
			cleanup = err
		}
	}
	result := CommandResult{Stdout: pipes[0].data.String(), Stderr: pipes[1].data.String(), ExitCode: cmd.ProcessState.ExitCode()}
	return classifyMacExit(result, pipes[2].data.String() == "1", ctx.Err(), waitErr, cleanup)
}

func classifyMacExit(result CommandResult, started bool, interrupted, waitErr, cleanup error) (CommandResult, error) {
	if cleanup != nil {
		return result, fmt.Errorf("%w: %v", ErrCommandCleanup, cleanup)
	}
	if interrupted != nil {
		return result, interrupted
	}
	if !started || result.ExitCode < 0 {
		return CommandResult{ExitCode: -1}, fmt.Errorf("%w: launcher: %v: %s", ErrSandboxStartup, waitErr, result.Stderr)
	}
	return result, nil
}

// The profile denies all group/session changes. A kernel group lookup covers
// concurrent forks without racing a userspace snapshot of individual PIDs.
func reapMacGroup(pgid int, budget time.Duration) error {
	deadline := time.Now().Add(budget)
	for {
		err := syscall.Kill(-pgid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return nil
		}
		// A dying group may briefly return EPERM. Only ESRCH confirms teardown.
		if err != nil && err != syscall.EPERM {
			return err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("process group %d exit unconfirmed", pgid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
