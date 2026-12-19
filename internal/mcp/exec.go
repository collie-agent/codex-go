package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// CommandExecutor executes approved entrypoints inside a fresh sandbox.
type CommandExecutor struct {
	network     string
	environment []string
	gitIdentity []string
	bwrap       string
	path        []string
	mounts      []string
	runtime     []string
	goModCache  string
	caches      []cacheMount
	goProxy     string
	allowed     map[string]bool
	discovered  map[string]string
}

// CommandResult retains the complete stdout and stderr captured during execution.
type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Error classes let callers distinguish rejected inputs from a sandbox that
// could not be started, while retaining the underlying diagnostic.
var (
	ErrCommandParameter = errors.New("invalid command parameter")
	ErrSandboxStartup   = errors.New("sandbox startup failed")
	ErrCommandCleanup   = errors.New("sandbox cleanup failed")
)

// Keep runtime validation and actual system mounts on the same directory list.
var commandSystemDirs = [...]string{"/usr", "/bin", "/sbin", "/lib", "/lib64"}

// NewCommandExecutor fixes the trusted system PATH without requiring every
// approved entrypoint to be installed. Isolation failures never fall back to host execution.
func NewCommandExecutor(runtimeDirs ...string) (*CommandExecutor, error) {
	return newPlatformExecutor(Config{RuntimeDirs: runtimeDirs})
}

// Execute runs at the canonical Workspace root with a 5-minute deadline.
// Nonzero command exits are results; startup failures and interruption are errors.
// Captured output is retained on errors, and interruption wraps ctx.Err().
func (e *CommandExecutor) Execute(ctx context.Context, workspace, name string, args []string) (CommandResult, error) {
	return e.execute(ctx, workspace, name, args, nil)
}

// output streams session logs without retaining a second, unbounded copy.
func (e *CommandExecutor) execute(ctx context.Context, workspace, name string, args []string, output func(bool, []byte)) (CommandResult, error) {
	// Only entrypoint names are accepted; paths must never bypass controlled resolution.
	if !e.commandAllowed(name) {
		return CommandResult{}, fmt.Errorf("%w: unapproved command %q", ErrCommandParameter, name)
	}
	root, err := resolveWorkspace(workspace)
	if err != nil {
		return CommandResult{}, fmt.Errorf("%w: invalid workspace: %v", ErrCommandParameter, err)
	}
	if root == "/" {
		return CommandResult{}, fmt.Errorf("%w: root filesystem cannot be workspace", ErrCommandParameter)
	}
	for _, dir := range append(append([]string{}, e.mounts...), "/etc", "/proc", "/dev", "/sys", "/run") {
		if containsDirectory(root, dir) || containsDirectory(dir, root) {
			return CommandResult{}, fmt.Errorf("%w: workspace overlaps system runtime %s", ErrCommandParameter, dir)
		}
	}
	for _, cache := range e.caches {
		if containsDirectory(root, cache.source) || containsDirectory(cache.source, root) {
			return CommandResult{}, fmt.Errorf("%w: workspace overlaps persistent cache", ErrCommandParameter)
		}
	}
	// Resolve only from the immutable system PATH, never the caller's PATH or Workspace.
	executable := ""
	for _, dir := range e.path {
		candidate := filepath.Join(dir, name)
		info, statErr := os.Stat(candidate)
		if statErr == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			resolved, resolveErr := filepath.EvalSymlinks(candidate)
			if resolveErr != nil {
				continue
			}
			for _, mount := range e.mounts {
				if containsDirectory(mount, resolved) {
					executable = candidate
					break
				}
			}
			if executable != "" {
				break
			}
		}
	}
	if executable == "" {
		executable = e.discovered[name]
	}
	if executable == "" {
		return CommandResult{}, fmt.Errorf("%w: command unavailable in controlled PATH: %s", ErrCommandParameter, name)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return e.runSandbox(ctx, root, executable, args, output)
}

func containsDirectory(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Only execution time is bounded. There are no CPU,
// memory, process-count or disk quotas in this version.
type commandCapture struct {
	mu             sync.Mutex
	stdout, stderr bytes.Buffer
	output         func(bool, []byte)
}
type commandStream struct {
	capture *commandCapture
	stderr  bool
}

func (s commandStream) Write(data []byte) (int, error) {
	c := s.capture
	// stdout and stderr are copied concurrently; retain both streams in full.
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.output != nil {
		c.output(s.stderr, data)
		return len(data), nil
	}
	if s.stderr {
		return c.stderr.Write(data)
	}
	return c.stdout.Write(data)
}
