package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"sort"
	"strings"

	"github.com/collie-agent/codex-go/internal/config"
	fileContext "github.com/collie-agent/codex-go/internal/context"
	"github.com/collie-agent/codex-go/internal/provider"
	mcpSdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/openai/openai-go/v3"
)

// call responses api + tool calling handling
type Worker[T LLMSchema] struct {
	ctx           context.Context
	agentConfig   *config.AgentConfig
	mcpClientSess *mcpSdk.ClientSession
	corrections   []string
	output        provider.Outputer
	inputTokens   int64
	localTools    []*mcpSdk.Tool
}

// toolCallError 表示模型生成的调用不合法，可反馈纠正；请求和传输错误不属于此类。
type toolCallError struct{ err error }

func (e *toolCallError) Error() string { return e.err.Error() }
func (e *toolCallError) Unwrap() error { return e.err }

func NewWorker[T LLMSchema](ctx context.Context, agentConfig *config.AgentConfig, mcpClientSess *mcpSdk.ClientSession) *Worker[T] {
	return &Worker[T]{
		ctx:           ctx,
		agentConfig:   agentConfig,
		mcpClientSess: mcpClientSess,
	}
}

func (w *Worker[T]) Run(modelContext fileContext.Contexter) (result T, text string, calls []*mcpSdk.CallToolParams, runErr error) {
	request := modelContext.ModelRequest()
	// 上下文禁用工具时，即使 worker 带有 MCP 会话和权限，也不向模型暴露工具。
	var allowTools map[config.McpToolName]struct{}
	var session *mcpSdk.ClientSession
	if request.AllowTools {
		allowTools = w.agentConfig.AllowTools
		session = w.mcpClientSess
	}
	advertisedTools := allowTools
	if request.AdvertiseTool != nil {
		advertisedTools = maps.Clone(allowTools)
		maps.DeleteFunc(advertisedTools, func(name config.McpToolName, _ struct{}) bool {
			return !request.AdvertiseTool(name)
		})
	}
	client, err := provider.NewResponsesApiClient[T](w.agentConfig.LLMConfig, advertisedTools)
	if err != nil {
		return result, "", nil, err
	}
	if request.AllowTools {
		client.SetAdditionalTools(w.localTools)
	}
	client.SetContextLogLabel(request.LogLabel)
	client.SetLogLevel(w.agentConfig.LogLevel)
	output := w.output
	if output == nil {
		var cleanup func()
		output, cleanup = agentOutput(w.ctx, w.agentConfig)
		defer cleanup()
	}
	output = provider.AttributeOutput(w.ctx, output, request.RunID, w.agentConfig.Name)
	if output != nil {
		client.SetOutputer(output)
	}
	// 输出协议和示例属于系统指令，状态正文始终位于工具结果之后。
	client.SetSystemPrompt(appendContextFewShot(request.SystemPrompt, modelContext, w.agentConfig.LLMConfig.OutputSchema))
	client.SetConversationHistory(request.ConversationHistoryText())
	client.SetHistorySuffix(request.HistorySuffix)
	client.SetCorrectionMessages(w.corrections)
	client.SetFinalUserMessage(request.FinalUserMessage)
	input := request.Input
	// 调用方提供的末尾上下文紧随正文。
	if request.TrailingContext != "" {
		input += "\n\n" + request.TrailingContext
	}
	var messages []provider.ToolMessage
	var discoveryMessages []provider.ToolMessage
	// 不限轮数时，按调用顺序重放工具历史。有限窗口内的目录检索仍紧邻最新状态。
	prioritizeDiscovery := w.agentConfig.DiscoveryResultRetentionTurns() >= 0
	for _, tr := range request.ToolResults {
		content := tr.Result
		if tr.Error != "" {
			// 传输错误也必须回填给对应调用，不能被空结果掩盖。
			content += "\n\nError: " + tr.Error
		}
		message := provider.ToolMessage{
			ChatCompletionToolMessageParam: *openai.ToolMessage(content, tr.ToolCallId).OfTool,
			Name:                           tr.ToolName, Arguments: tr.Arguments,
		}
		if prioritizeDiscovery {
			switch config.McpToolName(tr.ToolName) {
			case config.GlobMCPToolName, config.ListDirMCPToolName:
				discoveryMessages = append(discoveryMessages, message)
				continue
			}
		}
		messages = append(messages, message)
	}
	messages = append(messages, discoveryMessages...)
	result, toolCalls, assistantOutput, err := client.RunWithToolMessages(w.ctx, request.RunID, input, session, messages)
	w.inputTokens = client.InputTokens()
	if err != nil {
		return result, "", nil, err
	}
	// 模型调用已被发布，但校验可能整批拒绝；每个被拒绝调用都需要终态。
	defer func() {
		if runErr == nil || output == nil {
			return
		}
		for _, call := range toolCalls {
			data, _ := json.Marshal(provider.ToolResultOutput{Name: call.Name, CallID: call.CallID, Error: "tool batch was not executed: " + runErr.Error()})
			if err := output.Emit(w.ctx, provider.OutputEvent{TaskID: request.RunID, Label: request.LogLabel, Kind: provider.OutputToolError, Data: data}); err != nil {
				log.Printf("[ERROR] task %s: emit rejected tool error: %v", request.RunID, err)
			}
		}
	}()
	if !request.AllowTools && len(toolCalls) > 0 {
		var zero T
		return zero, "", nil, fmt.Errorf("task %s: %s returned unexpected tool calls", request.RunID, request.LogLabel)
	}
	// This is the assistant's visible response text for the ReAct turn, not hidden reasoning.
	// 探索阶段决策始终记录，便于在 error 日志级别下追踪阶段切换依据。
	if request.LogLabel == "exploration budget" {
		log.Printf("[INFO] [exploration budget] task %s: assistant output=%s", request.RunID, assistantOutput)
	} else if w.agentConfig.LogLevel.InfoEnabled() {
		log.Printf("[INFO] task %s: assistant output=%s", request.RunID, assistantOutput)
	}
	var toolParams []*mcpSdk.CallToolParams
	if len(toolCalls) > 0 {
		for _, call := range toolCalls {
			if _, ok := allowTools[config.McpToolName(call.Name)]; !ok {
				names := make([]string, 0, len(allowTools))
				for name := range allowTools {
					names = append(names, string(name))
				}
				sort.Strings(names)
				return result, "", nil, &toolCallError{err: fmt.Errorf("task %s: tool %s is not allowed (call_id=%q); allowed tools: [%s]; raw arguments: %s", request.RunID, call.Name, call.CallID, strings.Join(names, ", "), call.Arguments)}
			}

			var args map[string]any
			if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
				return result, "", nil, &toolCallError{err: fmt.Errorf("task %s: decode tool %s arguments (call_id=%q): %w; raw arguments: %s; supply a JSON object matching the tool schema",
					request.RunID, call.Name, call.CallID, err, call.Arguments)}
			}

			if args == nil {
				return result, "", nil, &toolCallError{err: fmt.Errorf("task %s: tool %s arguments (call_id=%q) must be a JSON object, not null; raw arguments: %s", request.RunID, call.Name, call.CallID, call.Arguments)}
			}
			toolParams = append(toolParams, &mcpSdk.CallToolParams{
				Meta:      mcpSdk.Meta{toolCallIDMetaKey: call.CallID, "raw_arguments": call.Arguments},
				Name:      call.Name,
				Arguments: args,
			})
		}
	}
	// 状态更新与模式切换是控制流操作，不能与其他工具在同一批执行。
	for _, call := range toolParams {
		if (call.Name == string(config.SwitchToPlanExecuteMCPToolName) || call.Name == string(config.UpdateCompletionCriteriaMCPToolName)) && len(toolParams) != 1 {
			return result, "", nil, &toolCallError{err: fmt.Errorf("%s must be called alone", call.Name)}
		}
	}
	return result, assistantOutput, toolParams, nil
}

// appendContextFewShot 只通过接口选择格式约束，具体业务示例由各 Context 持有。
func appendContextFewShot(input string, modelContext fileContext.Contexter, schema config.LLMOutputSchema) string {
	switch schema {
	case config.JsonLLMOutputSchema:
		return input + "\n\n" + modelContext.JsonFewShot()
	case config.LineProtocolLLMOutputSchema:
		return input + "\n\n" + modelContext.LineProtocolFewShot()
	default:
		return input
	}
}
