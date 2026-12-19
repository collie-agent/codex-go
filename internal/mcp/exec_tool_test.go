package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func execToolSession(t *testing.T, config Config) *sdk.ClientSession {
	t.Helper()
	server := sdk.NewServer(&sdk.Implementation{Name: "exec-test"}, nil)
	cleanup, err := RegisterToolsWithCleanup(server, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	return connectExecTestServer(t, server)
}

func connectExecTestServer(t *testing.T, server *sdk.Server) *sdk.ClientSession {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ct, st := sdk.NewInMemoryTransports()
	go func() { _ = server.Run(ctx, st) }()
	session, err := sdk.NewClient(&sdk.Implementation{Name: "client"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func decodeExecResult(t *testing.T, result *sdk.CallToolResult) execToolResult {
	t.Helper()
	encoded, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out execToolResult
	if err := json.Unmarshal(encoded, &out); err != nil {
		t.Fatal(err)
	}
	if len(result.Content) != 1 {
		t.Fatalf("missing text fallback: %#v", result)
	}
	var text execToolResult
	if err := json.Unmarshal([]byte(result.Content[0].(*sdk.TextContent).Text), &text); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out, text) {
		t.Fatal("structured result and text differ")
	}
	return out
}

func TestExecToolRunsAtWorkspaceAndReturnsNonzeroExit(t *testing.T) {
	workspace := t.TempDir()
	session := execToolSession(t, Config{Workspace: workspace})
	result := fileToolCall(t, session, "exec", map[string]any{"command": "python3", "args": []string{"-c", `import pathlib,sys
pathlib.Path('artifact').write_text('created')
print('out'); print('err',file=sys.stderr); sys.exit(7)`}})
	out := decodeExecResult(t, result)
	if result.IsError || out.ExitCode != 7 || out.Stdout != "out\n" || out.Stderr != "err\n" || out.ErrorKind != "" {
		t.Fatalf("unexpected result: %+v isError=%v", out, result.IsError)
	}
	if data, err := os.ReadFile(filepath.Join(workspace, "artifact")); err != nil || string(data) != "created" {
		t.Fatalf("artifact=%q err=%v", data, err)
	}
	result = fileToolCall(t, session, "exec", map[string]any{"command": "python3"})
	if out := decodeExecResult(t, result); result.IsError || out.ExitCode != 0 || out.Stdout != "" {
		t.Fatalf("omitted args or stdin EOF failed: %+v", out)
	}
}

func TestExecToolRejectsInvalidInputs(t *testing.T) {
	session := execToolSession(t, Config{Workspace: t.TempDir()})
	for _, args := range []map[string]any{
		{}, {"command": 1}, {"command": "git", "args": "status"},
		{"command": "git", "args": nil}, {"command": "git", "args": []any{1}},
		{"command": "git", "cwd": "/"}, {"command": "git", "env": map[string]string{"HOME": "/"}},
		{"command": "git", "runtime_dirs": []string{"/"}},
	} {
		if result := fileToolCall(t, session, "exec", args); !result.IsError {
			t.Errorf("accepted invalid arguments: %#v", args)
		}
	}
	for _, command := range []string{"sh", "/usr/bin/git", "git status", ""} {
		result := fileToolCall(t, session, "exec", map[string]any{"command": command})
		out := decodeExecResult(t, result)
		if !result.IsError || out.ErrorKind != "parameter" || out.ExitCode != -1 || out.Error == "" {
			t.Errorf("command=%q unexpected result: %+v", command, out)
		}
	}
}

func TestExecToolUsesHostConfiguredRuntime(t *testing.T) {
	runtimeDir := t.TempDir()
	writeFixture(t, runtimeDir, "data", "runtime")
	session := execToolSession(t, Config{Workspace: t.TempDir(), RuntimeDirs: []string{runtimeDir}})
	result := fileToolCall(t, session, "exec", map[string]any{"command": "python3", "args": []string{"-c", `import pathlib,sys
p=pathlib.Path(sys.argv[1])
assert p.read_text() == 'runtime'
try: p.write_text('changed')
except OSError: pass
else: raise AssertionError('runtime writable')
print('ok')`, filepath.Join(runtimeDir, "data")}})
	if out := decodeExecResult(t, result); result.IsError || out.ExitCode != 0 || out.Stdout != "ok\n" {
		t.Fatalf("runtime unavailable: %+v", out)
	}
}

func TestExecToolStartupFailureLeavesFileToolsAvailable(t *testing.T) {
	workspace := t.TempDir()
	writeFixture(t, workspace, "file", "data")
	// Invalid host runtime configuration must not prevent tool discovery or
	// ordinary file operations, but exec must never fall back to host execution.
	session := execToolSession(t, Config{Workspace: workspace, ExecCommands: []string{"python3"}, RuntimeDirs: []string{filepath.Join(t.TempDir(), "missing")}})
	result := fileToolCall(t, session, "exec", map[string]any{"command": "python3", "args": []string{"-c", "print('must not run')"}})
	out := decodeExecResult(t, result)
	if !result.IsError || out.ErrorKind != "sandbox_startup" || out.ExitCode != -1 || out.Stdout != "" || out.Error == "" {
		t.Fatalf("unexpected startup failure: %+v", out)
	}
	for _, command := range []string{"git", "/usr/bin/git"} {
		rejected := fileToolCall(t, session, "exec", map[string]any{"command": command})
		if out := decodeExecResult(t, rejected); !rejected.IsError || out.ErrorKind != "parameter" || out.ExitCode != -1 {
			t.Fatalf("expected parameter for %q even when startup fails: %+v", command, out)
		}
	}
	if result := fileToolCall(t, session, "read_file", map[string]any{"path": "file"}); result.IsError {
		t.Fatalf("file tool unavailable: %#v", result)
	}
}

func TestExecToolTimeoutPreservesOutput(t *testing.T) {
	timeout := 300 * time.Millisecond
	if runtime.GOOS == "darwin" {
		// Include the macOS sandbox and launcher startup time.
		timeout = time.Second
	}
	session := execToolSession(t, Config{Workspace: t.TempDir(), Timeout: timeout})
	result := fileToolCall(t, session, "exec", map[string]any{"command": "python3", "args": []string{"-u", "-c", "print('started'); import time; time.sleep(20)"}})
	out := decodeExecResult(t, result)
	if !result.IsError || out.ErrorKind != "timeout" || out.Stdout != "started\n" || out.Error == "" {
		t.Fatalf("unexpected timeout: %+v", out)
	}
}

func TestExecToolCleanupFailurePreservesCommandResult(t *testing.T) {
	config := Config{Workspace: t.TempDir(), Timeout: 5 * time.Second}
	server := sdk.NewServer(&sdk.Implementation{Name: "exec-test"}, nil)
	registerSyncExecTool(server, config.Workspace, config, func(context.Context, string, string, []string) (CommandResult, error) {
		return CommandResult{Stdout: "started\n", Stderr: "diagnostic\n", ExitCode: 7},
			fmt.Errorf("%w: descendant exit could not be confirmed", ErrCommandCleanup)
	}, nil)
	session := connectExecTestServer(t, server)
	result := fileToolCall(t, session, "exec", map[string]any{"command": "git", "args": []string{"--version"}})
	out := decodeExecResult(t, result)
	if !result.IsError || out.ErrorKind != "cleanup" || out.ExitCode != 7 || out.Stdout != "started\n" || out.Stderr != "diagnostic\n" {
		t.Fatalf("cleanup failure discarded command result: %+v isError=%v", out, result.IsError)
	}
	if !strings.Contains(out.Error, "descendant exit could not be confirmed") {
		t.Fatalf("missing cleanup diagnostic: %q", out.Error)
	}
}

func TestExecToolReturnsCompleteEscapedOutput(t *testing.T) {
	session := execToolSession(t, Config{Workspace: t.TempDir()})
	result := fileToolCall(t, session, "exec", map[string]any{"command": "python3", "args": []string{"-c", `import os
os.write(1, ('界\x00"\\'*200000).encode())
os.write(2, b'err')`}})
	out := decodeExecResult(t, result)
	if _, exists := result.StructuredContent.(map[string]any)["truncated"]; exists {
		t.Fatal("exec response still contains truncated")
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError || out.ExitCode != 0 || out.Stdout != strings.Repeat("界\x00\"\\", 200000) || out.Stderr != "err" || len(encoded) <= maxResponseBytes {
		t.Fatalf("unexpected large output: isError=%v exit=%d stdout=%d bytes=%d", result.IsError, out.ExitCode, len(out.Stdout), len(encoded))
	}
}

func TestExecToolDiscoversWhitelistedHostCommand(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS rejects automatic discovery")
	}
	runtimeDir := t.TempDir()
	launcher := filepath.Join(runtimeDir, "poetry")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nprintf discovered"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", runtimeDir)
	session := execToolSession(t, Config{Workspace: t.TempDir(), DiscoverHostCommands: true, ExecCommands: []string{"poetry"}})
	result := fileToolCall(t, session, "exec", map[string]any{"command": "poetry"})
	out := decodeExecResult(t, result)
	if result.IsError || out.ExitCode != 0 || out.Stdout != "discovered" {
		t.Fatalf("result=%+v", out)
	}
}

func TestExecToolReportsAndEnforcesHostPolicy(t *testing.T) {
	t.Setenv("CODEX_TDD_EXEC_ENV", "private-test-value")
	session := execToolSession(t, Config{Workspace: t.TempDir(), ExecNetwork: "host", ExecEnv: []string{"CODEX_TDD_EXEC_ENV"}})
	listed, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range listed.Tools {
		if tool.Name != "exec" {
			continue
		}
		if !strings.Contains(tool.Description, "Network mode: host") || !strings.Contains(tool.Description, "CODEX_TDD_EXEC_ENV") || strings.Contains(tool.Description, "private-test-value") {
			t.Fatalf("exec policy missing or value exposed in tool description")
		}
	}
	result := fileToolCall(t, session, "exec", map[string]any{"command": "python3", "args": []string{"-c", `import os; assert os.environ['CODEX_TDD_EXEC_ENV'] == 'private-test-value'; print('authorized')`}})
	out := decodeExecResult(t, result)
	if result.IsError || out.ExitCode != 0 || out.Stdout != "authorized\n" {
		t.Fatalf("result=%+v", out)
	}
	for _, override := range []map[string]any{
		{"command": "python3", "exec_network": "host"},
		{"command": "python3", "exec_env": []string{"HOME"}},
	} {
		if result := fileToolCall(t, session, "exec", override); !result.IsError {
			t.Fatal("tool call changed host authorization")
		}
	}
}
