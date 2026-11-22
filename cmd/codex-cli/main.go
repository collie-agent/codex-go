// Command codex-cli runs agents through the processor orchestrator.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/collie-agent/codex-go/internal/agent"
	"github.com/collie-agent/codex-go/internal/application"
	"github.com/collie-agent/codex-go/internal/config"
	"github.com/collie-agent/codex-go/internal/logging"
)

func main() {
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Agent runs require an explicit migration (codex-migrate or go run ./cmd/migrate). New runs use persistence.driver from YAML, defaulting to MySQL via CODEX_MYSQL_URL.")
		flag.PrintDefaults()
	}
	workspace := flag.String("workspace", "", "workspace directory (required for new runs; optional when resuming)")
	timeout := flag.Duration("timeout", 5*time.Minute, "tool command timeout")
	logDir := flag.String("log-dir", "", "output log directory (overrides YAML log_dir; default ./logs)")
	configPath := flag.String("config", "", "YAML agent configuration (required)")
	convID := flag.String("conv-id", "", "existing conversation ID (creates a conversation when omitted)")
	task := flag.String("task", "", "agent task (required)")
	runID := flag.String("run-id", "", "resume an existing agent run")
	mcpCommand := flag.String("mcp-command", "codex-mcp", "path to MCP server executable")
	mode := flag.String("mode", "", "execution mode: react, plan-execute or multi-agent (inferred for multi-agent YAML)")
	discoverHostCommands := flag.Bool("discover-host-commands", false, "discover whitelisted exec runtimes from host PATH at startup")
	execNetwork := flag.String("exec-network", "", "exec network: none or host (overrides YAML; default none)")
	var execGoProxy string
	var execCaches []config.ExecCache
	config.RegisterExecDependencyFlags(flag.CommandLine, &execGoProxy, &execCaches)
	var execEnv []string
	flag.Func("exec-env", "host environment variable name exposed to exec (repeatable; replaces YAML list)", func(name string) error { execEnv = append(execEnv, name); return nil })
	var execCommands []string
	flag.Func("exec-command", "allowed exec entrypoint (repeatable; defaults to built-in whitelist)", func(name string) error { execCommands = append(execCommands, name); return nil })
	var runtimeDirs []string
	flag.Func("runtime-dir", "host-authorized read-only exec runtime directory (repeatable)", func(dir string) error {
		runtimeDirs = append(runtimeDirs, dir)
		return nil
	})
	var discoverHostCommandsSet bool
	logging.ParseFlags()
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "discover-host-commands" {
			discoverHostCommandsSet = true
		}
	})
	if err := logging.Setup(*logDir, *configPath); err != nil {
		log.Printf("[ERROR] %v", err)
		os.Exit(1)
	}
	if *configPath == "" || (*runID == "" && *workspace == "") || *timeout <= 0 || (*runID == "" && strings.TrimSpace(*task) == "") || (*runID != "" && strings.TrimSpace(*task) != "") {
		log.Print("[ERROR] --config and either --task with --workspace or --run-id are required (--task and --run-id are mutually exclusive); --timeout must be positive")
		os.Exit(2)
	}
	if *mode != "" && *mode != "react" && *mode != "plan-execute" && *mode != "multi-agent" {
		log.Printf("[ERROR] unsupported mode %q: expected react, plan-execute or multi-agent", *mode)
		os.Exit(2)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	interrupt := application.NewInterrupt()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	defer signal.Stop(signals)
	go func() {
		select {
		case <-signals:
			interrupt.Interrupt()
		case <-ctx.Done():
		}
	}()
	// 启动时扫描一次；新建和恢复运行共用索引，不在每轮模型请求时读取磁盘。
	skills, err := agent.LoadSkills()
	if err != nil {
		log.Printf("[ERROR] %v", err)
		os.Exit(1)
	}
	var results []agent.ReactResult
	if *runID != "" {
		results, err = application.Resume(ctx, application.Options{ConfigPath: *configPath, RunID: *runID, Workspace: *workspace, Mode: *mode, MCPCommand: *mcpCommand, Timeout: *timeout, RuntimeDirs: runtimeDirs, DiscoverHostCommands: *discoverHostCommands, DiscoverHostCommandsSet: discoverHostCommandsSet, ExecCommands: execCommands, ExecGoProxy: execGoProxy, ExecCaches: execCaches, ExecNetwork: *execNetwork, ExecEnv: execEnv, Skills: skills, LogDir: *logDir, Interrupt: interrupt})
	} else {
		results, err = application.Run(ctx, application.Options{ConfigPath: *configPath, Task: *task, Workspace: *workspace, ConvID: *convID, Mode: *mode, MCPCommand: *mcpCommand, Timeout: *timeout, RuntimeDirs: runtimeDirs, DiscoverHostCommands: *discoverHostCommands, DiscoverHostCommandsSet: discoverHostCommandsSet, ExecCommands: execCommands, ExecGoProxy: execGoProxy, ExecCaches: execCaches, ExecNetwork: *execNetwork, ExecEnv: execEnv, Skills: skills, LogDir: *logDir, Interrupt: interrupt})
	}
	if err != nil {
		if errors.Is(err, application.ErrInterrupted) {
			var saveErr *application.InterruptPersistenceError
			if errors.As(err, &saveErr) {
				log.Print("[ERROR] interrupted state could not be saved")
			} else {
				log.Print("[INFO] interrupted state saved")
			}
		}
		log.Printf("[ERROR] %v", err)
		os.Exit(1)
	}
	for _, result := range results {
		log.Printf("[INFO] final answer: %s", result.Answer)
	}
}
