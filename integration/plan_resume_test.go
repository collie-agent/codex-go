package integration_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/collie-agent/codex-go/internal/agent"
	state "github.com/collie-agent/codex-go/internal/context"
	"github.com/collie-agent/codex-go/internal/database"
	"github.com/collie-agent/codex-go/internal/testutil"
)

func TestPlanResumeAfterProcessExitKeepsUnfinishedExecution(t *testing.T) {
	binary, mcp := buildCommands(t)[1], buildMCP(t)
	forEachRunBackend(t, func(t *testing.T, backend runTestBackend) {
		ctx := t.Context()
		workspace := t.TempDir()
		if err := os.WriteFile(filepath.Join(workspace, "draft.txt"), []byte("confirmed draft contents"), 0600); err != nil {
			t.Fatal(err)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		var calls, allCalls atomic.Int32
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			allCalls.Add(1)
			if testutil.RespondWithCriteria(t, w, r, "report exists") {
				return
			}
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			var req struct{ Model, Input string }
			if err := decodeModelRequest(bytes.NewReader(data), &req); err != nil {
				t.Error(err)
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			switch calls.Add(1) {
			case 1:
				if req.Model != "planner" {
					t.Errorf("first request model = %q, want planner", req.Model)
				}
				writeModelResult(w, `{"StepExecutions":[
					{"StepId":"inspect","Intent":"inspect source","CompletionCriteria":"source inspected","Status":"pending","Revision":1},
					{"StepId":"report","Intent":"finish report","CompletionCriteria":"report checked","Status":"pending","Revision":1}
				]}`)
			case 2:
				if req.Model != "test" || !strings.Contains(req.Input, "## CurrentStep\n\n> inspect source") {
					t.Errorf("expected the first step, model=%q input=%s", req.Model, req.Input)
				}
				writeModelResult(w, `{"status":"completed","answer":"source inspected","Observation":["source read"],"CompletionEvidence":["source checked"]}`)
			case 3:
				if req.Model != "test" || !strings.Contains(req.Input, "## CurrentStep\n\n> finish report") {
					t.Errorf("expected the second step, model=%q input=%s", req.Model, req.Input)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"response_read","status":"completed","output":[{"type":"function_call","id":"fc_read","call_id":"read-report","name":"read_file","arguments":"{\"path\":\"draft.txt\"}"}]}`))
			case 4:
				if !bytes.Contains(data, []byte("confirmed draft contents")) {
					t.Error("tool result missing before process exit")
				}
				close(entered)
				select {
				case <-r.Context().Done():
				case <-release:
				}
			case 5:
				if req.Model != "test" || !strings.Contains(req.Input, "## CurrentStep\n\n> finish report") ||
					!strings.Contains(req.Input, "confirmed draft contents") {
					t.Errorf("resume lost the unfinished step or its tool history: model=%q input=%s", req.Model, req.Input)
				}
				writeModelResult(w, `{"status":"completed","answer":"report finished","Observation":["report written"],"CompletionEvidence":["report checked"]}`)
			default:
				t.Error("unexpected model call after the plan should have finished")
				http.Error(w, "unexpected model request", http.StatusBadRequest)
			}
		}))
		defer model.Close()
		defer close(release)

		cfg := backend.config(t, model.URL, "  allow_tools: [read_file]\nagents:\n  plan:\n    llm:\n      base_url: "+model.URL+"\n      api_key: test\n      model: planner\n")
		args := []string{"--mode", "plan-execute", "--task", "inspect and report", "--workspace", workspace}
		cmd, wait := startReactCLI(t, reactCLI(t, backend, binary, mcp, cfg, args...))
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
			err, logs := wait()
			t.Fatalf("first process did not reach the unfinished step: %v\n%s", err, logs)
		}
		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		err, logs := wait()
		if err == nil {
			t.Fatalf("first process exited successfully before completing the step: %s", logs)
		}
		ids := regexp.MustCompile(`run_id=([a-f0-9]+) conv_id=([a-f0-9]+)`).FindStringSubmatch(logs)
		if len(ids) != 3 {
			t.Fatalf("missing run and conversation IDs: %s", logs)
		}
		runID, convID := ids[1], ids[2]
		before, err := database.NewRunStore(backend.open(t)).Steps(ctx, runID)
		if err != nil || len(before) != 2 || before[0].Status != "completed" || before[1].Status != "running" ||
			before[0].ExecutionID == "" || before[1].ExecutionID == "" || before[0].ExecutionID == before[1].ExecutionID {
			t.Fatalf("steps at process exit: %+v, %v", before, err)
		}

		beforeResume := allCalls.Load()
		err, logs = runLoggedCommand(t, reactCLI(t, backend, binary, mcp, cfg, "--mode", "plan-execute", "--run-id", runID))
		if resumeCalls := allCalls.Load() - beforeResume; err != nil || !strings.Contains(logs, "[INFO] final answer: report finished\n") || resumeCalls != 1 {
			t.Fatalf("resume: %v, model requests=%d\n%s", err, resumeCalls, logs)
		}

		reopened := database.NewRunStore(backend.open(t))
		steps, err := reopened.Steps(ctx, runID)
		if err != nil || len(steps) != 2 {
			t.Fatalf("saved steps: %+v, %v", steps, err)
		}
		for i, want := range []struct {
			stepID, executionID, observation, evidence string
		}{
			{"inspect", before[0].ExecutionID, "source read", "source checked"},
			{"report", before[1].ExecutionID, "report written", "report checked"},
		} {
			got := steps[i]
			if got.StepID != want.stepID || got.ExecutionID != want.executionID || got.Status != "completed" ||
				!reflect.DeepEqual(got.Observation, []string{want.observation}) ||
				!reflect.DeepEqual(got.CompletionEvidence, []string{want.evidence}) {
				t.Errorf("step %d: %+v, want %+v", i, got, want)
			}
		}
		runs := readReactConversation(t, backend, convID)
		if len(runs) != 1 || runs[0].RunID != runID || runs[0].Status != "completed" {
			t.Fatalf("resume did not complete the original run: %+v", runs)
		}
		toolCalls := runs[0].ToolCalls
		if len(toolCalls) != 1 || toolCalls[0].CallID != "read-report" ||
			toolCalls[0].ExecutionID != before[1].ExecutionID || toolCalls[0].Status != "success" {
			t.Fatalf("confirmed tool call moved execution or repeated: %+v", toolCalls)
		}
		var result agent.ReactResult
		if err := json.Unmarshal(runs[0].Result, &result); err != nil {
			t.Fatal(err)
		}
		if result.Answer != "report finished" || !reflect.DeepEqual(result.CompletionEvidence, []string{"report checked"}) {
			t.Errorf("final result: %+v", result)
		}
	})
}

func TestPlanResumeFinalizesSavedLastExecutionWithoutModel(t *testing.T) {
	binary, mcp := buildCommands(t)[1], buildMCP(t)
	forEachRunBackend(t, func(t *testing.T, backend runTestBackend) {
		ctx := t.Context()
		store := database.NewRunStore(backend.open(t))
		run, err := store.Create(ctx, "", "report findings", t.TempDir(), "plan-execute")
		if err != nil {
			t.Fatal(err)
		}
		run.Status = "running"
		lastExecution := run.RunID + "-final"
		result := json.RawMessage(`{"status":"completed","answer":"already saved","Observation":["findings reported"],"CompletionEvidence":["report verified"]}`)
		// 保存最后一次执行的结果，模拟进程在写入步骤和运行终态前退出。
		checkpoint := &state.DurableState{
			RunId: run.RunID, ExecutionID: lastExecution, Goal: run.Goal,
			ExecutionResult: result, CompletionCriteria: []string{"report verified"},
			StepExecutions: []state.StepExecution{
				{StepId: "final", ExecutionID: lastExecution, Status: state.RunningExecutionStatus, Revision: 1, Intent: "report findings", CompletionCriteria: "report verified"},
			},
		}
		if err := store.SaveDurableCheckpoint(ctx, &run, checkpoint, "plan-execute"); err != nil {
			t.Fatal(err)
		}
		var calls atomic.Int32
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			http.Error(w, "unexpected model request", http.StatusBadRequest)
		}))
		defer model.Close()

		cfg := backend.config(t, model.URL)
		err, logs := runLoggedCommand(t, reactCLI(t, backend, binary, mcp, cfg, "--mode", "plan-execute", "--run-id", run.RunID))
		if err != nil || !strings.Contains(logs, "[INFO] final answer: already saved\n") || calls.Load() != 0 {
			t.Fatalf("finalize saved execution: %v, model requests=%d\n%s", err, calls.Load(), logs)
		}

		reopened := database.NewRunStore(backend.open(t))
		steps, err := reopened.Steps(ctx, run.RunID)
		if err != nil || len(steps) != 1 || steps[0].Status != "completed" || steps[0].ExecutionID != lastExecution ||
			!reflect.DeepEqual(steps[0].Observation, []string{"findings reported"}) ||
			!reflect.DeepEqual(steps[0].CompletionEvidence, []string{"report verified"}) {
			t.Fatalf("last step was not completed from its saved result: %+v, %v", steps, err)
		}
		runs := readReactConversation(t, backend, run.ConvID)
		if len(runs) != 1 || runs[0].RunID != run.RunID || runs[0].Status != "completed" {
			t.Fatalf("resume did not complete the original run: %+v", runs)
		}
		var saved agent.ReactResult
		if err := json.Unmarshal(runs[0].Result, &saved); err != nil {
			t.Fatal(err)
		}
		if saved.Answer != "already saved" || !reflect.DeepEqual(saved.Observation, []string{"findings reported"}) ||
			!reflect.DeepEqual(saved.CompletionEvidence, []string{"report verified"}) {
			t.Errorf("final result: %+v", saved)
		}
	})
}
