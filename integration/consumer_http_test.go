package integration_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/collie-agent/codex-go/internal/database"
	"github.com/collie-agent/codex-go/internal/testutil"
)

func TestConsumerRunsAreVisibleThroughConfiguredServer(t *testing.T) {
	binaries := t.TempDir()
	build := exec.Command("go", "build", "-o", binaries, "./cmd/codex-server", "./cmd/codex-consumer")
	build.Dir = ".."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build server and consumer: %v: %s", err, output)
	}

	forEachRunBackend(t, func(t *testing.T, backend runTestBackend) {
		const goal = "inspect queued workspace"
		workspace := t.TempDir()
		store := database.NewRunStore(backend.open(t))
		prior, err := store.Create(t.Context(), "", "earlier task", workspace, "react")
		if err != nil {
			t.Fatal(err)
		}
		prior.Status = "completed"
		prior.Result = json.RawMessage(`{"status":"completed","answer":"earlier result"}`)
		if err := store.Save(t.Context(), &prior); err != nil {
			t.Fatal(err)
		}

		var calls atomic.Int32
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if testutil.RespondWithCriteria(t, w, r) {
				return
			}
			switch calls.Add(1) {
			case 1:
				writeModelResult(w, `{"entry_completion_criteria":["inspection reported"],"result":{"status":"completed","answer":"delegate inspection"},"next":[{"agent":"worker","task":"inspect files","completion_criteria":["files checked"]}]}`)
			case 2:
				writeModelResult(w, `{"result":{"status":"completed","answer":"files checked"},"next":[]}`)
			default:
				writeModelResult(w, `{"result":{"status":"completed","answer":"inspection done"},"next":[]}`)
			}
		}))
		t.Cleanup(model.Close)

		_, redisAddr := testutil.StartRedis(t)
		agentYAML := fmt.Sprintf(`name: multi-agent
log_level: error
redis:
  addr: %s
multi-agent:
  entry: supervisor
  max_rounds: 10
  max_parallel: 1
base:
  llm:
    base_url: %s
    api_key: test
    model: test
agents:
  supervisor:
    instruction: supervise
    next_agents: [worker]
  worker:
    instruction: inspect files
`, redisAddr, model.URL)
		serverArgs := []string{"--redis-url", "redis://" + redisAddr + "/0"}
		if backend.sqlitePath != "" {
			persistence := fmt.Sprintf("persistence:\n  driver: sqlite\n  path: %q\n", backend.sqlitePath)
			agentYAML += persistence
			serverArgs = append(serverArgs, "--config", writeMigrationConfig(t, persistence))
		}
		agentConfig := filepath.Join(t.TempDir(), "agent.yaml")
		if err := os.WriteFile(agentConfig, []byte(agentYAML), 0600); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		addr := consumerHTTPAddress(t)
		endpoint := "http://" + addr
		server := startConsumerHTTPCommand(t, ctx, binaries, "codex-server", backend.mysqlURL, append(serverArgs, "--addr", addr)...)
		client := &http.Client{Timeout: 15 * time.Second}
		historyPath := "/conversations/" + prior.ConvID + "/runs"
		waitForConsumerHTTPServer(t, ctx, client, endpoint+historyPath, server)
		consumer := startConsumerHTTPCommand(t, ctx, binaries, "codex-consumer", backend.mysqlURL, "--config", agentConfig)

		task := struct {
			ID string `json:"task_id"`
		}{}
		payload := fmt.Sprintf(`{"input":%q,"workspace":%q,"conv_id":%q}`, goal, workspace, prior.ConvID)
		consumerHTTPJSON(t, ctx, client, http.MethodPost, endpoint+"/tasks", payload, http.StatusCreated, &task)
		if task.ID == "" {
			t.Fatal("task creation returned an empty task ID")
		}
		runID := waitForConsumerTask(t, ctx, client, endpoint+"/tasks/"+task.ID+"/events", consumer)

		var history struct {
			ConvID string                     `json:"conv_id"`
			Runs   []database.ConversationRun `json:"runs"`
		}
		consumerHTTPJSON(t, ctx, client, http.MethodGet, endpoint+historyPath, "", http.StatusOK, &history)
		if history.ConvID != prior.ConvID || len(history.Runs) != 2 || history.Runs[0].RunID != prior.RunID {
			t.Fatalf("unexpected conversation history: %+v", history)
		}
		saved := history.Runs[1]
		var result []struct {
			Result struct {
				Answer string `json:"answer"`
			} `json:"result"`
		}
		if err := json.Unmarshal(saved.Result, &result); err != nil {
			t.Fatalf("decode saved run result %s: %v", saved.Result, err)
		}
		if saved.RunID != runID || saved.ConvID != prior.ConvID || saved.Goal != goal || saved.Status != "completed" || saved.Mode != "multi-agent" || len(result) != 1 || result[0].Result.Answer != "inspection done" || len(saved.Agents) != 2 {
			t.Fatalf("unexpected queued run: %+v, result=%+v", saved, result)
		}
		root, worker := saved.Agents[0], saved.Agents[1]
		if root.AgentInstanceID == "" || root.AgentName != "supervisor" || root.ParentAgentInstanceID != "" || root.Status != "completed" ||
			worker.AgentInstanceID == "" || worker.AgentInstanceID == root.AgentInstanceID || worker.ParentAgentInstanceID != root.AgentInstanceID ||
			worker.AgentName != "worker" || worker.Goal != "inspect files" || worker.Status != "completed" || worker.Result == nil || worker.Result.Answer != "files checked" {
			t.Fatalf("unexpected agent participation: root=%+v worker=%+v", root, worker)
		}

		// 中断接口的终态响应依赖服务端从数据库查到已完成的运行。
		var interruption struct {
			Status string `json:"status"`
		}
		consumerHTTPJSON(t, ctx, client, http.MethodPost, endpoint+"/runs/"+runID+"/interrupt", "", http.StatusConflict, &interruption)
		if interruption.Status != "terminal" {
			t.Fatalf("interrupt response: %+v", interruption)
		}
	})
}

type consumerHTTPCommand struct {
	done   chan struct{}
	err    error
	logDir string
	stderr bytes.Buffer
}

func startConsumerHTTPCommand(t *testing.T, ctx context.Context, binaries, name, mysqlURL string, args ...string) *consumerHTTPCommand {
	t.Helper()
	process := &consumerHTTPCommand{done: make(chan struct{}), logDir: t.TempDir()}
	cmd := exec.CommandContext(ctx, filepath.Join(binaries, name), append(args, "--log-dir", process.logDir)...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "CODEX_MYSQL_URL="+mysqlURL)
	cmd.Stderr = &process.stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		process.err = cmd.Wait()
		close(process.done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-process.done
		if t.Failed() {
			t.Logf("%s diagnostics: %s\n%s", name, process.stderr.String(), process.logs())
		}
	})
	return process
}

func (c *consumerHTTPCommand) logs() string {
	data, _ := os.ReadFile(filepath.Join(c.logDir, "codex.log"))
	return string(data)
}

func consumerHTTPAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func waitForConsumerHTTPServer(t *testing.T, ctx context.Context, client *http.Client, endpoint string, server *consumerHTTPCommand) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
			return
		}
		select {
		case <-server.done:
			t.Fatalf("server exited before startup: %v", server.err)
		case <-ctx.Done():
			t.Fatalf("server did not start: %v", ctx.Err())
		case <-ticker.C:
		}
	}
}

func consumerHTTPJSON(t *testing.T, ctx context.Context, client *http.Client, method, endpoint, payload string, status int, target any) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if payload != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != status {
		t.Fatalf("%s %s: got %s, want status %d", method, endpoint, resp.Status, status)
	}
	if err := json.NewDecoder(resp.Body).Decode(target); err != nil {
		t.Fatal(err)
	}
}

func waitForConsumerTask(t *testing.T, ctx context.Context, client *http.Client, endpoint string, consumer *consumerHTTPCommand) string {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-ctx.Done():
		case <-consumer.done:
			cancel()
		}
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read task events: %s", resp.Status)
	}
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		if data, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
			var event struct {
				Type  string `json:"type"`
				RunID string `json:"run_id"`
			}
			if err := json.Unmarshal([]byte(data), &event); err != nil {
				t.Fatal(err)
			}
			if event.Type == "task_completed" && event.RunID != "" {
				return event.RunID
			}
		}
	}
	t.Fatalf("task completion missing from event stream: %v", scanner.Err())
	return ""
}
