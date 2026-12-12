package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/collie-agent/codex-go/internal/config"
	fileContext "github.com/collie-agent/codex-go/internal/context"
	filemcp "github.com/collie-agent/codex-go/internal/mcp"
)

func TestReactExpiresDiscoveryResultsAndRetainsOtherToolHistory(t *testing.T) {
	for _, tc := range []struct {
		name, settings string
		visibleTurns   int
	}{
		{"default", "", 3},
		{"one", "  discovery_result_retention_turns: 1\n", 1},
		{"zero", "  discovery_result_retention_turns: 0\n", 0},
		{"unlimited", "  discovery_result_retention_turns: -1\n", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testDiscoveryResultRetention(t, tc.settings, tc.visibleTurns)
		})
	}
}

func testDiscoveryResultRetention(t *testing.T, settings string, visibleTurns int) {
	t.Helper()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "sample.txt"), []byte("first\nsecond\nthird\n"), 0600); err != nil {
		t.Fatal(err)
	}
	turn := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		turn++
		var request struct {
			Input []struct {
				Type   string `json:"type"`
				CallID string `json:"call_id"`
				Output string `json:"output"`
			} `json:"input"`
		}
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		var order, wantOrder []string
		for _, item := range request.Input {
			if item.CallID != "" {
				order = append(order, item.Type+":"+item.CallID)
			}
			if item.Type == "function_call_output" && (item.CallID == "discovery_glob" || item.CallID == "discovery_list_dir") && item.Output == "" {
				t.Errorf("turn %d: empty discovery result for %s", turn, item.CallID)
			}
		}
		addPair := func(id string) {
			wantOrder = append(wantOrder, "function_call:"+id, "function_call_output:"+id)
		}
		addDiscovery := func() {
			addPair("discovery_glob")
			addPair("discovery_list_dir")
		}
		if turn >= 2 && visibleTurns == -1 {
			addDiscovery()
		}
		for readTurn := 2; readTurn < turn; readTurn++ {
			addPair(fmt.Sprintf("read_%d", readTurn))
		}
		if turn >= 2 && visibleTurns >= 0 && turn <= 1+visibleTurns {
			addDiscovery()
		}
		if !slices.Equal(order, wantOrder) {
			t.Errorf("turn %d: tool message order = %v, want %v", turn, order, wantOrder)
		}
		call := func(id, name, args string) any {
			return map[string]any{"type": "function_call", "id": "fc_" + id, "call_id": id, "name": name, "arguments": args}
		}
		switch turn {
		case 1:
			writeObservationResponse(w, []any{
				call("discovery_glob", "glob", `{"pattern":"*.txt"}`),
				call("discovery_list_dir", "list_dir", `{"path":"."}`),
			})
		case 2, 3, 4:
			writeObservationResponse(w, []any{call(fmt.Sprintf("read_%d", turn), "read_file", fmt.Sprintf(`{"path":"sample.txt","offset":%d,"limit":1}`, turn-1))})
		default:
			writeObservationResponse(w, []any{observationMessage(`{"status":"completed","answer":"done"}`)})
		}
	}))
	defer server.Close()
	process, err := NewReactProcess[ReactResult](t.Context(), filemcp.Config{Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "agent.yaml")
	data := "name: react\nbase:\n" + settings + "  allow_tools: [glob, list_dir, read_file]\n  llm:\n    base_url: " + server.URL + "\n    api_key: test\n    model: test\n    output_schema: json_llm_output\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadAgentConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	durable := &fileContext.DurableState{CompletionCriteria: []string{"original task verified"}, RunId: "retention", Goal: "inspect workspace"}
	registered := false
	process.SetCheckpoint(func() error {
		if len(durable.ToolExecutions) == 2 && durable.ToolExecutions[0].Status == "" && durable.ToolExecutions[1].Status == "" {
			registered = true
		}
		return nil
	})
	result, _, err := process.Run(cfg, durable)
	if len(durable.ToolExecutions) != 5 || durable.ToolExecutions[0].Result == "" || durable.ToolExecutions[1].Result == "" {
		t.Error("complete execution history was not retained")
	}
	if !registered {
		t.Error("batch not registered before execution")
	}
	if err != nil || result.Answer != "done" || turn != 5 {
		t.Fatalf("Run = %+v, %v; requests = %d", result, err, turn)
	}
}
