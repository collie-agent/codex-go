package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/collie-agent/codex-go/internal/database"
	"github.com/collie-agent/codex-go/internal/server"
	"github.com/collie-agent/codex-go/internal/testutil"
)

func TestReactResumeCompetingProcesses(t *testing.T) {
	binary := buildCommands(t)[1]
	mcp := buildMCP(t)
	forEachRunBackend(t, func(t *testing.T, backend runTestBackend) {
		store := database.NewRunStore(backend.open(t))
		run, err := store.Create(t.Context(), "", "original goal", t.TempDir(), "react")
		if err != nil {
			t.Fatal(err)
		}
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if testutil.RespondWithCriteria(t, w, r) {
				return
			}
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-release:
				writeModelResult(w, `{"status":"completed","answer":"taken over"}`)
			case <-r.Context().Done():
			}
		}))
		defer model.Close()
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
		}()
		config := backend.config(t, model.URL)
		args := []string{"--run-id", run.RunID}
		owner, finish := startReactCLI(t, reactCLI(t, backend, binary, mcp, config, args...))
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("owner did not reach the model")
		}
		err, logs := runLoggedCommand(t, reactCLI(t, backend, binary, mcp, config, args...))
		if err == nil || !strings.Contains(logs, "already running") {
			t.Fatalf("competing resume: %v\n%s", err, logs)
		}
		select {
		case <-entered:
			t.Fatal("competitor reached the model")
		default:
		}
		if err := owner.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		finish()
		close(release)
		err, logs = runLoggedCommand(t, reactCLI(t, backend, binary, mcp, config, args...))
		if err != nil || !strings.Contains(logs, "final answer: taken over") {
			t.Fatalf("resume after owner exit: %v\n%s", err, logs)
		}
		runs := readReactConversation(t, backend, run.ConvID)
		if len(runs) != 1 || runs[0].RunID != run.RunID || runs[0].Status != "completed" || !strings.Contains(string(runs[0].Result), "taken over") {
			t.Fatalf("takeover changed run identity or lost its result: %+v", runs)
		}
	})
}

func TestReactInterruptWhileToolWaitsAllowsIndependentRun(t *testing.T) {
	binary := buildCommands(t)[1]
	mcp := buildMCP(t)
	forEachRunBackend(t, func(t *testing.T, backend runTestBackend) {
		workspace := t.TempDir()
		store := database.NewRunStore(backend.open(t))
		run, err := store.Create(t.Context(), "", "original waiting goal", workspace, "react")
		if err != nil {
			t.Fatal(err)
		}
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if testutil.RespondWithCriteria(t, w, r) {
				return
			}
			var req struct{ Input string }
			if err := decodeModelRequest(r.Body, &req); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch {
			case strings.Contains(req.Input, "follow-up goal"):
				for _, want := range []string{"original waiting goal", "waiting-call", "outcome unknown"} {
					if !strings.Contains(req.Input, want) {
						t.Errorf("follow-up model request missing %q", want)
					}
				}
				writeModelResult(w, `{"status":"completed","answer":"follow-up completed"}`)
			case strings.Contains(req.Input, "independent goal"):
				writeModelResult(w, `{"status":"completed","answer":"independent completed"}`)
			default:
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"id":"wait","status":"completed","output":[{"type":"function_call","id":"fc_wait","call_id":"waiting-call","name":"exec","arguments":"{\"command\":\"python3\",\"args\":[\"-c\",\"import pathlib,time; pathlib.Path('ready').touch(); time.sleep(25)\"]}"}]}`)
			}
		}))
		defer model.Close()
		config := backend.config(t, model.URL, "  allow_tools: [exec]\n")
		args := []string{"--run-id", run.RunID}
		owner, finish := startReactCLI(t, reactCLI(t, backend, binary, mcp, config, args...))
		deadline := time.Now().Add(10 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(workspace, "ready")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("tool did not start")
			}
			time.Sleep(20 * time.Millisecond)
		}
		independent, err := store.Create(t.Context(), "", "independent goal", t.TempDir(), "react")
		if err != nil {
			t.Fatal(err)
		}
		err, logs := runLoggedCommand(t, reactCLI(t, backend, binary, mcp, config, "--run-id", independent.RunID))
		if err != nil || !strings.Contains(logs, "final answer: independent completed") {
			t.Fatalf("independent run: %v\n%s", err, logs)
		}
		independentRuns := readReactConversation(t, backend, independent.ConvID)
		if len(independentRuns) != 1 || independentRuns[0].Status != "completed" || !strings.Contains(string(independentRuns[0].Result), "independent completed") {
			t.Fatalf("independent run did not save its result: %+v", independentRuns)
		}
		waitingRuns := readReactConversation(t, backend, run.ConvID)
		if len(waitingRuns) != 1 || waitingRuns[0].Status != "running" {
			t.Fatalf("owner stopped before the independent run completed: %+v", waitingRuns)
		}
		if err := owner.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		err, logs = finish()
		if err == nil || !strings.Contains(logs, "interrupted state saved") {
			t.Fatalf("interrupted owner: %v\n%s", err, logs)
		}
		err, logs = runLoggedCommand(t, reactCLI(t, backend, binary, mcp, config, args...))
		if err == nil || !strings.Contains(logs, "cannot be resumed") {
			t.Fatalf("resume interrupted run: %v\n%s", err, logs)
		}
		err, logs = runLoggedCommand(t, reactCLI(t, backend, binary, mcp, config, "--task", "follow-up goal", "--workspace", workspace, "--conv-id", run.ConvID))
		if err != nil || !strings.Contains(logs, "final answer: follow-up completed") {
			t.Fatalf("follow-up: %v\n%s", err, logs)
		}
		runs := readReactConversation(t, backend, run.ConvID)
		if len(runs) != 2 {
			t.Fatalf("expected original and follow-up runs: %+v", runs)
		}
		for _, saved := range runs {
			if saved.RunID == run.RunID {
				if saved.Status != "interrupted" || !slices.ContainsFunc(saved.ToolCalls, func(call database.ConversationToolCall) bool {
					return call.CallID == "waiting-call" && call.Status == ""
				}) {
					t.Fatalf("original run lost interrupted state or tool history: %+v", saved)
				}
			} else if saved.Goal != "follow-up goal" || saved.Status != "completed" || !strings.Contains(string(saved.Result), "follow-up completed") || slices.ContainsFunc(saved.ToolCalls, func(call database.ConversationToolCall) bool {
				return call.CallID == "waiting-call"
			}) {
				t.Fatalf("follow-up run lost its result or copied tool records: %+v", saved)
			}
		}
	})
}

func reactCLI(t *testing.T, backend runTestBackend, binary, mcp, config string, args ...string) *exec.Cmd {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, binary, append([]string{"--config", config, "--mcp-command", mcp, "--timeout", "35s"}, args...)...)
	cmd.Env = append(os.Environ(), "CODEX_MYSQL_URL="+backend.mysqlURL)
	return cmd
}

func startReactCLI(t *testing.T, cmd *exec.Cmd) (*exec.Cmd, func() (error, string)) {
	t.Helper()
	logDir := t.TempDir()
	cmd.Args = append(cmd.Args, "--log-dir", logDir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
	})
	return cmd, func() (error, string) {
		select {
		case err := <-done:
			done <- err
			logs, readErr := os.ReadFile(filepath.Join(logDir, "codex.log"))
			if readErr != nil {
				t.Fatalf("read command log: %v (command error: %v)", readErr, err)
			}
			return err, string(logs)
		case <-time.After(10 * time.Second):
			t.Fatal("command did not exit")
			return nil, ""
		}
	}
}

func readReactConversation(t *testing.T, backend runTestBackend, convID string) []database.ConversationRun {
	t.Helper()
	response := httptest.NewRecorder()
	server.New(nil, database.NewRunStore(backend.open(t))).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/conversations/"+convID+"/runs", nil))
	var body struct {
		Runs []database.ConversationRun `json:"runs"`
	}
	if response.Code != http.StatusOK {
		t.Fatalf("conversation response: status=%d body=%s", response.Code, response.Body.String())
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Runs
}
