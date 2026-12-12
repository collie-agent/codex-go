package agent

import (
	"encoding/json"
	"fmt"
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

func TestExtensionScopeChecksPathAndTool(t *testing.T) {
	workspace := t.TempDir()
	e := explorationState{ExtensionPaths: []string{"internal/tui/interrupt.go", "."}}
	for _, tc := range []struct {
		name, tool, purpose string
		args                map[string]any
		allowed             bool
	}{
		{"approved source", "read_file", "investigation", map[string]any{"path": "./internal/tui/interrupt.go"}, true},
		{"different source", "read_file", "investigation", map[string]any{"path": "internal/tui/model.go"}, false},
		{"directory search", "grep", "investigation", map[string]any{"path": "internal/tui", "pattern": "type interruption"}, false},
		{"parent traversal", "read_file", "investigation", map[string]any{"path": "internal/tui/../../../interrupt.go"}, false},
		{"root grant is not recursive", "read_file", "investigation", map[string]any{"path": "internal/tui/model.go"}, false},
		{"root listing", "list_dir", "investigation", map[string]any{"depth": 1}, true},
		{"recursive root listing", "list_dir", "investigation", map[string]any{"path": ".", "depth": 2}, false},
		{"root search", "grep", "investigation", map[string]any{"path": ".", "pattern": "type interruption"}, false},
		{"opaque command", "exec", "investigation", map[string]any{"command": "grep", "args": []string{"interrupt", "internal/tui/interrupt.go"}}, false},
		{"verification", "exec", "verification", map[string]any{"command": "go", "args": []string{"test", "./..."}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := &sdk.CallToolParams{Name: tc.tool, Meta: sdk.Meta{toolCallIDMetaKey: "query"}, Arguments: tc.args}
			if reason := e.extensionScopeRejection(workspace, []*sdk.CallToolParams{call}, map[string]string{"query": tc.purpose}); (reason == "") != tc.allowed {
				t.Fatalf("allowed=%t, got %q", tc.allowed, reason)
			}
		})
	}
}

func TestReactDirectoryExtensionAdmitsChildrenAndBoundsScopeRetries(t *testing.T) {
	workspace := t.TempDir()
	for _, path := range []string{"internal/tui/model.go", "internal/tui-extra/model.go"} {
		fullPath := filepath.Join(workspace, path)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte("package tui\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../tui-extra/model.go", filepath.Join(workspace, "internal/tui/link.go")); err != nil {
		t.Fatal(err)
	}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var request struct {
			Input json.RawMessage
			Tools []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		var response []any
		switch requests {
		case 1:
			response = modificationTool("initial", "list_dir", map[string]any{"path": "."})
		case 2:
			response = []any{observationMessage(`{"exploration":{"task_type":"modification","basis":"requested fix","choice":"extend","gap":"missing layout","blocking_reason":"cannot place menu","investigation":"read layout source","investigation_paths":["internal/tui"],"exit_condition":"layout found"}}`)}
		case 3:
			response = modificationTool("child", "read_file", map[string]any{"path": "internal/tui/model.go"})
		case 4:
			response = modificationTool("adjacent", "read_file", map[string]any{"path": "internal/tui-extra/model.go"})
		case 5:
			if len(request.Tools) == 0 || !strings.Contains(string(request.Input), "adjacent") {
				t.Error("expected first rejection to allow a corrected tool call")
			}
			http.Error(w, "interrupted before retry", http.StatusBadRequest)
			return
		case 6:
			response = modificationTool("link", "read_file", map[string]any{"path": "internal/tui/link.go"})
		case 7:
			if len(request.Tools) != 0 || !strings.Contains(string(request.Input), "link") {
				t.Error("expected a standalone phase decision after repeated scope rejection")
			}
			response = []any{observationMessage(`{"exploration":{"choice":"unable","reason":"scope replay complete","execution_state":"layout read; no modifications"}}`)}
		default:
			response = []any{observationMessage(`{"status":"failed","answer":"scope replay complete"}`)}
		}
		writeObservationResponse(w, response)
	}))
	defer server.Close()
	policy := config.DefaultExplorationBudget()
	policy.InitialTurns = 1
	policy.ExtensionTurns = 4
	durable := &state.DurableState{Goal: "fix layout", CompletionCriteria: []string{"fixed"}}
	cfg := &config.AgentConfig{
		ExplorationBudget: policy,
		AllowTools:        map[config.McpToolName]struct{}{config.ListDirMCPToolName: {}, config.ReadFileMCPToolName: {}},
		LLMConfig:         &config.LLMConfig{BaseUrl: server.URL, ApiKey: "test", Model: "test", OutputSchema: config.JsonLLMOutputSchema},
	}
	for _, wantErr := range []string{"400 Bad Request", "scope replay complete"} {
		process, err := NewReactProcess[ReactResult](t.Context(), filemcp.Config{Workspace: workspace})
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = process.Run(cfg, durable)
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("expected %q, got %v", wantErr, err)
		}
	}
	if requests != 8 || len(durable.ToolExecutions) != 2 || durable.ToolExecutions[1].ToolCallId != "child" || durable.ToolExecutions[1].FileEvidence == nil {
		t.Fatalf("requests=%d executed tools=%+v", requests, durable.ToolExecutions)
	}
}

func TestReactExplorationExtensionGrantsBoundedInvestigation(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch requests {
		case 1, 3:
			if requests == 3 {
				var request struct{ Input json.RawMessage }
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				for _, want := range []string{"已知文件路径时，用 read_file 读取当前源码", "仅在需要核对当时的证据时，用 read_tool_result"} {
					if !strings.Contains(string(request.Input), want) {
						t.Errorf("missing extension instruction %q: %s", want, request.Input)
					}
				}
			}
			writeObservationResponse(w, []any{map[string]any{"type": "function_call", "id": "fc", "call_id": string(rune('a' + requests)), "name": "list_dir", "arguments": `{"path":".","limit":` + string(rune('0'+requests)) + `}`}})
		case 2:
			writeObservationResponse(w, []any{observationMessage(`{"exploration":{"task_type":"modification","basis":"requested fix","choice":"extend","gap":"missing target file","blocking_reason":"cannot patch unknown path","investigation":"list directory","investigation_paths":["."],"exit_condition":"identify target"}}`)})
		case 4:
			writeObservationResponse(w, []any{observationMessage(`{"exploration":{"choice":"unable","reason":"target absent","execution_state":"two directory observations; no changes"}}`)})
		default:
			writeObservationResponse(w, []any{observationMessage(`{"status":"failed","answer":"target absent; no changes"}`)})
		}
	}))
	defer server.Close()
	process, err := NewReactProcess[ReactResult](t.Context(), filemcp.Config{Workspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	durable := &state.DurableState{Goal: "fix source", CompletionCriteria: []string{"fixed"}}
	policy := config.DefaultExplorationBudget()
	policy.InitialTurns = 1
	policy.ExtensionTurns = 1
	_, _, err = process.Run(&config.AgentConfig{ExplorationBudget: policy, AllowTools: map[config.McpToolName]struct{}{config.ListDirMCPToolName: {}}, LLMConfig: &config.LLMConfig{BaseUrl: server.URL, ApiKey: "test", Model: "test", OutputSchema: config.JsonLLMOutputSchema}}, durable)
	if err == nil {
		t.Fatal("expected explicit unable result")
	}
	var saved struct {
		Exploration struct{ Used, Extensions int }
	}
	if err := json.Unmarshal(durable.ExecutionProgress, &saved); err != nil {
		t.Fatal(err)
	}
	if requests != 5 || len(durable.ToolExecutions) != 2 || saved.Exploration.Used != 2 || saved.Exploration.Extensions != 1 {
		t.Fatalf("requests=%d tools=%d saved=%s", requests, len(durable.ToolExecutions), durable.ExecutionProgress)
	}
}

func TestReactExplorationExtensionRefusalsAreBounded(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		maxExtensions, total int
		missing              string
		wantReason           string
	}{
		{"zero extensions", 0, 20, "", "extension limit exhausted"},
		{"missing gap", 2, 20, "gap", "extend requires"},
		{"missing blocking_reason", 2, 20, "blocking_reason", "extend requires"},
		{"missing investigation", 2, 20, "investigation", "extend requires"},
		{"missing investigation_paths", 2, 20, "investigation_paths", "extend requires investigation_paths"},
		{"missing exit_condition", 2, 20, "exit_condition", "extend requires"},
		{"reserved closing budget", 2, 4, "", "insufficient total decision budget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if requests == 1 {
					writeObservationResponse(w, []any{map[string]any{"type": "function_call", "id": "first", "call_id": "first", "name": "list_dir", "arguments": `{"path":"."}`}})
					return
				}
				decision := `{"exploration":{"task_type":"modification","basis":"requested fix","choice":"extend","gap":"missing target","blocking_reason":"cannot patch unknown path","investigation":"list source","investigation_paths":["."],"exit_condition":"target identified"}}`
				if tc.missing != "" {
					var document map[string]map[string]json.RawMessage
					if err := json.Unmarshal([]byte(decision), &document); err != nil {
						t.Error(err)
						return
					}
					delete(document["exploration"], tc.missing)
					encoded, err := json.Marshal(document)
					if err != nil {
						t.Error(err)
						return
					}
					decision = string(encoded)
				}
				writeObservationResponse(w, []any{observationMessage(decision)})
			}))
			defer server.Close()
			process, err := NewReactProcess[ReactResult](t.Context(), filemcp.Config{Workspace: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			process.maxTurn = tc.total
			policy := config.DefaultExplorationBudget()
			policy.InitialTurns = 1
			policy.MaxExtensions = tc.maxExtensions
			durable := &state.DurableState{Goal: "fix source", CompletionCriteria: []string{"fixed"}}
			_, _, err = process.Run(&config.AgentConfig{ExplorationBudget: policy, AllowTools: map[config.McpToolName]struct{}{config.ListDirMCPToolName: {}}, LLMConfig: &config.LLMConfig{BaseUrl: server.URL, ApiKey: "test", Model: "test", OutputSchema: config.JsonLLMOutputSchema}}, durable)
			if err == nil || !strings.Contains(err.Error(), tc.wantReason) {
				t.Fatalf("err=%v", err)
			}
			var saved struct {
				Exploration struct {
					Used, Extensions, Invalid int
					Rejection                 string
				}
			}
			if err := json.Unmarshal(durable.ExecutionProgress, &saved); err != nil {
				t.Fatal(err)
			}
			if requests != 4 || len(durable.ToolExecutions) != 1 || saved.Exploration.Used != 1 || saved.Exploration.Extensions != 0 || saved.Exploration.Invalid != 2 {
				t.Fatalf("requests=%d tools=%d progress=%s", requests, len(durable.ToolExecutions), durable.ExecutionProgress)
			}
			if tc.missing == "" && !strings.Contains(saved.Exploration.Rejection, tc.wantReason) {
				t.Fatalf("missing saved rejection: %s", durable.ExecutionProgress)
			}
		})
	}
}

func TestReactExplorationExtensionLimitDoesNotRenewAfterNewEvidence(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests%2 == 1 && requests <= 5 {
			writeObservationResponse(w, []any{map[string]any{"type": "function_call", "id": fmt.Sprint(requests), "call_id": fmt.Sprint(requests), "name": "list_dir", "arguments": fmt.Sprintf(`{"path":".","limit":%d}`, requests)}})
			return
		}
		writeObservationResponse(w, []any{observationMessage(`{"exploration":{"task_type":"modification","basis":"requested fix","choice":"extend","gap":"missing target","blocking_reason":"cannot patch unknown file","investigation":"list another directory range","investigation_paths":["."],"exit_condition":"target found"}}`)})
	}))
	defer server.Close()
	process, err := NewReactProcess[ReactResult](t.Context(), filemcp.Config{Workspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	policy := config.DefaultExplorationBudget()
	policy.InitialTurns = 1
	policy.ExtensionTurns = 1
	durable := &state.DurableState{Goal: "fix source", CompletionCriteria: []string{"fixed"}}
	_, _, err = process.Run(&config.AgentConfig{ExplorationBudget: policy, AllowTools: map[config.McpToolName]struct{}{config.ListDirMCPToolName: {}}, LLMConfig: &config.LLMConfig{BaseUrl: server.URL, ApiKey: "test", Model: "test", OutputSchema: config.JsonLLMOutputSchema}}, durable)
	if err == nil || !strings.Contains(err.Error(), "extension limit exhausted") {
		t.Fatalf("err=%v", err)
	}
	var saved struct {
		Exploration struct{ Used, Extensions int }
	}
	if err := json.Unmarshal(durable.ExecutionProgress, &saved); err != nil {
		t.Fatal(err)
	}
	if requests != 8 || len(durable.ToolExecutions) != 3 || saved.Exploration.Extensions != 2 || saved.Exploration.Used != 3 {
		t.Fatalf("requests=%d tools=%d progress=%s", requests, len(durable.ToolExecutions), durable.ExecutionProgress)
	}
}

func TestReactExplorationExtensionCheckpointFailureBlocksInvestigation(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		writeObservationResponse(w, []any{observationMessage(`{"exploration":{"task_type":"modification","basis":"requested fix","choice":"extend","gap":"missing target","blocking_reason":"cannot patch unknown file","investigation":"list source","investigation_paths":["."],"exit_condition":"target found"}}`)})
	}))
	defer server.Close()
	process, err := NewReactProcess[ReactResult](t.Context(), filemcp.Config{Workspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	durable := &state.DurableState{Goal: "fix source", CompletionCriteria: []string{"fixed"}}
	process.SetCheckpoint(func() error {
		if len(durable.ExecutionProgress) == 0 {
			return nil
		}
		var saved struct{ Exploration struct{ Extensions int } }
		if err := json.Unmarshal(durable.ExecutionProgress, &saved); err != nil {
			return err
		}
		if saved.Exploration.Extensions > 0 {
			return fmt.Errorf("extension storage unavailable")
		}
		return nil
	})
	_, _, err = process.Run(&config.AgentConfig{LLMConfig: &config.LLMConfig{BaseUrl: server.URL, ApiKey: "test", Model: "test", OutputSchema: config.JsonLLMOutputSchema}}, durable)
	if err == nil || !strings.Contains(err.Error(), "extension storage unavailable") || requests != 1 || len(durable.ToolExecutions) != 0 {
		t.Fatalf("err=%v requests=%d tools=%d", err, requests, len(durable.ToolExecutions))
	}
	var saved struct{ Exploration struct{ Extensions int } }
	if err := json.Unmarshal(durable.ExecutionProgress, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Exploration.Extensions != 0 {
		t.Fatalf("failed checkpoint persisted grant: %s", durable.ExecutionProgress)
	}
}

func TestReactExplorationExtensionResumeRetainsGrantAndPolicy(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch requests {
		case 1:
			writeObservationResponse(w, []any{observationMessage(`{"exploration":{"task_type":"modification","basis":"requested fix","choice":"extend","gap":"missing target","blocking_reason":"cannot patch unknown file","investigation":"list source","investigation_paths":["."],"exit_condition":"target found"}}`)})
		case 2:
			http.Error(w, "interrupted", http.StatusBadRequest)
		case 3:
			writeObservationResponse(w, []any{
				modificationTool("in-scope", "list_dir", map[string]string{"path": "."})[0],
				modificationTool("out-of-scope", "list_dir", map[string]string{"path": "src"})[0],
			})
		case 4:
			var request struct{ Input json.RawMessage }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			if input := string(request.Input); !strings.Contains(input, "延期调查超出获批范围") || !strings.Contains(input, "out-of-scope") {
				t.Errorf("missing scope correction after resume: %s", input)
			}
			writeObservationResponse(w, []any{map[string]any{"type": "function_call", "id": "resumed", "call_id": "resumed", "name": "list_dir", "arguments": `{"path":"."}`}})
		case 5:
			writeObservationResponse(w, []any{observationMessage(`{"exploration":{"choice":"unable","reason":"source absent","execution_state":"directory inspected; no modifications"}}`)})
		default:
			writeObservationResponse(w, []any{observationMessage(`{"status":"failed","answer":"source absent"}`)})
		}
	}))
	defer server.Close()
	policy := config.DefaultExplorationBudget()
	policy.InitialTurns = 1
	policy.ExtensionTurns = 1
	policy.MaxExtensions = 1
	cfg := &config.AgentConfig{ExplorationBudget: policy, AllowTools: map[config.McpToolName]struct{}{config.ListDirMCPToolName: {}}, LLMConfig: &config.LLMConfig{BaseUrl: server.URL, ApiKey: "test", Model: "test", OutputSchema: config.JsonLLMOutputSchema}}
	durable := &state.DurableState{Goal: "fix source", CompletionCriteria: []string{"fixed"}}
	workspace := t.TempDir()
	for attempt := 0; attempt < 2; attempt++ {
		process, err := NewReactProcess[ReactResult](t.Context(), filemcp.Config{Workspace: workspace})
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = process.Run(cfg, durable)
		if err == nil {
			t.Fatal("expected incomplete execution")
		}
		encoded, err := json.Marshal(durable)
		if err != nil {
			t.Fatal(err)
		}
		durable = &state.DurableState{}
		if err := json.Unmarshal(encoded, durable); err != nil {
			t.Fatal(err)
		}
		cfg.ExplorationBudget = config.DefaultExplorationBudget()
		cfg.ExplorationBudget.InitialTurns = 100
	}
	var saved struct {
		Exploration struct {
			Used, Extensions int
			ExtensionPaths   []string
			Policy           config.ExplorationBudget
		}
	}
	if err := json.Unmarshal(durable.ExecutionProgress, &saved); err != nil {
		t.Fatal(err)
	}
	if requests != 6 || len(durable.ToolExecutions) != 1 || durable.ToolExecutions[0].ToolCallId != "resumed" || saved.Exploration.Extensions != 1 || saved.Exploration.Used != 2 || len(saved.Exploration.ExtensionPaths) != 1 || saved.Exploration.ExtensionPaths[0] != "." || saved.Exploration.Policy.InitialTurns != 1 || saved.Exploration.Policy.MaxExtensions != 1 {
		t.Fatalf("requests=%d tools=%d saved=%s", requests, len(durable.ToolExecutions), durable.ExecutionProgress)
	}
}
