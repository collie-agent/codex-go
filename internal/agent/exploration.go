package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/collie-agent/codex-go/internal/config"
	state "github.com/collie-agent/codex-go/internal/context"
)

// 保存整体预算和阶段
type explorationState struct {
	Accounting               []explorationAccounting
	SessionPurposes          map[string]string                      //后台命令会话 ID 到用途的映射。exec_poll 和 exec_stop 据此沿用启动命令的用途
	SessionBaselines         map[string]sessionModificationBaseline //后台命令会话 ID 到修改基准的映射，保存启动批次和启动前的目标文件快照。命令结束时用它和结束快照比较，以确认跨批次的变更
	Extensions               int                                    //已获准的扩容次数
	ExtensionPaths           []string                               `json:",omitempty"` //最近一次获批延期的调查路径，随执行检查点恢复。
	ExtensionDirectories     []string                               //获批时识别的目录。nil 表示旧检查点尚未记录路径类型。
	ExtensionScopeRejections int                                    `json:",omitempty"` //上次获批延期或实施交接后的累计范围拒绝次数。
	Rejection                string                                 //最近保存的拒绝原因，例如扩容额度不足、决策无效或探索额度耗尽
	ModificationLeft         int                                    //当前实施窗口剩余的轮数
	ModificationConfirmed    bool                                   //是否已确认目标文件发生实际变更。开始新一轮实施承诺时会重置
	ModificationEvidence     []modificationEvidence                 //已确认的变更记录，包含文件路径、变更前后版本、工具批次及对应的实施承诺编号
	Policy                   config.ExplorationBudget
	TaskType                 state.ExplorationTaskType   //任务分类。空字符串表示尚未分类，analysis 表示分析任务，modification 表示修改任务
	Phase                    explorationPhase            //当前阶段。exploring 表示探索，implement 表示正在履行实施承诺，unable 表示决定停止并说明无法继续的原因。
	Used                     int                         //已消耗的探索额度
	Invalid                  int                         //已计入决策纠错预算的无效尝试次数。超过 Policy.DecisionRetries 会触发停止
	Pending                  bool                        //是否必须补交有效的探索决策
	VerificationRetryUsed    bool                        //本次执行是否已获得混合批次拆分重试机会
	Handoff                  *state.ExplorationDecision  //当前保存的阶段决策。实施时包含目标、依据、下一步操作和目标文件。选择 unable 时也会保存该决策。
	VerifiedFollowup         *state.ExplorationDecision  `json:",omitempty"` // 已确认修改后暂存的下一次交接，实际写入时才开启后续修改窗口。
	Handoffs                 []state.ExplorationDecision //本次执行中所有获准的实施承诺。其位置用于将批次和变更证据关联到对应承诺
}

// decisionContext 仅在需要推进探索决策或实施时为原始请求追加提示。
func (e *explorationState) decisionContext(modelContext state.Contexter, schema config.LLMOutputSchema, durable *state.DurableState, multiAgent bool) state.Contexter {
	required := e.required()
	verification := ""
	if e.ModificationConfirmed {
		verification = e.verificationScopeContext(durable.ToolExecutions)
	}
	if !required && e.Phase != phaseImplement && e.VerifiedFollowup == nil && verification == "" && len(e.ExtensionPaths) == 0 {
		return modelContext
	}

	request := modelContext.ModelRequest()
	request.TrailingContext += verification
	if required {
		request.LogLabel = "exploration budget"
		// 已确认目标修改后可继续验证，调查仍由批次准入处理。
		// 待纠错或首次交接必须在独立的无工具轮次完成。
		request.AllowTools = e.ModificationConfirmed && !e.Pending
		outcome := verificationUnknown
		if e.ModificationConfirmed {
			outcome = e.latestVerification(durable.ToolExecutions)
		}
		if request.AllowTools {
			// 工具列表按名称收窄，exec 等动态用途仍按参数及批次校验。
			advertise := request.AdvertiseTool
			canPatch := e.VerifiedFollowup != nil
			request.AdvertiseTool = func(name config.McpToolName) bool {
				purpose := fixedExplorationPurpose(name)
				return (advertise == nil || advertise(name)) && (purpose == "" || (purpose == "modification" && canPatch))
			}
			request.TrailingContext += "\n已确认目标修改，探索额度已耗尽。确有验证缺口时，单独提交验证批次，例如 go build ./... 或 go test ./...。如果把搜索或读取源码与验证放在同一批，整批都不会执行。需要读取源码时，请先单独提交 exploration.choice=extend，写明待读范围和待确认的问题，获批后再调查。以下示例仅供单独提交阶段决策时参考。"
		} else if !e.ModificationConfirmed {
			request.TrailingContext += "\n" + explorationInstructions
		}
		request.TrailingContext += "\n\n" + explorationFewShot(schema, multiAgent)
		request.TrailingContext += fmt.Sprintf("\nExploration state: instance=%s task_type=%s phase=%s used=%d/%d decision_required=%t extensions=%d rejection=%q modification_left=%d handoff=%d", durable.ExecutionID, e.TaskType, e.Phase, e.Used, e.allowance(), required, e.Extensions, e.Rejection, e.ModificationLeft, len(e.Handoffs))
		if e.ModificationConfirmed {
			if e.Pending {
				request.TrailingContext += "\n当前为无工具纠错轮。禁止调用工具。若需读取源码来解决具体缺口，单独提交 exploration.choice=extend，写明待调查范围、阻塞原因和退出条件。"
			}
			if outcome == verificationPassed {
				request.TrailingContext += "\n最近一次目标变更后的验证已通过。逐项核对用户要求的行为是否已有验证证据。验收条件均已验证时，直接返回 completed，省略 exploration 和工具调用。若尚缺实现且需要先定位源码，单独提交 exploration.choice=extend，获批后再读取或搜索。"
			}
			request.TrailingContext += "\n有具体后续修改时，单独提交 exploration.choice=implement，列出目标文件，设置 next_operation_type=modification，并在 next_operation 中写明下一项修改。若无法完成任务，可直接返回 failed，省略 exploration 和工具调用，并说明已确认的修改及验证结果。"
		}
		if request.AllowTools && outcome == verificationFailed {
			// 放在示例和状态行之后，避免模型把读取失败用例当成验证操作。
			request.TrailingContext += "\n最近一次验证失败。若需读取失败用例或搜索源码才能定位原因，本轮只提交独立的 exploration 阶段决策：可申请延期时选择 extend，在 investigation 中写明待读文件、范围和待确认的问题，获批后再调用 read_file 或 grep。若已有证据足以确定具体补丁，选择 implement 并说明下一步修改；若缺失必要证据且无法延期，选择 unable。"
		}
	}
	if e.VerifiedFollowup != nil && !e.Pending {
		followup, _ := json.Marshal(e.VerifiedFollowup)
		request.FinalUserMessage = fmt.Sprintf("已有确认的目标变更。需要追加验证时请直接调用验证工具。下一批实际修改才会开启新的修改窗口。若发现必须先读取或搜索源码，单独提交 exploration.choice=extend，获批后再调查。若要开始新一轮修改，请执行已登记的修改操作：%s", followup)
	}
	if e.Phase == phaseImplement {
		if e.ModificationLeft > 0 && e.TaskType != state.TaskAnalysis && e.Used >= e.allowance() {
			request.AdvertiseTool = func(name config.McpToolName) bool {
				return isTargetLocationTool(name) || fixedExplorationPurpose(name) != "investigation"
			}
		}
		// 实施交接不在工具历史中；恢复也必须让模型看到既有证据和真实剩余窗口。
		handoff, _ := json.Marshal(e.Handoff)
		request.TrailingContext += fmt.Sprintf("\nImplementation state: instance=%s phase=%s used=%d/%d extensions=%d modification_left=%d handoff=%s", durable.ExecutionID, e.Phase, e.Used, e.allowance(), e.Extensions, e.ModificationLeft, handoff)
		if e.Rejection != "" {
			request.TrailingContext += "\n" + e.Rejection
		}
		// 每轮重建提示，并单独置于纠错消息之后。
		location := "准备 apply_patch 时，如需确认当前源码，用 read_file 读取 target_files 中的单个文件。行号不明时，先用 grep 在该文件定位。仅在需要核对当时的证据时，用 read_tool_result 回读本次执行的成功结果。探索额度耗尽时，独立只读批次逐项返回结果或拒绝原因。获准的定位调用合计扣一轮修改窗口，全部执行失败时退回。"
		request.FinalUserMessage = fmt.Sprintf("已进入实施阶段，剩余修改窗口为 %d 轮。请依据已有证据，优先对 target_files 执行 next_operation，尽快产生实际目标变更。%s仅在修改确有需要时执行工作区检查。若存在阻止安全修改的信息缺口，请单独申请探索延期；无法继续时返回 unable。修改后，优先运行覆盖本次行为变更的测试，再根据影响范围扩大验证。", e.ModificationLeft, location)
		if strings.HasPrefix(e.Rejection, "Operation rejected: exploration allowance exhausted") {
			request.FinalUserMessage = fmt.Sprintf("已进入实施阶段，剩余修改窗口为 %d 轮。请依据以上纠错提示推进 target_files 的 next_operation。%s工作区检查和探索延期以当前额度为准；无法继续时选择 unable。修改后，优先运行覆盖本次行为变更的测试，再根据影响范围扩大验证。", e.ModificationLeft, location)
		}
	}
	if len(e.ExtensionPaths) > 0 && e.Used < e.allowance() && !e.Pending {
		request.TrailingContext += fmt.Sprintf("\n获批的延期调查路径：%q。获批文件仅限自身，获批目录包括自身和子路径。已知文件路径时，用 read_file 读取当前源码。需要定位时，用 grep、glob 或 list_dir。根目录仅可用 list_dir 查看一层。仅在需要核对当时的证据时，用 read_tool_result 回读本次执行的成功结果。范围外的调查不会执行。", e.ExtensionPaths)
	}
	if e.scopeDecisionRequired() {
		request.FinalUserMessage = e.Rejection + "\n延期范围纠错次数已用尽。本轮禁用工具，请单独提交 exploration.choice=extend、implement 或 unable。"
	}
	return frozenCompactContext{Contexter: modelContext, request: request}
}

func (e *explorationState) verificationScopeContext(history []*state.ToolResult) string {
	var context strings.Builder
	seen := make(map[string]struct{})
	for _, attempt := range e.verificationAttempts(history) {
		if _, ok := seen[attempt.command]; ok {
			continue
		}
		if len(seen) == 8 {
			break
		}
		seen[attempt.command] = struct{}{}
		if context.Len() == 0 {
			context.WriteString("\n最近目标变更后的验证记录（每条命令仅列最近一次）：")
		}
		outcome := "结果未知"
		switch attempt.outcome {
		case verificationPassed:
			outcome = "通过"
		case verificationFailed:
			outcome = "失败"
		}
		fmt.Fprintf(&context, "\n- %.512s — %s", attempt.command, outcome)
	}
	if context.Len() > 0 {
		context.WriteString("\n按当前验收标准判断所需验证范围。若要求全量测试通过，专项测试通过后仍须报告尚未解决的全量测试失败，并返回 failed。")
	}
	return context.String()
}

const explorationInstructions = `# 探索预算与阶段决策

## 本轮强制限制

- 当前轮仅用于探索预算的分类与阶段决策，所有 MCP 工具和本地工具均已禁用。不得发起任何工具调用，包括搜索、读取文件、列目录、执行命令或修改文件。
- 上下文中的 function_call、function_call_output 及工具名称、参数和结果均为历史记录，仅供判断已有证据，不代表本轮可用工具；不得重放、续接或模仿这些调用。
- 只能依据已有证据，按当前输出协议返回包含 exploration 的独立阶段决策；不得附带工具调用，也不得用工具调用代替决策。纯分析任务应返回 task_type=analysis 及 basis，分类被接受后再回答。
- implement 的 next_operation 和 extend 的 investigation 仅描述获批后计划执行的操作，本轮不得执行。信息不足时申请 extend；无法继续且不能延期时选择 unable，不得先调用工具补充信息。

## 任务分类

- 获取上下文后对任务分类，最迟不得超过探索额度耗尽时。
- analysis 必须解释原始目标为何无需修改代码，不能舍弃用户的修改目标。若调查证明无需修改，完成前必须在 exploration.evidence 中提供具体证据。

## 阶段选择

达到阈值时，返回 exploration，choice 为 implement、extend 或 unable：

- implement 的 next_operation_type 填 modification，next_operation 描述接下来执行的具体修改。若第一步仍需读取或搜索源码，选择 extend。若只需追加验证，在验证工具可用时直接运行验证。
- implement：确立修改任务，必须提供 target_files（工作区相对路径）、target（预期修改）、evidence 和 next_operation；也兼容在 target 中提供单个文件的旧格式。
- extend：必须提供 gap、blocking_reason、investigation、investigation_paths 和 exit_condition。investigation_paths 列出接下来要传给 read_file、grep、glob 或 list_dir 的准确工作区相对路径。
- unable：必须提供 reason 和 execution_state。

## 额度与修改证据

- 实施必须在修改窗口内确认目标文件发生变化。调查仍消耗探索额度，修改窗口不提供免费探索。
- 仅当探索额度、延期次数和总决策预算允许时，运行时才批准延期。延期被拒绝后必须选择 implement 或 unable，不得重复申请已耗尽的额度。
- 运行时将使用受支持标准测试参数的 go test 识别为验证，将简单的 sed -i 替换及 apply_patch 识别为修改；实际修改后，git diff -- 加已确认目标的精确路径可识别为结果验证。
- 实施阶段可用 read_file 和 grep 定位交接目标文件的源码，计入修改窗口。其他源码读取与搜索、任意脚本或解释器以及不支持的命令选项均消耗探索额度。
- 包含调查的混合批次消耗一轮探索。进程轮询、停止及已存结果读取继承原始命令或调用的用途；未知标识仍视为调查。
- 验证命令与修改操作必须分开执行；混合批次中的修改归属不明确。
- 只有已确认的目标文件变化能够证明实施；workspace_version、测试输出、退出状态或口头声明均不能证明。

## 输出字段

以下字段均位于 exploration 对象中。

- task_type：任务类型，modification 表示需要修改代码，analysis 表示仅需分析说明。
- basis：任务分类的依据，说明用户目标为何需要或无需修改代码。
- choice：阶段决策，implement 表示开始实施，extend 表示申请继续调查，unable 表示无法继续；仅做任务分类时，JSON 填空字符串，行协议可省略。
- target_files：implement 的目标文件，使用工作区相对路径；JSON 中为字符串数组，行协议中单个文件的写法见示例。
- target：implement 预期完成的具体修改，说明要改变的行为或逻辑。
- evidence：支持实施决策或无需修改结论的具体观察证据，应来自实际查看的代码或调查结果。
- next_operation_type：implement 的首个操作类型，填 modification。investigation 和 verification 不能作为 implement 的首个操作。
- next_operation：implement 被接受后将执行的下一步具体修改操作。
- gap：extend 尚需补齐的信息缺口。
- blocking_reason：该信息缺口为何阻碍安全、正确地实施修改。
- investigation：extend 期间为补齐缺口计划执行的具体调查。
- investigation_paths：extend 的文件或目录路径列表。调用的 path 必须与其中一项一致。根目录 "." 仅允许 list_dir 查看一层。行协议中每个路径单独写一行 INVESTIGATION_PATHS。
- exit_condition：结束延期调查的可判断条件，说明何时信息足以作出下一步决策。
- reason：unable 无法继续完成任务的具体原因。
- execution_state：unable 时已确认的执行状态，包括已完成的调查、是否修改文件及是否执行验证。

`

// explorationFewShot 按实际输出协议和响应层级构造示例，避免模型混用 JSON 与行协议。
func explorationFewShot(schema config.LLMOutputSchema, multiAgent bool) string {
	if schema != config.JsonLLMOutputSchema && schema != config.LineProtocolLLMOutputSchema {
		return ""
	}
	examples := []struct {
		context string
		json    string
		line    string
	}{
		{`### 示例 1：原因和目标明确时开始实施
上下文：用户要求修复空输入问题。已阅读 internal/parser/parser.go 和 internal/parser/parser_test.go，确认 Parse 在检查 input 前先解引用，且缺少空输入测试；探索额度已耗尽。`, `{"exploration":{"task_type":"modification","basis":"用户要求修复空输入的代码问题。","choice":"implement","target_files":["internal/parser/parser.go","internal/parser/parser_test.go"],"target":"在 Parse 解引用空输入之前返回错误。","evidence":"已查看的 Parse 实现在空值检查前解引用 input。","next_operation_type":"modification","next_operation":"应用补丁，将空值检查移到解引用之前，并添加空输入回归测试。"}}`, `BEGIN EXPLORATION
TASK_TYPE="modification"
BASIS="用户要求修复空输入的代码问题。"
CHOICE="implement"
TARGET_FILES="internal/parser/parser.go"
TARGET_FILES="internal/parser/parser_test.go"
TARGET="在 Parse 解引用空输入之前返回错误。"
EVIDENCE="已查看的 Parse 实现在空值检查前解引用 input。"
NEXT_OPERATION_TYPE="modification"
NEXT_OPERATION="应用补丁，将空值检查移到解引用之前，并添加空输入回归测试。"
END EXPLORATION`},
		{`### 示例 2：修改后测试失败，需要读取用例时申请延期
上下文：界面修改已确认，go test 报告 widget_test.go:42 断言失败。尚未读过该用例，探索额度已耗尽，仍可申请延期。`, `{"exploration":{"task_type":"modification","basis":"界面修改后仍有回归用例失败。","choice":"extend","gap":"尚不清楚失败断言依赖的初始状态。","blocking_reason":"仅凭报错行无法确定需要修正的状态更新分支。","investigation":"读取 widget_test.go 第 30–50 行，确认断言的前置条件和期望状态。","investigation_paths":["widget_test.go"],"exit_condition":"确认触发断言的输入和状态差异，定位待修正的分支。"}}`, `BEGIN EXPLORATION
TASK_TYPE="modification"
BASIS="界面修改后仍有回归用例失败。"
CHOICE="extend"
GAP="尚不清楚失败断言依赖的初始状态。"
BLOCKING_REASON="仅凭报错行无法确定需要修正的状态更新分支。"
INVESTIGATION="读取 widget_test.go 第 30–50 行，确认断言的前置条件和期望状态。"
INVESTIGATION_PATHS="widget_test.go"
EXIT_CONDITION="确认触发断言的输入和状态差异，定位待修正的分支。"
END EXPLORATION`},
		{`### 示例 3：必要依赖不可用且延期被拒绝时停止
上下文：用户要求的 API 迁移依赖工作区中缺失的私有 schema。访问失败，运行时拒绝继续延期。尚未修改文件。`, `{"exploration":{"task_type":"modification","basis":"用户要求的 API 迁移需要修改代码。","choice":"unable","reason":"必要的私有 schema 不可用，且不允许继续延期。","execution_state":"已确认 schema 缺失且访问失败；未修改文件，也未运行迁移验证。"}}`, `BEGIN EXPLORATION
TASK_TYPE="modification"
BASIS="用户要求的 API 迁移需要修改代码。"
CHOICE="unable"
REASON="必要的私有 schema 不可用，且不允许继续延期。"
EXECUTION_STATE="已确认 schema 缺失且访问失败；未修改文件，也未运行迁移验证。"
END EXPLORATION`},
		{`### 示例 4：将纯分析目标归类为分析任务
上下文：用户仅询问 Parse 如何处理空输入。阅读函数后已明确答案；用户未要求修改代码。`, `{"exploration":{"task_type":"analysis","choice":"","basis":"目标是解释现有的空输入处理，可根据已查看的函数回答，无需修改代码。"}}`, `BEGIN EXPLORATION
TASK_TYPE="analysis"
BASIS="目标是解释现有的空输入处理，可根据已查看的函数回答，无需修改代码。"
END EXPLORATION`},
	}
	var prompt strings.Builder
	prompt.WriteString("# 探索决策示例（根据实际观察调整路径和证据，不得编造证据）\n以下均为不附带工具调用的独立阶段决策；仅在运行时接受后执行下一步操作。\n")
	// 只注入当前协议的说明和示例，避免另一种协议的语法干扰输出。
	if schema == config.LineProtocolLLMOutputSchema {
		prompt.WriteString("多个目标文件必须重复 TARGET_FILES 行，每行只写一个字符串；不得使用数组字面量。\n")
	}
	for _, example := range examples {
		response := example.json
		if schema == config.LineProtocolLLMOutputSchema {
			response = "BEGIN RESULT\n" + example.line + "\nEND RESULT"
			if multiAgent {
				response = "BEGIN RESULT\n" + response + "\nEND RESULT"
			}
		} else if multiAgent {
			response = `{"result":` + response + `,"next":[]}`
		}
		prompt.WriteString("\n" + example.context + "\n响应：\n" + response + "\n")
	}
	prompt.WriteString("## 分类后的回答\n\nanalysis 分类被接受后，在后续响应中使用正常回答协议提供解释。")
	return prompt.String()
}
