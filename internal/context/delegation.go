package context

type ReactStatus string

const (
	CompletedReactStatus ReactStatus = "completed"
	FailedReactStatus    ReactStatus = "failed"
)

type ExplorationTaskType string

const (
	TaskAnalysis     ExplorationTaskType = "analysis"
	TaskModification ExplorationTaskType = "modification"
)

type ExplorationChoice string

const (
	ChoiceImplement ExplorationChoice = "implement"
	ChoiceExtend    ExplorationChoice = "extend"
	ChoiceUnable    ExplorationChoice = "unable"
)

// ExplorationDecision 是独立阶段协议，不使用 completed 表示阶段切换。
type ExplorationDecision struct {
	TaskType      ExplorationTaskType `json:"task_type" lineprotocol:"TASK_TYPE"`
	Basis         string              `json:"basis" lineprotocol:"BASIS"`
	Choice        ExplorationChoice   `json:"choice" lineprotocol:"CHOICE"`
	TargetFiles   []string            `json:"target_files,omitempty" lineprotocol:"TARGET_FILES"`
	Target        string              `json:"target" lineprotocol:"TARGET"`
	Evidence      string              `json:"evidence" lineprotocol:"EVIDENCE"`
	NextOperation string              `json:"next_operation" lineprotocol:"NEXT_OPERATION"`
	// NextOperationType 声明 implement 的首个操作用途，旧决策可省略。
	NextOperationType string `json:"next_operation_type,omitempty" lineprotocol:"NEXT_OPERATION_TYPE"`
	// SkipNextOperation 为 1 时表示无需执行下一步操作，避免使用字符串匹配检测否定语义。
	SkipNextOperation  int      `json:"skip_next_operation,omitempty" lineprotocol:"SKIP_NEXT_OPERATION"`
	Gap                string   `json:"gap" lineprotocol:"GAP"`
	BlockingReason     string   `json:"blocking_reason" lineprotocol:"BLOCKING_REASON"`
	Investigation      string   `json:"investigation" lineprotocol:"INVESTIGATION"`
	InvestigationPaths []string `json:"investigation_paths,omitempty" lineprotocol:"INVESTIGATION_PATHS"`
	ExitCondition      string   `json:"exit_condition" lineprotocol:"EXIT_CONDITION"`
	Reason             string   `json:"reason" lineprotocol:"REASON"`
	ExecutionState     string   `json:"execution_state" lineprotocol:"EXECUTION_STATE"`
}

type ReactResult struct {
	Exploration *ExplorationDecision `json:"exploration,omitempty" lineprotocol:"EXPLORATION" jsonschema:"仅在独立分类或阶段决策时填写对象，正常回答时填 null。"`
	Status      ReactStatus          `json:"status" lineprotocol:"STATUS"`
	Answer      string               `json:"answer" lineprotocol:"ANSWER"`
	// 计划步骤完成时必填；普通 ReAct 模式使用空列表。
	Observation        []string `json:"Observation" lineprotocol:"OBSERVATION"`
	CompletionEvidence []string `json:"CompletionEvidence" lineprotocol:"COMPLETION_EVIDENCE"`
}

type AgentID string

type AgentHandoff struct {
	Agent              AgentID  `json:"agent" lineprotocol:"AGENT"`
	Task               string   `json:"task" lineprotocol:"TASK"`
	CompletionCriteria []string `json:"completion_criteria" lineprotocol:"COMPLETION_CRITERIA"`
	Context            string   `json:"context" lineprotocol:"CONTEXT"`
}

type MultiAgentResult struct {
	// 仅入口缺少验收标准的首轮响应填写；后续响应不能改写已保存标准。
	EntryCompletionCriteria []string       `json:"entry_completion_criteria,omitempty" lineprotocol:"ENTRY_COMPLETION_CRITERIA"`
	Result                  ReactResult    `json:"result" lineprotocol:"RESULT"`
	Next                    []AgentHandoff `json:"next" lineprotocol:"NEXT"`
}

// DelegatedTask 是一次委派的独立执行上下文；同名 worker 的多次任务也不共享历史。
type DelegatedTask struct {
	TaskID             string            `json:"task_id"`
	Worker             AgentID           `json:"worker"`
	Goal               string            `json:"goal"`
	CompletionCriteria []string          `json:"completion_criteria"`
	Context            string            `json:"context"`
	Result             *MultiAgentResult `json:"result"`
	Failure            string            `json:"failure"`
}

// DelegationGraph is the shared persisted scheduler contract. Result and Task
// stay typed for the scheduler/history reader; storage can treat both as JSON.
type DelegationGraph[Result, Task any] struct {
	NextID int
	Nodes  map[string]*DelegationNode[Result, Task]
}

type DelegationNode[Result, Task any] struct {
	// 入口名称无法从子委派反推，随检查点保存以供历史视图展示。
	AgentName string `json:"agent_name,omitempty"`
	Turns     []*DelegationTurn[Task]
	Done      *Result
}

type DelegationTurn[Task any] struct {
	Local    *DurableState
	Children []Task
}

// Executions returns the run-owned instances that must commit with this graph.
func (g *DelegationGraph[Result, Task]) Executions() []*DurableState {
	var executions []*DurableState
	for _, node := range g.Nodes {
		for _, turn := range node.Turns {
			if turn.Local != nil {
				executions = append(executions, turn.Local)
			}
		}
	}
	return executions
}
