package integration_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/collie-agent/codex-go/internal/database"
)

func TestCLIResumesIndependentDelegationsToSameAgent(t *testing.T) {
	binary := buildCommands(t)[1]
	mcp := buildMCP(t)
	forEachRunBackend(t, func(t *testing.T, backend runTestBackend) {
		workspace := t.TempDir()
		for path, contents := range map[string]string{"first.txt": "first source value", "second.txt": "second source value"} {
			if err := os.WriteFile(filepath.Join(workspace, path), []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
		}
		store := database.NewRunStore(backend.open(t))
		run, err := store.Create(t.Context(), "", "Summarize the two sources", workspace, "multi-agent")
		if err != nil {
			t.Fatal(err)
		}

		var entryCalls, firstCalls, secondCalls atomic.Int32
		waiting := make(chan struct{}, 1)
		release := make(chan struct{})
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct{ Input string }
			if err := decodeModelRequest(r.Body, &req); err != nil {
				t.Error(err)
				http.Error(w, "invalid model request", http.StatusBadRequest)
				return
			}
			_, task, _ := strings.Cut(req.Input, `"delegated_task":`)
			task, _, _ = strings.Cut(task, `,"reports":`)
			switch {
			case strings.Contains(task, `"goal":"inspect first source"`):
				if firstCalls.Add(1) == 1 {
					writeDelegationRead(w, "read-first", "first.txt")
					return
				}
				writeModelResult(w, `{"result":{"status":"completed","answer":"first report"},"next":[]}`)
			case strings.Contains(task, `"goal":"inspect second source"`):
				switch secondCalls.Add(1) {
				case 1:
					writeDelegationRead(w, "read-second", "second.txt")
				case 2:
					// The confirmed read has been saved before the next model round.
					waiting <- struct{}{}
					select {
					case <-r.Context().Done():
					case <-release:
					}
				default:
					if !strings.Contains(req.Input, "second source value") || strings.Contains(req.Input, "first source value") {
						t.Error("resumed worker did not receive only its own confirmed read")
					}
					writeModelResult(w, `{"result":{"status":"completed","answer":"second report"},"next":[]}`)
				}
			default:
				if entryCalls.Add(1) == 1 {
					writeModelResult(w, `{"entry_completion_criteria":["both sources summarized"],"result":{"status":"completed","answer":"delegate summaries"},"next":[{"agent":"worker","task":"inspect first source","completion_criteria":["first source read"]},{"agent":"worker","task":"inspect second source","completion_criteria":["second source read"]}]}`)
					return
				}
				if !strings.Contains(req.Input, "first report") || !strings.Contains(req.Input, "second report") {
					t.Error("coordinator did not receive both worker reports")
				}
				writeModelResult(w, `{"result":{"status":"completed","answer":"both sources summarized"},"next":[]}`)
			}
		}))
		defer model.Close()
		defer close(release)

		config := writeDelegationConfig(t, backend, model.URL)
		args := []string{"--run-id", run.RunID}
		process, finish := startReactCLI(t, reactCLI(t, backend, binary, mcp, config, args...))
		select {
		case <-waiting:
		case <-time.After(10 * time.Second):
			err, logs := finish()
			t.Fatalf("second worker did not reach its post-tool model request: %v\n%s", err, logs)
		}
		var before []database.ConversationAgent
		deadline := time.After(5 * time.Second)
		for before == nil {
			runs, err := store.ConversationRuns(t.Context(), run.ConvID)
			if err != nil {
				t.Fatal(err)
			}
			if len(runs) == 1 && len(runs[0].Agents) == 3 &&
				runs[0].Agents[1].Status == "completed" && len(runs[0].Agents[2].ToolCalls) == 1 {
				before = runs[0].Agents
				break
			}
			select {
			case <-deadline:
				t.Fatalf("missing checkpoint for completed worker and unfinished worker: %+v", runs)
			case <-time.After(20 * time.Millisecond):
			}
		}
		if err := process.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		finish()

		err, logs := runLoggedCommand(t, reactCLI(t, backend, binary, mcp, config, args...))
		if err != nil || !strings.Contains(logs, "final answer: both sources summarized") {
			t.Fatalf("resume: %v\n%s", err, logs)
		}
		if entryCalls.Load() != 2 || firstCalls.Load() != 2 || secondCalls.Load() != 3 {
			t.Fatalf("model calls entry=%d first=%d second=%d", entryCalls.Load(), firstCalls.Load(), secondCalls.Load())
		}

		runs := readReactConversation(t, backend, run.ConvID)
		if len(runs) != 1 || runs[0].RunID != run.RunID || runs[0].Status != "completed" || !strings.Contains(string(runs[0].Result), "both sources summarized") || len(runs[0].Agents) != 3 {
			t.Fatalf("original run did not complete with both delegations: %+v", runs)
		}
		agents := runs[0].Agents
		if agents[0].AgentInstanceID != before[0].AgentInstanceID || agents[0].AgentInstanceID == "" ||
			agents[0].ParentAgentInstanceID != "" || agents[1].AgentInstanceID == agents[2].AgentInstanceID {
			t.Fatalf("invalid participation tree: %+v", agents)
		}
		for i, want := range []struct{ goal, answer, call, value string }{
			{"inspect first source", "first report", "read-first", "first source value"},
			{"inspect second source", "second report", "read-second", "second source value"},
		} {
			old, worker := before[i+1], agents[i+1]
			if worker.AgentInstanceID == "" || worker.AgentInstanceID != old.AgentInstanceID || worker.ParentAgentInstanceID != agents[0].AgentInstanceID ||
				worker.AgentName != "worker" || worker.Goal != want.goal || worker.Status != "completed" || worker.Result == nil || worker.Result.Answer != want.answer ||
				len(old.Turns) != 1 || len(worker.Turns) != 1 || worker.Turns[0].ExecutionID == "" || worker.Turns[0].ExecutionID != old.Turns[0].ExecutionID ||
				len(worker.ToolCalls) != 1 || worker.ToolCalls[0].ExecutionID != worker.Turns[0].ExecutionID ||
				worker.ToolCalls[0].CallID != want.call || !strings.Contains(worker.ToolCalls[0].Result, want.value) {
				t.Fatalf("worker lost delegation or execution progress: before=%+v after=%+v", old, worker)
			}
		}
		if agents[1].Turns[0].ExecutionID == agents[2].Turns[0].ExecutionID {
			t.Fatal("independent workers shared one execution instance")
		}
	})
}

func writeDelegationRead(w http.ResponseWriter, id, path string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "completed", "output": []any{
		map[string]any{"type": "function_call", "id": "fc_" + id, "call_id": id, "name": "read_file", "arguments": fmt.Sprintf(`{"path":%q}`, path)},
	}})
}

func writeDelegationConfig(t *testing.T, backend runTestBackend, modelURL string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "multi.yaml")
	data := fmt.Sprintf(`name: multi-agent
multi-agent:
  entry: coordinator
  max_rounds: 10
  max_parallel: 2
base:
  allow_tools: [read_file]
  llm:
    base_url: %q
    api_key: test
    model: test
agents:
  coordinator:
    next_agents: [worker]
  worker:
    next_agents: [coordinator]
`, modelURL)
	if backend.sqlitePath != "" {
		data += fmt.Sprintf("persistence:\n  driver: sqlite\n  path: %q\n", backend.sqlitePath)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
