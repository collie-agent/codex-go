package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/collie-agent/codex-go/internal/config"
	state "github.com/collie-agent/codex-go/internal/context"
	filemcp "github.com/collie-agent/codex-go/internal/mcp"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// 检查实际发给模型的纠错消息，避免把请求中原有的工具历史误认成新的提示。
func rejectionFeedback(t *testing.T, command, path string, maxExtensions int) string {
	t.Helper()
	batch := modificationTool("denied", "exec", map[string]any{"command": command, "args": []string{"-n", "^func observe", path}})
	feedback, _, durable := rejectionBatchFeedback(t, batch, maxExtensions)
	if len(durable.ToolExecutions) != 2 {
		t.Fatalf("denied command executed: %+v", durable.ToolExecutions)
	}
	return feedback
}

func rejectionBatchFeedback(t *testing.T, batch []any, maxExtensions int) (string, map[string][]string, *state.DurableState) {
	t.Helper()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "main.go"), []byte("package main\nfunc observe() {}\nfunc other() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	outputs := [][]any{
		modificationTool("observe-page", "read_file", map[string]any{"path": "main.go", "offset": 1, "limit": 2}),
		modificationTool("other-page", "read_file", map[string]any{"path": "main.go", "offset": 3, "limit": 1}),
		modificationHandoff(),
		batch,
		{observationMessage(`{"exploration":{"choice":"unable","reason":"test complete","execution_state":"inspected source"}}`)},
		{observationMessage(`{"status":"failed","answer":"test complete"}`)},
	}
	var feedback string
	replies := make(map[string][]string)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []struct {
				Content string
				Type    string
				CallID  string `json:"call_id"`
				Output  string
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if requests >= len(outputs) {
			t.Error("unexpected request")
			http.Error(w, "unexpected request", 400)
			return
		}
		if requests == 4 {
			for _, m := range body.Input {
				if m.Type == "function_call_output" {
					replies[m.CallID] = append(replies[m.CallID], m.Output)
				}
				if _, tail, ok := strings.Cut(m.Content, "Operation rejected:"); ok {
					feedback += tail
				} else if feedback != "" {
					feedback += m.Content
				}
			}
		}
		writeObservationResponse(w, outputs[requests])
		requests++
	}))
	defer server.Close()
	process, err := NewReactProcess[ReactResult](t.Context(), filemcp.Config{Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	policy := config.DefaultExplorationBudget()
	policy.InitialTurns = 2
	policy.MaxExtensions = maxExtensions
	durable := &state.DurableState{ExecutionID: "rejection-hint", Goal: "fix main.go"}
	_, _, err = process.Run(&config.AgentConfig{ExplorationBudget: policy, AllowTools: map[config.McpToolName]struct{}{config.ReadFileMCPToolName: {}, config.ExecMCPToolName: {}, config.GrepMCPToolName: {}}, LLMConfig: &config.LLMConfig{BaseUrl: server.URL, ApiKey: "test", Model: "test", OutputSchema: config.JsonLLMOutputSchema}}, durable)
	if requests != len(outputs) {
		t.Fatalf("missing rejection feedback: requests=%d err=%v", requests, err)
	}
	return feedback, replies, durable
}

func TestRejectedSearchIdentifiesMatchingHistoricalPage(t *testing.T) {
	feedback := rejectionFeedback(t, "rg", "main.go", 1)
	if !strings.Contains(feedback, `read_tool_result({"call_id":"observe-page"`) || !strings.Contains(feedback, "main.go:1-2") || strings.Contains(feedback, "other-page") {
		t.Fatalf("expected matching historical page in rejection: %s", feedback)
	}
}

func TestRejectedSearchPointsToExtensionForMissingSource(t *testing.T) {
	feedback := rejectionFeedback(t, "rg", "fixture.go", 1)
	for _, want := range []string{"fixture.go", "choice=extend", "gap", "blocking_reason", "investigation", "exit_condition"} {
		if !strings.Contains(feedback, want) {
			t.Fatalf("missing %q in correction: %s", want, feedback)
		}
	}
}

func TestRejectedSearchOmitsUnavailableExtension(t *testing.T) {
	feedback := rejectionFeedback(t, "rg", "fixture.go", 0)
	if !strings.Contains(feedback, "fixture.go") || !strings.Contains(feedback, "unable") || strings.Contains(feedback, "extend") || strings.Contains(feedback, "申请探索延期") {
		t.Fatalf("incorrect next step with extensions exhausted: %s", feedback)
	}
}

func TestPostPatchRejectionExplainsSearchScopeAndPatchTool(t *testing.T) {
	e := explorationState{ModificationConfirmed: true, Policy: config.ExplorationBudget{MaxExtensions: 1, ExtensionTurns: 4}}
	for _, tc := range []struct {
		name, command string
		args, want    []string
	}{
		{"search", "rg", []string{"-n", "--", "slashMenuOpen|slashNewLabel", "internal/tui"}, []string{`command="rg"`, "slashMenuOpen|slashNewLabel", "internal/tui", "本轮只提交 exploration.choice=extend", "implement 不授予调查额度"}},
		{"inline script", "python3", []string{"-c", "script-body-marker"}, []string{`command="python3"`, "先单独提交 exploration.choice=implement，下一批用 apply_patch"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := &sdk.CallToolParams{Name: "exec", Meta: sdk.Meta{toolCallIDMetaKey: "denied"}, Arguments: map[string]any{"command": tc.command, "args": tc.args}}
			hint := e.rejectedBatchHints([]*sdk.CallToolParams{call}, map[string]string{"denied": "investigation"}, nil, 4)
			for _, want := range tc.want {
				if !strings.Contains(hint, want) {
					t.Errorf("missing %q in %s", want, hint)
				}
			}
			if strings.Contains(hint, "script-body-marker") {
				t.Fatal("rejection must not repeat the interpreter payload")
			}
		})
	}
}

func TestRejectedUnknownCommandPointsToHandoffEvidence(t *testing.T) {
	feedback := rejectionFeedback(t, "unrecognized", "main.go", 1)
	if !strings.Contains(feedback, "交接目标") || !strings.Contains(feedback, `read_tool_result({"call_id":"other-page"`) {
		t.Fatalf("missing handoff fallback: %s", feedback)
	}
}

func TestPartialReadBatchReturnsOneNativeResultPerCall(t *testing.T) {
	read := func(id, path string, offset int) any {
		return modificationTool(id, "read_file", map[string]any{"path": path, "offset": offset, "limit": 1})[0]
	}
	directory := modificationTool("dir", "grep", map[string]string{"path": ".", "pattern": "observe"})[0]
	batch := []any{directory, read("target", "main.go", 2), read("other", "output.go", 1), read("target2", "main.go", 3)}
	_, replies, durable := rejectionBatchFeedback(t, batch, 1)
	var progress executionProgress
	if err := json.Unmarshal(durable.ExecutionProgress, &progress); err != nil {
		t.Fatal(err)
	}
	record := progress.Exploration.Accounting[2]
	if len(durable.ToolExecutions) != 6 || len(record.Calls) != 2 || record.Charged || !record.ModificationCharged || progress.Exploration.Used != 2 || progress.Exploration.ModificationLeft != progress.Exploration.Policy.ModificationWindowTurns-1 {
		t.Fatalf("incorrect partial batch accounting: %s", durable.ExecutionProgress)
	}
	for i, tc := range []struct{ id, status, output string }{
		{"dir", "rejected", "当前 target_files 中的单个文件"}, {"target", "success", "func observe()"},
		{"other", "rejected", "output.go"}, {"target2", "success", "func other()"},
	} {
		call := durable.ToolExecutions[2+i]
		if call.Position != i || call.ToolCallId != tc.id || string(call.Status) != tc.status || len(replies[tc.id]) != 1 || !strings.Contains(replies[tc.id][0], tc.output) {
			t.Fatalf("call=%+v output=%v", call, replies[tc.id])
		}
		if call.Status == filemcp.ToolCallRejectedStatus && (call.Result != "" || !strings.Contains(call.Error, "本项未执行") || record.Calls[tc.id] != "") {
			t.Fatalf("denied call recorded as execution: %+v", call)
		}
	}
}

func TestPartialReadRefundAndRetryAfterResume(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "other.go"), []byte("package other\n"), 0600); err != nil {
		t.Fatal(err)
	}
	policy := config.DefaultExplorationBudget()
	policy.InitialTurns = 1
	durable := &state.DurableState{ExecutionID: "partial-resume", Goal: "change main.go"}
	other := map[string]string{"path": "other.go"}
	batch := append(modificationTool("missing", "read_file", map[string]string{"path": "main.go"}), modificationTool("denied", "read_file", other)...)
	err := runModificationScript(t, workspace, durable, policy, [][]any{modificationTool("list", "list_dir", map[string]string{"path": "."}), modificationHandoff(), batch, nil})
	if err == nil || !strings.Contains(err.Error(), "400 Bad Request") {
		t.Fatalf("expected simulated interruption, got %v", err)
	}
	var progress executionProgress
	if err := json.Unmarshal(durable.ExecutionProgress, &progress); err != nil {
		t.Fatal(err)
	}
	if len(durable.ToolExecutions) != 3 || durable.ToolExecutions[1].Status != filemcp.ToolCallFailedStatus || durable.ToolExecutions[2].Status != filemcp.ToolCallRejectedStatus || progress.Exploration.ModificationLeft != progress.Exploration.Policy.ModificationWindowTurns {
		t.Fatalf("refund state: %s", durable.ExecutionProgress)
	}
	err = runModificationScript(t, workspace, durable, policy, [][]any{
		{observationMessage(`{"exploration":{"choice":"extend","gap":"missing caller","blocking_reason":"need caller","investigation":"read other.go","investigation_paths":["other.go"],"exit_condition":"caller identified"}}`)},
		modificationTool("retry", "read_file", other), nil,
	})
	if err == nil || !strings.Contains(err.Error(), "400 Bad Request") || len(durable.ToolExecutions) != 4 || durable.ToolExecutions[3].Status != filemcp.ToolCallSuceessStatus || !strings.Contains(durable.ToolExecutions[3].Result, "package other") {
		t.Fatalf("restored retry: %v, tools=%+v", err, durable.ToolExecutions)
	}
	if err := json.Unmarshal(durable.ExecutionProgress, &progress); err != nil {
		t.Fatal(err)
	}
	if progress.Exploration.Used != 2 || progress.Exploration.ModificationLeft != progress.Exploration.Policy.ModificationWindowTurns-1 {
		t.Fatalf("duplicate accounting on restore: %s", durable.ExecutionProgress)
	}
}

func TestZeroDiscoveryRetentionStillReturnsNewRejections(t *testing.T) {
	rc := state.NewReactContext(&state.DurableState{})
	for _, tc := range []struct {
		id, status string
		batch      int
	}{{"old", "rejected", 1}, {"fresh", "rejected", 2}, {"success", "success", 2}} {
		rc.AppendToolResult(&state.ToolResult{ToolCallId: tc.id, ToolName: "glob", Status: filemcp.ToolCallStatus(tc.status), Batch: tc.batch})
	}
	view := transientResultsContext{Contexter: rc, previousBatch: 2, minimumBatch: 3}
	results := view.ModelRequest().ToolResults
	if len(results) != 1 || results[0].ToolCallId != "fresh" {
		t.Fatalf("unexpected retained tool results: %+v", results)
	}
}
