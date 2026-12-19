package agent

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/collie-agent/codex-go/internal/config"
	state "github.com/collie-agent/codex-go/internal/context"
	"github.com/collie-agent/codex-go/internal/testutil"
)

func TestReactFollowupModificationAfterFailedVerification(t *testing.T) {
	workspace := t.TempDir()
	// 首次修改修复包名但保留未定义变量，第二次修改后验证才通过。
	if err := os.WriteFile(filepath.Join(workspace, "main.go"), []byte("package old\nvar value = broken\n"), 0600); err != nil {
		t.Fatal(err)
	}
	policy := config.DefaultExplorationBudget()
	policy.InitialTurns = 1
	durable, err := runCommandExploration(t, workspace, [][]any{
		modificationHandoff(),
		modificationTool("first-edit", "exec", map[string]any{"command": "sed", "args": testutil.SedInPlace("s/package old/package main/", "main.go")}),
		modificationTool("failing-test", "exec", map[string]any{"command": "go", "args": []string{"test", "main.go"}}),
		modificationTool("investigate-failure", "read_file", map[string]string{"path": "main.go"}),
		{observationMessage(`{"exploration":{"choice":"implement","target":"main.go: define value","target_files":["main.go"],"evidence":"go test reports undefined broken; source confirms initializer","next_operation":"replace broken with 1"}}`)},
		modificationTool("second-edit", "exec", map[string]any{"command": "sed", "args": testutil.SedInPlace("s/value = broken/value = 1/", "main.go")}),
		modificationTool("passing-test", "exec", map[string]any{"command": "go", "args": []string{"test", "main.go"}}),
		{observationMessage(`{"status":"completed","answer":"fixed and verified"}`)},
	}, policy)
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(workspace, "main.go"))
	if err != nil || string(content) != "package main\nvar value = 1\n" {
		t.Fatalf("content=%q err=%v", content, err)
	}
	var saved struct {
		Exploration struct {
			Used, Extensions     int
			Handoffs             []struct{ Target string }
			ModificationEvidence []struct{ Handoff int }
		}
	}
	if err := json.Unmarshal(durable.ExecutionProgress, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Exploration.Used != 1 || saved.Exploration.Extensions != 0 || len(saved.Exploration.Handoffs) != 2 || len(saved.Exploration.ModificationEvidence) != 2 {
		t.Fatalf("followup progress=%s", durable.ExecutionProgress)
	}
	if saved.Exploration.Handoffs[0].Target != "main.go: requested change" || saved.Exploration.Handoffs[1].Target != "main.go: define value" || saved.Exploration.ModificationEvidence[0].Handoff != 1 || saved.Exploration.ModificationEvidence[1].Handoff != 2 {
		t.Fatalf("handoff evidence=%s", durable.ExecutionProgress)
	}
	if len(durable.ToolExecutions) != 5 {
		t.Fatalf("executed tools=%d", len(durable.ToolExecutions))
	}
	for _, check := range []struct{ index, exitCode int }{{1, 1}, {4, 0}} {
		var blocks []struct{ Text string }
		if err := json.Unmarshal([]byte(durable.ToolExecutions[check.index].Result), &blocks); err != nil || len(blocks) != 1 {
			t.Fatalf("verification result=%v err=%v", blocks, err)
		}
		var command struct {
			ExitCode *int `json:"exit_code"`
		}
		if err := json.Unmarshal([]byte(blocks[0].Text), &command); err != nil || command.ExitCode == nil || *command.ExitCode != check.exitCode {
			t.Fatalf("verification exit=%v expected=%d err=%v", command.ExitCode, check.exitCode, err)
		}
	}
}

func TestReactFollowupWindowCannotReuseFirstModification(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "main.go"), []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	policy := config.DefaultExplorationBudget()
	policy.ModificationWindowTurns = 1
	durable := &state.DurableState{ExecutionID: "followup-window", Goal: "fix main.go", CompletionCriteria: []string{"changed"}}
	err := runModificationScript(t, workspace, durable, policy, [][]any{
		modificationHandoff(),
		modificationTool("first-patch", "apply_patch", map[string]string{"patch": "--- main.go\n+++ main.go\n@@ -1 +1 @@\n-old\n+new\n"}),
		modificationHandoff(),
		modificationTool("empty-followup", "apply_patch", map[string]string{"patch": "--- main.go\n+++ main.go\n@@ -1 +1 @@\n-new\n+new\n"}),
	})
	if err == nil || !strings.Contains(err.Error(), "modification window exhausted") {
		t.Fatalf("err=%v", err)
	}
	var saved struct {
		Exploration struct {
			Handoffs              []any
			ModificationLeft      int
			ModificationConfirmed bool
			ModificationEvidence  []struct{ Handoff int }
		}
	}
	if err := json.Unmarshal(durable.ExecutionProgress, &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Exploration.Handoffs) != 2 || saved.Exploration.ModificationLeft != 0 || saved.Exploration.ModificationConfirmed || len(saved.Exploration.ModificationEvidence) != 1 || saved.Exploration.ModificationEvidence[0].Handoff != 1 {
		t.Fatalf("progress=%s", durable.ExecutionProgress)
	}
}

func TestReactSmallPatchDoesNotExemptFurtherInvestigation(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "main.go"), []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	policy := config.DefaultExplorationBudget()
	policy.InitialTurns = 1
	durable := &state.DurableState{ExecutionID: "small-patch", Goal: "fix main.go", CompletionCriteria: []string{"changed"}}
	err := runModificationScript(t, workspace, durable, policy, [][]any{
		modificationHandoff(),
		modificationTool("patch", "apply_patch", map[string]string{"patch": "--- main.go\n+++ main.go\n@@ -1 +1 @@\n-old\n+new\n"}),
		modificationTool("allowed-read", "read_file", map[string]string{"path": "main.go"}),
		modificationTool("blocked-list", "list_dir", map[string]string{"path": "."}),
		modificationTool("blocked-read", "read_file", map[string]string{"path": "main.go"}),
	})
	if err == nil || !strings.Contains(err.Error(), "exploration budget returned unexpected tool calls") {
		t.Fatalf("err=%v", err)
	}
	var saved struct {
		Exploration struct {
			Used, Invalid                  int
			Pending, ModificationConfirmed bool
		}
	}
	if err := json.Unmarshal(durable.ExecutionProgress, &saved); err != nil {
		t.Fatal(err)
	}
	if len(durable.ToolExecutions) != 2 || saved.Exploration.Used != 1 || saved.Exploration.Invalid != 1 || !saved.Exploration.Pending || !saved.Exploration.ModificationConfirmed {
		t.Fatalf("progress=%s tools=%d", durable.ExecutionProgress, len(durable.ToolExecutions))
	}
}

func TestReactFollowupExtensionsShareOriginalLimit(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "main.go"), []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	policy := config.DefaultExplorationBudget()
	policy.InitialTurns, policy.ExtensionTurns, policy.MaxExtensions = 1, 1, 1
	extend := []any{observationMessage(`{"exploration":{"choice":"extend","gap":"missing caller context","blocking_reason":"cannot choose fix without caller","investigation":"read caller","investigation_paths":["."],"exit_condition":"caller identified"}}`)}
	durable := &state.DurableState{ExecutionID: "followup-extensions", Goal: "fix main.go", CompletionCriteria: []string{"changed"}}
	err := runModificationScript(t, workspace, durable, policy, [][]any{
		modificationHandoff(),
		modificationTool("first-patch", "apply_patch", map[string]string{"patch": "--- main.go\n+++ main.go\n@@ -1 +1 @@\n-old\n+new\n"}),
		modificationTool("first-read", "read_file", map[string]string{"path": "main.go"}),
		extend,
		modificationTool("second-read", "list_dir", map[string]string{"path": "."}),
		modificationHandoff(),
		modificationTool("second-patch", "apply_patch", map[string]string{"patch": "--- main.go\n+++ main.go\n@@ -1 +1 @@\n-new\n+fixed\n"}),
		extend,
		extend,
	})
	if err == nil || !strings.Contains(err.Error(), "extension limit exhausted") {
		t.Fatalf("err=%v", err)
	}
	var saved struct {
		Exploration struct {
			Used, Extensions, Invalid int
			Handoffs                  []any
			ModificationEvidence      []struct{ Handoff int }
			Rejection                 string
		}
	}
	if err := json.Unmarshal(durable.ExecutionProgress, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Exploration.Used != 2 || saved.Exploration.Extensions != 1 || saved.Exploration.Invalid != 2 || len(saved.Exploration.Handoffs) != 2 || len(saved.Exploration.ModificationEvidence) != 2 || saved.Exploration.ModificationEvidence[1].Handoff != 2 || !strings.Contains(saved.Exploration.Rejection, "extension limit exhausted") || len(durable.ToolExecutions) != 4 {
		t.Fatalf("progress=%s tools=%d", durable.ExecutionProgress, len(durable.ToolExecutions))
	}
}

func TestReactRepeatedFollowupHandoffCannotRefreshWindow(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "main.go"), []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	durable := &state.DurableState{ExecutionID: "repeat-followup", Goal: "fix main.go", CompletionCriteria: []string{"changed"}}
	err := runModificationScript(t, workspace, durable, config.DefaultExplorationBudget(), [][]any{
		modificationHandoff(),
		modificationTool("first-patch", "apply_patch", map[string]string{"patch": "--- main.go\n+++ main.go\n@@ -1 +1 @@\n-old\n+new\n"}),
		modificationHandoff(),
		modificationTool("no-op-followup", "apply_patch", map[string]string{"patch": "--- main.go\n+++ main.go\n@@ -1 +1 @@\n-new\n+new\n"}),
		modificationHandoff(),
		modificationHandoff(),
	})
	if err == nil || !strings.Contains(err.Error(), "modification window exhausted") {
		t.Fatalf("err=%v", err)
	}
	var saved struct {
		Exploration struct {
			Used, ModificationLeft int
			Handoffs               []any
			ModificationConfirmed  bool
		}
	}
	if err := json.Unmarshal(durable.ExecutionProgress, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Exploration.Used != 0 || saved.Exploration.ModificationLeft != 0 || len(saved.Exploration.Handoffs) != 2 || saved.Exploration.ModificationConfirmed || len(durable.ToolExecutions) != 2 {
		t.Fatalf("progress=%s tools=%d", durable.ExecutionProgress, len(durable.ToolExecutions))
	}
}

func TestVerifiedFollowupUsesActualNextOperation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		modify      bool
		handoffs    int
		finalTarget string
	}{{"wider verification", false, 1, "main.go"}, {"subsequent edit", true, 2, "main.go"}, {"failed regression", false, 2, "missing.go"}} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			if err := os.WriteFile(filepath.Join(workspace, "main.go"), []byte("package old\n"), 0600); err != nil {
				t.Fatal(err)
			}
			policy := config.DefaultExplorationBudget()
			policy.InitialTurns = 1
			script := [][]any{
				modificationTool("inspect", "read_file", map[string]string{"path": "main.go"}),
				modificationHandoff(),
				modificationTool("patch", "apply_patch", map[string]string{"patch": "--- main.go\n+++ main.go\n@@ -1 +1 @@\n-package old\n+package main\n"}),
				modificationTool("target-test", "exec", map[string]any{"command": "go", "args": []string{"test", "main.go"}}),
				modificationHandoff(),
			}
			if tc.modify {
				script = append(script, modificationTool("followup-patch", "apply_patch", map[string]string{"patch": "--- main.go\n+++ main.go\n@@ -1 +1,2 @@\n package main\n+var value = 1\n"}))
			}
			script = append(script, modificationTool("final-test", "exec", map[string]any{"command": "go", "args": []string{"test", "-count=1", tc.finalTarget}}), []any{observationMessage(`{"status":"completed","answer":"verified"}`)})
			durable, err := runCommandExploration(t, workspace, script, policy)
			if tc.finalTarget == "missing.go" {
				if err == nil || !strings.Contains(err.Error(), "verification failed after confirmed target modification") {
					t.Fatalf("accepted completion after failed regression: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var progress executionProgress
			if err := json.Unmarshal(durable.ExecutionProgress, &progress); err != nil {
				t.Fatal(err)
			}
			e := progress.Exploration
			if len(e.Handoffs) != tc.handoffs || len(e.ModificationEvidence) != tc.handoffs || e.VerifiedFollowup != nil || e.latestVerification(durable.ToolExecutions) != verificationPassed {
				t.Fatalf("unexpected final state: %s", durable.ExecutionProgress)
			}
		})
	}
}

func TestReactAdditionalVerificationAfterFailedFullSuite(t *testing.T) {
	workspace := t.TempDir()
	for path, contents := range map[string]string{
		"go.mod":       "module example.com/followup\n\ngo 1.24\n",
		"main.go":      "package main\nvar fixed = false\n",
		"main_test.go": "package main\nimport \"testing\"\nfunc TestTarget(t *testing.T) { if !fixed { t.Fatal(\"not fixed\") } }\nfunc TestOther(t *testing.T) { t.Fatal(\"full suite failure\") }\n",
	} {
		if err := os.WriteFile(filepath.Join(workspace, path), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "--quiet"}, {"add", "main.go"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = workspace
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %v %s", err, output)
		}
	}
	policy := config.DefaultExplorationBudget()
	policy.InitialTurns = 1
	verification := modificationTool("target-test", "exec", map[string]any{"command": "go", "args": []string{"test", ".", "-run", "^TestTarget$"}})
	verification = append(verification, modificationTool("status", "exec", map[string]any{"command": "git", "args": []string{"status", "--short"}})...)
	durable, err := runCommandExploration(t, workspace, [][]any{
		modificationTool("inspect", "read_file", map[string]string{"path": "main.go"}),
		modificationHandoff(),
		modificationTool("patch", "apply_patch", map[string]string{"patch": "--- main.go\n+++ main.go\n@@ -1 +1 @@\n package main\n-var fixed = false\n+var fixed = true\n"}),
		modificationTool("full-suite", "exec", map[string]any{"command": "go", "args": []string{"test", "./..."}}),
		modificationTool("unknown-result", "read_tool_result", map[string]any{"call_id": "call_last_exec", "limit": 1000, "offset": 0}),
		modificationHandoff(),
		modificationTool("diff", "exec", map[string]any{"command": "git", "args": []string{"diff", "--", "main.go"}}),
		modificationTool("full-result", "read_tool_result", map[string]any{"call_id": "full-suite", "limit": 1000, "offset": 0}),
		verification,
		{observationMessage(`{"status":"completed","answer":"Target test passed. The full suite failed in TestOther."}`)},
	}, policy)
	if err != nil {
		t.Fatal(err)
	}
	var progress executionProgress
	if err := json.Unmarshal(durable.ExecutionProgress, &progress); err != nil {
		t.Fatal(err)
	}
	e := progress.Exploration
	if len(e.Handoffs) != 1 || len(e.ModificationEvidence) != 1 || !e.ModificationConfirmed || e.ModificationLeft != 0 {
		t.Fatalf("additional verification opened a modification window: %+v", e)
	}
	exitCodes := map[string]int{}
	readFullResult := false
	for _, call := range durable.ToolExecutions {
		if call.ToolCallId == "full-result" {
			readFullResult = call.Status == "success" && strings.Contains(call.Result, "full suite failure")
		}
		if call.ToolCallId != "full-suite" && call.ToolCallId != "target-test" && call.ToolCallId != "diff" && call.ToolCallId != "status" {
			continue
		}
		var result struct {
			ExitCode *int `json:"exit_code"`
		}
		if !commandResultPayload(call, &result) || result.ExitCode == nil {
			t.Fatalf("missing command exit code for %s", call.ToolCallId)
		}
		exitCodes[call.ToolCallId] = *result.ExitCode
	}
	if len(exitCodes) != 4 || exitCodes["full-suite"] != 1 || exitCodes["target-test"] != 0 || exitCodes["diff"] != 0 || exitCodes["status"] != 0 || !readFullResult {
		t.Fatalf("verification results: %v", exitCodes)
	}
}
