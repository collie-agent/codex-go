package config

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

type ExplorationBudget struct {
	ExtensionTurns          int `json:"extension_turns"`
	MaxExtensions           int `json:"max_extensions"`
	ModificationWindowTurns int `json:"modification_window_turns"`
	InitialTurns            int `json:"initial_turns"`
	DecisionRetries         int `json:"decision_retries"`
}

// DefaultExplorationBudget returns the policy for a new execution instance.
func DefaultExplorationBudget() ExplorationBudget {
	return ExplorationBudget{InitialTurns: 12, DecisionRetries: 1, ExtensionTurns: 4, MaxExtensions: 2, ModificationWindowTurns: 3}
}

type yamlExplorationBudget struct {
	ExtensionTurns          *int `yaml:"extension_turns"`
	MaxExtensions           *int `yaml:"max_extensions"`
	ModificationWindowTurns *int `yaml:"modification_window_turns"`
	InitialTurns            *int `yaml:"initial_turns"`
	DecisionRetries         *int `yaml:"decision_retries"`
}

type AgentConfig struct {
	discoveryResultRetentionTurns *int
	ExplorationBudget             ExplorationBudget
	Name                          string
	LogLevel                      LogLevel
	LogDir                        string
	Global                        *GlobalConfig
	LLMConfig                     *LLMConfig
	AllowTools                    map[McpToolName]struct{}
	SysPrompt                     string
	MultiAgent                    *MultiAgentConfig
	NextAgents                    []string

	// configs stores independent resolved values so one processor cannot mutate another's settings.
	configs           map[string]*AgentConfig
	agentInstructions []AgentInstruction
}

// DiscoveryResultRetentionTurns 将缺省值与显式配置的零轮区分开。
func (c *AgentConfig) DiscoveryResultRetentionTurns() int {
	if c.discoveryResultRetentionTurns == nil {
		return 3
	}
	return *c.discoveryResultRetentionTurns
}

type AgentInstruction struct {
	Name        string `json:"name"`
	Instruction string `json:"instruction"`
}

// AgentInstructions 仅公开显式配置的 agent 职责，不包含模型凭据或内部补齐的代理。
func (c *AgentConfig) AgentInstructions() []AgentInstruction {
	return slices.Clone(c.agentInstructions)
}

// ForAgent returns an independent copy of the resolved configuration for an agent type.
func (c *AgentConfig) ForAgent(name string) *AgentConfig {
	if c == nil {
		return nil
	}
	// Direct configs used by callers remain usable; loaded multi-agent configs
	// select an isolated resolved value below.
	if c.configs == nil {
		return cloneAgentConfig(c)
	}
	resolved := c.configs[name]
	if resolved == nil {
		resolved = c.configs["base"]
	}
	clone := cloneAgentConfig(resolved)
	// 保留只读配置集合，供 ReAct 副本解析内部观察器配置；每次返回的
	// 模型和工具设置仍独立复制，调用方修改不会影响集合中的原始配置。
	clone.configs = c.configs
	clone.Global = c.Global
	clone.agentInstructions = slices.Clone(c.agentInstructions)
	return clone
}

func cloneAgentConfig(c *AgentConfig) *AgentConfig {
	if c == nil {
		return nil
	}
	clone := &AgentConfig{NextAgents: append([]string(nil), c.NextAgents...), MultiAgent: c.MultiAgent, Name: c.Name, LogDir: c.LogDir, LogLevel: c.LogLevel, SysPrompt: c.SysPrompt, LLMConfig: nil, AllowTools: make(map[McpToolName]struct{}, len(c.AllowTools))}
	// 全局设置由整个运行共享，不参与 agent 独立配置的复制与覆盖。
	clone.discoveryResultRetentionTurns = c.discoveryResultRetentionTurns
	clone.ExplorationBudget = c.ExplorationBudget
	clone.Global = c.Global
	clone.agentInstructions = slices.Clone(c.agentInstructions)
	if c.MultiAgent != nil {
		graph := *c.MultiAgent
		clone.MultiAgent = &graph
	}
	if c.LLMConfig != nil {
		llm := *c.LLMConfig
		clone.LLMConfig = &llm
	}
	for tool := range c.AllowTools {
		clone.AllowTools[tool] = struct{}{}
	}
	return clone
}

// LoadAgentConfig strictly validates the complete multi-agent YAML before resolving any processor settings.
func LoadAgentConfig(path string) (*AgentConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var node yaml.Node
	if err := decoder.Decode(&node); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return nil, fmt.Errorf("parse config %q: %w", path, err)
		}
		return nil, fmt.Errorf("config %q must contain exactly one YAML document", path)
	}
	if err := rejectNull(&node); err != nil {
		return nil, err
	}
	var raw yamlAgentConfig
	strict := yaml.NewDecoder(bytes.NewReader(data))
	strict.KnownFields(true)
	if err := strict.Decode(&raw); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	persistence, err := raw.Persistence.resolve(path)
	if err != nil {
		return nil, err
	}
	if err := ValidateExecCaches(raw.ExecCaches, raw.ExecEnv); err != nil {
		return nil, err
	}
	if err := ValidateExecPolicy(raw.ExecNetwork, raw.ExecEnv); err != nil {
		return nil, err
	}
	if strings.TrimSpace(raw.Name) == "" {
		return nil, fmt.Errorf("config name is required")
	}
	if raw.LogLevel == "" {
		raw.LogLevel = InfoLogLevel
	}
	if raw.LogLevel != DebugLogLevel && raw.LogLevel != InfoLogLevel && raw.LogLevel != ErrorLogLevel {
		return nil, fmt.Errorf("unknown log_level %q: must be debug, info or error", raw.LogLevel)
	}
	if raw.Name != "react" && raw.Name != "plan-execute" && raw.Name != "multi-agent" {
		return nil, fmt.Errorf("unknown agent type %q", raw.Name)
	}
	if raw.Base == nil {
		return nil, fmt.Errorf("base is required")
	}
	base, err := resolveConfig("base", *raw.Base, nil)
	if err != nil {
		return nil, err
	}
	resolved := map[string]*AgentConfig{"base": base}
	for name, partial := range raw.Agents {
		if raw.Name != "multi-agent" && name != "react" && name != "observe" && name != "plan" && name != "compact" {
			return nil, fmt.Errorf("unknown agent type %q", name)
		}
		if partial == nil {
			return nil, fmt.Errorf("agents.%s must be a mapping", name)
		}
		cfg, err := resolveConfig(name, *partial, base)
		if err != nil {
			return nil, err
		}
		if raw.Name != "multi-agent" && name != "react" && partial.AllowTools != nil && len(*partial.AllowTools) != 0 {
			return nil, fmt.Errorf("agents.%s cannot enable tools", name)
		}
		resolved[name] = cfg
	}
	for _, name := range []string{"react", "observe", "plan", "compact"} {
		if _, ok := resolved[name]; !ok {
			resolved[name] = cloneAgentConfig(base)
			resolved[name].Name = name
		}
		// multi-agent 的显式节点名称不代表处理器类型；只有内部代理禁用工具。
		_, graphNode := raw.Agents[name]
		if name != "react" && !(raw.Name == "multi-agent" && graphNode) {
			resolved[name].AllowTools = map[McpToolName]struct{}{}
		}
	}
	redisConfig, err := resolveRedis(raw.Redis)
	if err != nil {
		return nil, err
	}
	// 日志级别沿用现有解析方式；Redis 仅保存到全局配置。
	for _, cfg := range resolved {
		cfg.LogLevel = raw.LogLevel
		cfg.LogDir = raw.LogDir
		if cfg.LogDir == "" {
			cfg.LogDir = "logs"
		}
	}
	if raw.Name == "multi-agent" {
		if err := validateMultiAgent(raw.MultiAgent, raw.Agents); err != nil {
			return nil, err
		}
	} else if raw.MultiAgent != nil {
		return nil, fmt.Errorf("multi-agent settings require name: multi-agent")
	}
	entry := raw.Name
	if entry == "multi-agent" {
		entry = raw.MultiAgent.Entry
	}
	if entry == "plan-execute" {
		entry = "plan"
	}
	out := cloneAgentConfig(resolved[entry])
	out.Name = raw.Name
	out.Global = &GlobalConfig{ExecGoProxy: raw.ExecGoProxy, ExecCaches: raw.ExecCaches, ExecNetwork: raw.ExecNetwork, ExecEnv: raw.ExecEnv, Redis: redisConfig, DiscoverHostCommands: raw.DiscoverHostCommands, ExecCommands: raw.ExecCommands, RuntimeDirs: raw.RuntimeDirs, Observe: raw.Observe, Persistence: persistence}
	out.configs = resolved
	out.MultiAgent = raw.MultiAgent
	for name := range raw.Agents {
		out.agentInstructions = append(out.agentInstructions, AgentInstruction{Name: name, Instruction: resolved[name].SysPrompt})
	}
	// 固定顺序避免 map 遍历顺序导致上下文和提示词缓存不稳定。
	slices.SortFunc(out.agentInstructions, func(a, b AgentInstruction) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func resolveConfig(name string, raw yamlAgentSettings, base *AgentConfig) (*AgentConfig, error) {
	var llm *LLMConfig
	var err error
	// LLM 是整块替换；工具与提示词分别按字段是否省略来回退。
	if raw.LLM != nil {
		llm, err = resolveLLM(*raw.LLM)
		if err != nil {
			return nil, err
		}
	} else if base != nil {
		llm = base.LLMConfig
	} else {
		return nil, fmt.Errorf("base.llm is required")
	}
	tools := map[McpToolName]struct{}{}
	if base != nil {
		for tool := range base.AllowTools {
			tools[tool] = struct{}{}
		}
	}
	if raw.AllowTools != nil {
		tools = make(map[McpToolName]struct{}, len(*raw.AllowTools))
		for _, name := range *raw.AllowTools {
			tool := McpToolName(name)
			if !knownMCPTools[tool] {
				return nil, fmt.Errorf("unknown tool %q", name)
			}
			tools[tool] = struct{}{}
		}
	}
	if raw.Instruction != nil && raw.SysPrompt != nil {
		return nil, fmt.Errorf("agents.%s: instruction and sys_prompt are mutually exclusive", name)
	}
	if raw.Instruction != nil {
		raw.SysPrompt = raw.Instruction
	}
	prompt := ""
	if base != nil {
		prompt = base.SysPrompt
	}
	if raw.SysPrompt != nil {
		prompt = *raw.SysPrompt
	}
	retention := raw.DiscoveryResultRetentionTurns
	if retention == nil && base != nil {
		retention = base.discoveryResultRetentionTurns
	}
	if retention != nil && *retention < -1 {
		return nil, fmt.Errorf("%s.discovery_result_retention_turns must be -1 or non-negative", name)
	}
	policy := DefaultExplorationBudget()
	if base != nil {
		policy = base.ExplorationBudget
	}
	if raw.ExplorationBudget != nil {
		if raw.ExplorationBudget.ExtensionTurns != nil {
			policy.ExtensionTurns = *raw.ExplorationBudget.ExtensionTurns
		}
		if raw.ExplorationBudget.MaxExtensions != nil {
			policy.MaxExtensions = *raw.ExplorationBudget.MaxExtensions
		}
		if raw.ExplorationBudget.ModificationWindowTurns != nil {
			policy.ModificationWindowTurns = *raw.ExplorationBudget.ModificationWindowTurns
		}
		if raw.ExplorationBudget.InitialTurns != nil {
			policy.InitialTurns = *raw.ExplorationBudget.InitialTurns
		}
		if raw.ExplorationBudget.DecisionRetries != nil {
			policy.DecisionRetries = *raw.ExplorationBudget.DecisionRetries
		}
	}
	if policy.InitialTurns <= 0 || policy.DecisionRetries < 0 || policy.ExtensionTurns <= 0 || policy.MaxExtensions < 0 || policy.ModificationWindowTurns <= 0 {
		return nil, fmt.Errorf("agents.%s: exploration_budget initial_turns, extension_turns and modification_window_turns must be positive; decision_retries and max_extensions must be non-negative", name)
	}
	return &AgentConfig{discoveryResultRetentionTurns: retention, ExplorationBudget: policy, NextAgents: append([]string(nil), raw.NextAgents...), Name: name, LLMConfig: llm, AllowTools: tools, SysPrompt: prompt}, nil
}

func resolveLLM(raw yamlLLMConfig) (*LLMConfig, error) {
	if raw.MaxOutputTokens < 0 {
		return nil, fmt.Errorf("llm.max_output_tokens must be non-negative")
	}
	if raw.Model == "" {
		return nil, fmt.Errorf("llm.model is required")
	}
	if raw.ApiKey != "" && raw.ApiKeyEnv != "" {
		return nil, fmt.Errorf("llm.api_key and llm.api_key_env are mutually exclusive")
	}
	key := raw.ApiKey
	if raw.ApiKeyEnv != "" {
		key = os.Getenv(raw.ApiKeyEnv)
	} else if key == "" {
		key = os.Getenv("OPENAI_API_KEY")
	}
	if key == "" {
		return nil, fmt.Errorf("LLM API key is empty")
	}
	output := raw.OutputSchema
	if output == "" {
		output = string(JsonLLMOutputSchema)
	}
	if output != string(JsonLLMOutputSchema) && output != string(LineProtocolLLMOutputSchema) {
		return nil, fmt.Errorf("unknown llm.output_schema %q", output)
	}
	baseURL := raw.BaseURL
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	return &LLMConfig{ReasoningEffort: raw.ReasoningEffort, MaxOutputTokens: raw.MaxOutputTokens, Stream: raw.Stream, BaseUrl: baseURL, ApiKey: key, Model: raw.Model, OutputSchema: LLMOutputSchema(output)}, nil
}

func rejectNull(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		return fmt.Errorf("explicit null is not allowed")
	}
	for _, child := range node.Content {
		if err := rejectNull(child); err != nil {
			return err
		}
	}
	return nil
}

type yamlAgentConfig struct {
	Persistence          PersistenceConfig             `yaml:"persistence"`
	Observe              bool                          `yaml:"observe"`
	ExecGoProxy          string                        `yaml:"exec_go_proxy"`
	ExecCaches           []ExecCache                   `yaml:"exec_caches"`
	ExecNetwork          string                        `yaml:"exec_network"`
	ExecEnv              []string                      `yaml:"exec_env"`
	DiscoverHostCommands bool                          `yaml:"discover_host_commands"`
	ExecCommands         []string                      `yaml:"exec_commands"`
	RuntimeDirs          []string                      `yaml:"runtime_dirs"`
	LogDir               string                        `yaml:"log_dir"`
	Redis                *yamlRedisConfig              `yaml:"redis"`
	Name                 string                        `yaml:"name"`
	MultiAgent           *MultiAgentConfig             `yaml:"multi-agent"`
	LogLevel             LogLevel                      `yaml:"log_level"`
	Base                 *yamlAgentSettings            `yaml:"base"`
	Agents               map[string]*yamlAgentSettings `yaml:"agents"`
}
type yamlAgentSettings struct {
	DiscoveryResultRetentionTurns *int                   `yaml:"discovery_result_retention_turns"`
	ExplorationBudget             *yamlExplorationBudget `yaml:"exploration_budget"`
	Instruction                   *string                `yaml:"instruction"`
	NextAgents                    []string               `yaml:"next_agents"`
	LLM                           *yamlLLMConfig         `yaml:"llm"`
	AllowTools                    *[]string              `yaml:"allow_tools"`
	SysPrompt                     *string                `yaml:"sys_prompt"`
}
type yamlLLMConfig struct {
	ReasoningEffort string `yaml:"reasoning_effort"`
	MaxOutputTokens int64  `yaml:"max_output_tokens"`
	Stream          bool   `yaml:"stream"`
	BaseURL         string `yaml:"base_url"`
	ApiKey          string `yaml:"api_key"`
	ApiKeyEnv       string `yaml:"api_key_env"`
	Model           string `yaml:"model"`
	OutputSchema    string `yaml:"output_schema"`
}

var knownMCPTools = map[McpToolName]bool{
	LoadSkillMCPToolName:           true,
	SwitchToPlanExecuteMCPToolName: true,
	ReadFileMCPToolName:            true, ListDirMCPToolName: true, GlobMCPToolName: true,
	GrepMCPToolName: true, ApplyPatchMCPToolName: true, ExecMCPToolName: true,
	ExecStartMCPToolName: true, ExecPollMCPToolName: true, ExecStopMCPToolName: true,
}

// MultiAgentConfig 描述允许的执行图，模型只能在图内委派任务。
type MultiAgentConfig struct {
	Entry       string `yaml:"entry"`
	MaxRounds   int    `yaml:"max_rounds"`
	MaxParallel int    `yaml:"max_parallel"`
}

func validateMultiAgent(graph *MultiAgentConfig, agents map[string]*yamlAgentSettings) error {
	if graph == nil {
		return fmt.Errorf("multi-agent settings are required")
	}
	if graph.MaxRounds <= 0 || graph.MaxParallel <= 0 {
		return fmt.Errorf("multi-agent max_rounds and max_parallel must be positive")
	}
	if _, ok := agents[graph.Entry]; !ok {
		return fmt.Errorf("multi-agent entry %q is not configured", graph.Entry)
	}
	for name, settings := range agents {
		if name == "base" {
			return fmt.Errorf("agent name base is reserved")
		}
		for _, next := range settings.NextAgents {
			if _, ok := agents[next]; !ok {
				return fmt.Errorf("agent %q references unknown next agent %q", name, next)
			}
		}
	}
	return nil
}

// Copy 保留当前 agent 的解析设置，供执行器和观察器分别选取配置。
func (c *AgentConfig) Copy() *AgentConfig {
	clone := cloneAgentConfig(c)
	if clone != nil {
		clone.configs = c.configs
	}
	return clone
}
