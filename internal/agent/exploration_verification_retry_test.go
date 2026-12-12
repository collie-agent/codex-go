package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/collie-agent/codex-go/internal/config"
	state "github.com/collie-agent/codex-go/internal/context"
	filemcp "github.com/collie-agent/codex-go/internal/mcp"
)

func runPostPatchVerification(t *testing.T, replies [][]any) ([]string, *state.DurableState, error) {
	t.Helper()
	requests, durable, err := runPostPatchScenario(t, "2", replies)
	inputs := make([]string, len(requests))
	for i, request := range requests {
		inputs[i] = string(request.Input)
	}
	return inputs, durable, err
}

type postPatchRequest struct {
	Input json.RawMessage
	Tools []struct{ Name string }
}

func (r postPatchRequest) advertises(name string) bool {
	return slices.ContainsFunc(r.Tools, func(tool struct{ Name string }) bool { return tool.Name == name })
}

func runPostPatchScenario(t *testing.T, firstValue string, replies [][]any) ([]postPatchRequest, *state.DurableState, error) {
	t.Helper()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "main.go"), []byte("package example\nconst value = 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	testSource := `package example
import "testing"
func TestSmoke(t *testing.T) {
	if value < 1 { t.Fatal("invalid value") }
}
func TestRequestedChange(t *testing.T) {
	if value != 2 { t.Fatalf("value = %d, want 2", value) }
}
`
	if err := os.WriteFile(filepath.Join(workspace, "main_test.go"), []byte(testSource), 0600); err != nil {
		t.Fatal(err)
	}
	outputs := append([][]any{
		modificationTool("inspect", "read_file", map[string]string{"path": "main.go"}),
		modificationHandoff(),
		modificationTool("patch", "apply_patch", map[string]string{"patch": "--- main.go\n+++ main.go\n@@ -1,2 +1,2 @@\n package example\n-const value = 1\n+const value = " + firstValue + "\n"}),
	}, replies...)
	var requests []postPatchRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body postPatchRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if strings.Contains(string(body.Input), "你是 ReAct agent 的工具结果观察器") {
			writeObservationResponse(w, []any{observationMessage(`{"ConfirmedFacts":[],"ReportedErrors":[]}`)})
			return
		}
		index := len(requests)
		requests = append(requests, body)
		if index >= len(outputs) {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		writeObservationResponse(w, outputs[index])
	}))
	defer server.Close()
	process, err := NewReactProcess[ReactResult](t.Context(), filemcp.Config{Workspace: workspace, ExecCommands: []string{"go", "gofmt"}})
	if err != nil {
		t.Fatal(err)
	}
	policy := config.DefaultExplorationBudget()
	policy.InitialTurns = 1
	durable := &state.DurableState{ExecutionID: "post-patch-verification", Goal: "change value and verify build"}
	result, _, err := process.Run(&config.AgentConfig{
		ExplorationBudget: policy,
		AllowTools:        map[config.McpToolName]struct{}{config.ApplyPatchMCPToolName: {}, config.ExecMCPToolName: {}, config.ReadFileMCPToolName: {}, config.GrepMCPToolName: {}},
		LLMConfig:         &config.LLMConfig{BaseUrl: server.URL, ApiKey: "test", Model: "test", OutputSchema: config.JsonLLMOutputSchema},
	}, durable)
	if err == nil && result.Status != CompletedReactStatus {
		t.Errorf("unexpected result: %+v", result)
	}
	return requests, durable, err
}

func TestReactPostPatchInvestigationResumesAfterExtension(t *testing.T) {
	command := func(id string, args ...string) []any {
		return modificationTool(id, "exec", map[string]any{"command": "go", "args": args})
	}
	patch := func(id, old, next string) []any {
		return modificationTool(id, "apply_patch", map[string]string{
			"patch": "--- main.go\n+++ main.go\n@@ -2 +2 @@\n-const value = " + old + "\n+const value = " + next + "\n",
		})
	}
	read := func(id string) []any {
		return modificationTool(id, "read_file", map[string]any{"path": "main.go", "offset": 2, "limit": 1})
	}
	requests, durable, err := runPostPatchScenario(t, "undefinedValue", [][]any{
		command("failed-build", "build", "main.go"),
		{observationMessage(`{"exploration":{"choice":"implement","target":"fix the compile failure","target_files":["main.go"],"evidence":"build reports undefinedValue is undefined","next_operation_type":"modification","next_operation":"replace undefinedValue with 1"}}`)},
		patch("repair-build", "undefinedValue", "1"),
		command("passing-test", "test", "main.go", "main_test.go", "-run", "^TestSmoke$"),
		read("premature-read"),
		{observationMessage(`{"exploration":{"choice":"extend","gap":"remaining source context","blocking_reason":"need the current constant before editing","investigation":"read main.go line 2","investigation_paths":["main.go"],"exit_condition":"current value confirmed"}}`)},
		read("approved-read"),
		patch("finish-change", "1", "2"),
		command("final-test", "test", "main.go", "main_test.go"),
		{observationMessage(`{"status":"completed","answer":"requested change verified"}`)},
	})
	if err != nil || len(requests) != 13 {
		t.Fatalf("requests=%d err=%v", len(requests), err)
	}
	for _, index := range []int{3, 4, 6, 7} {
		tools := make(map[string]bool)
		for _, tool := range requests[index].Tools {
			tools[tool.Name] = true
		}
		if !tools["exec"] || tools["read_file"] || tools["grep"] || tools["apply_patch"] || tools["load_skill"] || tools["update_completion_criteria"] {
			t.Errorf("request %d advertised unexpected tools: %v", index, tools)
		}
	}
	if !requests[5].advertises("apply_patch") {
		t.Error("accepted implement decision must advertise apply_patch")
	}
	for _, want := range []string{"premature-read", "main.go", "offset=2", "未执行", "本轮只提交 exploration.choice=extend", "implement 不授予调查额度"} {
		if !strings.Contains(string(requests[8].Input), want) {
			t.Errorf("rejection feedback missing %q", want)
		}
	}
	if !requests[9].advertises("read_file") {
		t.Error("approved extension must advertise read_file")
	}
	var calls []string
	for _, call := range durable.ToolExecutions {
		calls = append(calls, call.ToolCallId)
	}
	if got := strings.Join(calls, ","); got != "inspect,patch,failed-build,repair-build,passing-test,approved-read,finish-change,final-test" {
		t.Fatalf("executed calls: %s", got)
	}
	for _, index := range []int{2, 4, 7} {
		call := durable.ToolExecutions[index]
		var result struct {
			ExitCode *int `json:"exit_code"`
		}
		if !commandResultPayload(call, &result) || result.ExitCode == nil || (*result.ExitCode != 0) != (index == 2) {
			t.Errorf("unexpected verification result: %+v", call)
		}
	}
}

func TestReactRejectsImplementThatDeclaresAnInvestigation(t *testing.T) {
	requests, durable, err := runPostPatchVerification(t, [][]any{
		{observationMessage(`{"exploration":{"choice":"implement","target":"finish the change","target_files":["main.go"],"evidence":"the patch only changed the constant","next_operation_type":"investigation","next_operation":"read main.go before choosing a patch"}}`)},
		{observationMessage(`{"exploration":{"choice":"extend","gap":"need the current declaration","blocking_reason":"cannot choose a patch","investigation":"read main.go line 2","investigation_paths":["main.go"],"exit_condition":"current declaration confirmed"}}`)},
		modificationTool("approved-read", "read_file", map[string]any{"path": "main.go", "offset": 2, "limit": 1}),
		{observationMessage(`{"status":"completed","answer":"change verified"}`)},
	})
	if err != nil || len(requests) != 7 {
		t.Fatalf("requests=%d err=%v", len(requests), err)
	}
	if !strings.Contains(requests[4], "next_operation_type=investigation") || !strings.Contains(requests[4], "standalone extend decision") {
		t.Fatalf("missing operation correction: %s", requests[4])
	}
	var progress executionProgress
	if err := json.Unmarshal(durable.ExecutionProgress, &progress); err != nil {
		t.Fatal(err)
	}
	e := progress.Exploration
	if len(e.Handoffs) != 1 || e.Invalid != 1 || e.Extensions != 1 || e.VerifiedFollowup != nil || len(durable.ToolExecutions) != 3 || durable.ToolExecutions[2].ToolCallId != "approved-read" {
		t.Fatalf("rejected decision affected handoff or approved read: %s", durable.ExecutionProgress)
	}
}

func TestReactPostPatchPromptRequestsStandaloneVerification(t *testing.T) {
	requests, _, err := runPostPatchVerification(t, [][]any{
		{observationMessage(`{"status":"completed","answer":"changed"}`)},
	})
	if err != nil || len(requests) != 4 {
		t.Fatalf("requests=%d err=%v", len(requests), err)
	}
	for _, want := range []string{"单独提交验证批次", "整批都不会执行", "choice=extend"} {
		if !strings.Contains(requests[3], want) {
			t.Errorf("post-patch request missing %q", want)
		}
	}
}

func TestReactPostPatchGofmtCheckRunsAtExplorationLimit(t *testing.T) {
	requests, durable, err := runPostPatchVerification(t, [][]any{
		modificationTool("format-check", "exec", map[string]any{"command": "gofmt", "args": []string{"-l", "main.go"}}),
		{observationMessage(`{"status":"failed","answer":"formatting changes required"}`)},
	})
	if err == nil || !strings.Contains(err.Error(), "formatting changes required") || len(durable.ToolExecutions) != 3 || len(requests) != 5 {
		t.Fatalf("format check did not execute: requests=%d calls=%d err=%v", len(requests), len(durable.ToolExecutions), err)
	}
	call := durable.ToolExecutions[2]
	var result struct {
		Stdout   string `json:"stdout"`
		ExitCode *int   `json:"exit_code"`
	}
	if call.ToolCallId != "format-check" || !commandResultPayload(call, &result) || result.ExitCode == nil || *result.ExitCode != 0 || result.Stdout != "main.go\n" {
		t.Fatalf("expected gofmt to list main.go and exit zero: %+v", call)
	}
	if !strings.Contains(requests[4], "— 失败") {
		t.Fatal("format differences with exit code zero must be reported as failed verification")
	}
}

func TestReactRejectsMixedBatchAndAllowsOneStandaloneVerificationRetry(t *testing.T) {
	build := func(id string) []any {
		return modificationTool(id, "exec", map[string]any{"command": "go", "args": []string{"build", "main.go"}})
	}
	mixed := func(id string) []any {
		search := modificationTool(id+"-search", "exec", map[string]any{"command": "grep", "args": []string{"-R", "value", "."}})
		return append(search, build(id+"-build")...)
	}
	for _, tc := range []struct {
		name, final string
		retry       []any
		wantBuild   bool
	}{
		{"standalone build", `{"status":"completed","answer":"built successfully"}`, build("retry-build"), true},
		{"repeated mixed batch", `{"exploration":{"choice":"unable","reason":"investigation still needed","execution_state":"patched, build not run"}}`, mixed("repeat"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replies := [][]any{mixed("first"), tc.retry, {observationMessage(tc.final)}}
			if !tc.wantBuild {
				replies = append(replies, []any{observationMessage(`{"status":"failed","answer":"could not verify"}`)})
			}
			requests, durable, err := runPostPatchVerification(t, replies)
			if len(requests) < 5 || !strings.Contains(requests[4], "本批未执行") || !strings.Contains(requests[4], "可单独重试一次验证") {
				t.Fatalf("missing split-batch recovery feedback, requests=%d err=%v", len(requests), err)
			}
			if !tc.wantBuild {
				if len(requests) < 6 || !strings.Contains(requests[5], "repeat-search") || !strings.Contains(requests[5], "exploration.choice=extend") {
					t.Fatalf("repeated mixed batch did not enter phase correction, requests=%d err=%v", len(requests), err)
				}
				if err == nil || !strings.Contains(err.Error(), "investigation still needed") || len(durable.ToolExecutions) != 2 {
					t.Fatalf("repeated mixed batch should require a phase decision, tools=%v err=%v", durable.ToolExecutions, err)
				}
				return
			}
			if err != nil || len(durable.ToolExecutions) != 3 {
				t.Fatalf("expected only the standalone build to execute, tools=%v err=%v", durable.ToolExecutions, err)
			}
			result := durable.ToolExecutions[2]
			if result.ToolCallId != "retry-build" || result.Status != "success" || !strings.Contains(result.Result, `"exit_code\":0`) {
				t.Fatalf("standalone build did not succeed: %+v", result)
			}
		})
	}
}
