package agent

import (
	"fmt"
	"strings"
	"testing"

	"github.com/collie-agent/codex-go/internal/config"
	state "github.com/collie-agent/codex-go/internal/context"
	"github.com/collie-agent/codex-go/internal/provider"
)

func TestExplorationFewShotProtocols(t *testing.T) {
	for _, schema := range []config.LLMOutputSchema{config.JsonLLMOutputSchema, config.LineProtocolLLMOutputSchema} {
		for _, multiAgent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/multi=%t", schema, multiAgent), func(t *testing.T) {
				prompt := explorationFewShot(schema, multiAgent)
				if schema == config.LineProtocolLLMOutputSchema {
					if strings.Contains(prompt, `"exploration":`) || strings.Contains(prompt, `"target_files":`) {
						t.Fatal("line protocol few-shot contains JSON examples")
					}
					if !strings.Contains(prompt, "TARGET_FILES=\"internal/parser/parser.go\"\nTARGET_FILES=\"internal/parser/parser_test.go\"") {
						t.Fatal("missing repeated target file lines")
					}
				} else if strings.Contains(prompt, "BEGIN RESULT") || strings.Contains(prompt, "TARGET_FILES=") {
					t.Fatal("JSON few-shot contains line protocol examples")
				}
				parts := strings.Split(prompt, "\n响应：\n")
				if len(parts) != 5 {
					t.Fatalf("expected four examples, got %d", len(parts)-1)
				}
				for i, part := range parts[1:] {
					response := strings.SplitN(part, "\n\n### 示例 ", 2)[0]
					response = strings.SplitN(response, "\n## 分类后的回答", 2)[0]
					var result ReactResult
					var err error
					if multiAgent {
						var wrapped MultiAgentResult
						if schema == config.JsonLLMOutputSchema {
							err = (&provider.JsonOutput[*MultiAgentResult]{}).Parse(response, &wrapped)
						} else {
							err = (&provider.LineProtocolOutput[*MultiAgentResult]{}).Parse(response, &wrapped)
						}
						result = wrapped.Result
						if len(wrapped.Next) != 0 {
							t.Fatal("phase decision must not delegate")
						}
					} else if schema == config.JsonLLMOutputSchema {
						err = (&provider.JsonOutput[*ReactResult]{}).Parse(response, &result)
					} else {
						err = (&provider.LineProtocolOutput[*ReactResult]{}).Parse(response, &result)
					}
					if err != nil {
						t.Fatalf("example %d: %v", i+1, err)
					}
					if result.Status != "" || result.Answer != "" || result.Exploration == nil {
						t.Fatalf("example %d is not an independent phase decision: %+v", i+1, result)
					}
					decision := result.Exploration
					if decision.Choice != []state.ExplorationChoice{"implement", "extend", "unable", ""}[i] || decision.Basis == "" {
						t.Fatalf("example %d: unexpected decision %+v", i+1, decision)
					}
					if i == 0 && (decision.NextOperationType != "modification" || len(decision.TargetFiles) != 2 || decision.TargetFiles[0] != "internal/parser/parser.go" || decision.TargetFiles[1] != "internal/parser/parser_test.go") {
						t.Fatalf("implementation operation or target lost: %+v", decision)
					}
					if i == 1 && (len(decision.InvestigationPaths) != 1 || decision.InvestigationPaths[0] != "widget_test.go") {
						t.Fatalf("extension scope lost: %+v", decision)
					}
				}
			})
		}
	}
}

func TestConfirmedModificationIncludesDecisionExamples(t *testing.T) {
	e := explorationState{
		Phase: phaseExploring, TaskType: "modification", ModificationConfirmed: true,
		Policy: config.ExplorationBudget{InitialTurns: 1}, Used: 1,
	}
	durable := &state.DurableState{ExecutionID: "test"}
	ctx := state.NewReactContext(durable)
	for _, schema := range []config.LLMOutputSchema{config.JsonLLMOutputSchema, config.LineProtocolLLMOutputSchema} {
		for _, multiAgent := range []bool{false, true} {
			request := e.decisionContext(ctx, schema, durable, multiAgent).ModelRequest()
			if !request.AllowTools || !strings.Contains(request.TrailingContext, explorationFewShot(schema, multiAgent)) {
				t.Errorf("%s multi=%t: verification request must allow tools and include decision examples", schema, multiAgent)
			}
		}
	}
}

func TestDecisionPromptAfterVerification(t *testing.T) {
	e := explorationState{
		Phase: phaseExploring, TaskType: "modification", ModificationConfirmed: true,
		Policy: config.ExplorationBudget{InitialTurns: 12, MaxExtensions: 2}, Used: 12,
		ModificationEvidence: []modificationEvidence{{Batch: 23}},
		Accounting: []explorationAccounting{
			{Batch: 24, Purpose: "verification", Calls: map[string]string{"test": "verification"}, Outcome: "known"},
		},
	}
	for _, tc := range []struct {
		name, payload  string
		failed, passed bool
	}{
		{name: "failed", payload: `{"exit_code":1}`, failed: true},
		{name: "passed", payload: `{"exit_code":0}`, passed: true},
		{name: "running", payload: `{"state":"running"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			durable := &state.DurableState{ToolExecutions: []*state.ToolResult{{
				Batch: 24, ToolCallId: "test", ToolName: "exec", Status: "success",
				Result: fmt.Sprintf(`[{"type":"text","text":%q}]`, tc.payload),
			}}}
			ctx := state.NewReactContext(durable)
			prompt := e.decisionContext(ctx, config.LineProtocolLLMOutputSchema, durable, false).ModelRequest().TrailingContext
			_, afterState, found := strings.Cut(prompt, "Exploration state:")
			if !found || strings.Contains(afterState, "最近一次验证失败") != tc.failed {
				t.Fatalf("unexpected verification guidance after state: %s", afterState)
			}
			if tc.failed && (!strings.Contains(afterState, "获批后再调用 read_file 或 grep") || !strings.Contains(afterState, "选择 implement")) {
				t.Fatalf("missing next decision guidance: %s", afterState)
			}
			completion := "直接返回 completed，省略 exploration 和工具调用"
			if strings.Contains(afterState, completion) != tc.passed {
				t.Fatalf("unexpected completion guidance after state: %s", afterState)
			}
			if tc.passed && (!strings.Contains(afterState, "逐项核对用户要求的行为") || !strings.Contains(afterState, "单独提交 exploration.choice=extend，获批后再读取或搜索")) {
				t.Fatalf("missing guidance for incomplete features after a passing check: %s", afterState)
			}
			pending := e
			pending.Pending = true
			request := pending.decisionContext(ctx, config.LineProtocolLLMOutputSchema, durable, false).ModelRequest()
			prompt = request.TrailingContext
			if request.AllowTools || strings.Contains(prompt, completion) != tc.passed ||
				!strings.Contains(prompt, "直接返回 failed") || strings.Contains(prompt, "skip_next_operation") {
				t.Fatalf("unexpected correction prompt: %s", prompt)
			}
		})
	}
}

func TestDecisionPromptRetainsFailedFullSuiteAfterTargetPass(t *testing.T) {
	e := explorationState{
		Phase: phaseExploring, TaskType: "modification", ModificationConfirmed: true,
		Policy: config.ExplorationBudget{InitialTurns: 1}, Used: 1,
		ModificationEvidence: []modificationEvidence{{Batch: 2}},
		Accounting: []explorationAccounting{
			{Batch: 3, Purpose: "verification", Calls: map[string]string{"full": "verification"}, Outcome: "known"},
			{Batch: 4, Purpose: "workspace_check", Calls: map[string]string{"target": "verification", "status": "workspace_check"}, Outcome: "known"},
		},
	}
	full := `{"command":"go","args":["test","./..."]}`
	target := `{"command":"go","args":["test",".","-run","^TestTarget$"]}`
	durable := &state.DurableState{
		CompletionCriteria: []string{"go test ./... must pass"},
		ToolExecutions: []*state.ToolResult{
			{Batch: 3, ToolCallId: "full", ToolName: "exec", Status: "success", Arguments: full, Result: `[{"type":"text","text":"{\"exit_code\":1}"}]`},
			{Batch: 4, ToolCallId: "target", ToolName: "exec", Status: "success", Arguments: target, Result: `[{"type":"text","text":"{\"exit_code\":0}"}]`},
		},
	}
	request := e.decisionContext(state.NewReactContext(durable), config.JsonLLMOutputSchema, durable, false).ModelRequest()
	for _, expected := range []string{full + " — 失败", target + " — 通过", "若要求全量测试通过"} {
		if !strings.Contains(request.TrailingContext, expected) {
			t.Fatalf("model request missing scoped verification evidence %q", expected)
		}
	}
}
