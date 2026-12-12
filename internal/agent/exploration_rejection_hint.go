package agent

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/collie-agent/codex-go/internal/config"
	state "github.com/collie-agent/codex-go/internal/context"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type rejectedRead struct {
	path    string
	pattern *regexp.Regexp
	line    int
}

// 只解析路径和查询语义明确的形式；未知命令不据此猜测历史调用。
func rejectedReads(param *sdk.CallToolParams) []rejectedRead {
	var args struct {
		Path, Pattern, Command string
		Args                   []string
		Offset                 int
		Literal                bool
		IgnoreCase             bool `json:"ignore_case"`
	}
	raw, err := json.Marshal(param.Arguments)
	if err != nil || json.Unmarshal(raw, &args) != nil {
		return nil
	}
	var paths []string
	var pattern *regexp.Regexp
	switch param.Name {
	case "read_file":
		if args.Path != "" {
			return []rejectedRead{{path: normalizedHandoffPath(args.Path), line: max(1, args.Offset)}}
		}
	case "grep":
		if args.Literal {
			args.Pattern = regexp.QuoteMeta(args.Pattern)
		}
		if args.IgnoreCase {
			args.Pattern = "(?i)" + args.Pattern
		}
		pattern, err = regexp.Compile(args.Pattern)
		paths = []string{args.Path}
	case "exec", "exec_start":
		if args.Command != "grep" && args.Command != "rg" {
			return nil
		}
		argv := args.Args
		for len(argv) > 0 && (argv[0] == "-n" || argv[0] == "-E") {
			argv = argv[1:]
		}
		if len(argv) < 2 || strings.HasPrefix(argv[0], "-") {
			return nil
		}
		pattern, err = regexp.Compile(argv[0])
		paths = argv[1:]
	}
	if err != nil {
		return nil
	}
	var reads []rejectedRead
	for _, path := range paths {
		if path == "" || strings.HasPrefix(path, "-") {
			return nil
		}
		reads = append(reads, rejectedRead{path: normalizedHandoffPath(path), pattern: pattern})
	}
	return reads
}

func (q rejectedRead) historicalPage(history []*state.ToolResult) string {
	for i := len(history) - 1; i >= 0; i-- {
		call := history[i]
		if savedReadPath(call) != q.path {
			continue
		}
		text, start, end := savedHandoffLines(call)
		if start == 0 || (q.line > 0 && (q.line < start || q.line > end)) {
			continue
		}
		if q.pattern != nil && !matchesSourceLine(q.pattern, text) {
			continue
		}
		return fmt.Sprintf("若需核对 %s:%d-%d 当时的源码，可用 read_tool_result({\"call_id\":%q,\"offset\":0,\"limit\":20000}) 回读。", q.path, start, end, call.ToolCallId)
	}
	return ""
}

// read_file 的行号是展示元数据，不能参与源码正则匹配。
func matchesSourceLine(pattern *regexp.Regexp, text string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		_, source, _ := strings.Cut(line, ": ")
		if pattern.MatchString(source) {
			return true
		}
	}
	return false
}

func (e *explorationState) rejectedBatchHints(params []*sdk.CallToolParams, calls map[string]string, history []*state.ToolResult, extensionBudget int) string {
	var hints strings.Builder
	locatingTarget := e.awaitingTargetChange()
	canExtend := e.Extensions < e.Policy.MaxExtensions && extensionBudget >= e.Policy.ExtensionTurns
	// 按原调用顺序反馈实际准入分类，避免历史源码提示掩盖可单独重提的目标读取。
	for _, param := range params {
		id, _ := param.Meta[toolCallIDMetaKey].(string)
		purpose := calls[id]
		fmt.Fprintf(&hints, "\n- %s call_id=%q", param.Name, id)
		locationTool := isTargetLocationTool(config.McpToolName(param.Name))
		if locationTool {
			var args struct {
				Path          string
				Pattern       string
				Offset, Limit *int
			}
			raw, err := json.Marshal(param.Arguments)
			if err == nil && json.Unmarshal(raw, &args) == nil {
				fmt.Fprintf(&hints, " path=%q", args.Path)
				if param.Name == "grep" && args.Pattern != "" {
					fmt.Fprintf(&hints, " pattern=%.300q", args.Pattern)
				}
				if param.Name == "read_file" && args.Offset != nil {
					fmt.Fprintf(&hints, " offset=%d", *args.Offset)
				}
				if param.Name == "read_file" && args.Limit != nil {
					fmt.Fprintf(&hints, " limit=%d", *args.Limit)
				}
			}
		}
		search, script := false, false
		if purpose == "investigation" && (param.Name == "exec" || param.Name == "exec_start") {
			var args struct {
				Command string
				Args    []string
			}
			if raw, err := json.Marshal(param.Arguments); err == nil && json.Unmarshal(raw, &args) == nil {
				search = args.Command == "rg" || args.Command == "grep"
				script = args.Command == "python" || args.Command == "python3"
				if args.Command != "" {
					fmt.Fprintf(&hints, " command=%.100q", args.Command)
				}
				// 搜索参数可交代原查询范围。解释器的脚本内容不复述。
				if search {
					fmt.Fprintf(&hints, " args=%.500s", fmt.Sprintf("%q", args.Args))
				}
			}
		}
		fmt.Fprintf(&hints, " [%s] ", purpose)
		if purpose == "investigation" {
			hints.WriteString("本项未执行：探索额度已耗尽。")
			if locationTool && locatingTarget {
				hints.WriteString("定位源码时，path 必须指向当前 target_files 中的单个文件。")
			} else if (locationTool || search) && canExtend {
				hints.WriteString("若仍需此查询，本轮只提交 exploration.choice=extend。用 investigation_paths 列出上面的路径，在 investigation 说明要确认什么，获批后用原生文件调查工具查询。implement 不授予调查额度。")
			}
			if script {
				if locatingTarget {
					hints.WriteString("若该脚本用于已明确的目标修改，请改用 apply_patch。")
				} else {
					hints.WriteString("若该脚本用于已明确的修改，先单独提交 exploration.choice=implement，下一批用 apply_patch 应用具体补丁。")
				}
			}
		} else {
			hints.WriteString("受同批调查调用影响，本项未执行。")
			if locatingTarget || purpose == "verification" || purpose == "workspace_check" || (purpose == "modification" && e.VerifiedFollowup != nil) {
				hints.WriteString("可用原参数单独重提。")
			}
		}
	}
	if locatingTarget {
		e.appendRejectedReadHints(&hints, params, history)
		hints.WriteString("\n已有证据足够时直接修改目标。")
	} else {
		hints.WriteString("\n已有证据足以直接写出补丁时，单独提交 exploration.choice=implement，设置 next_operation_type=modification，列出目标文件和具体补丁操作。")
	}
	// extensionBudget 已预留下一次独立决策及最终收尾轮，与延期审批的可用额度一致。
	if canExtend {
		hints.WriteString("若缺失源码阻塞修改，单独提交 exploration.choice=extend，填写 gap、blocking_reason、investigation、investigation_paths（准确的工作区相对路径）和 exit_condition。")
	} else {
		hints.WriteString("探索延期额度不足。")
	}
	hints.WriteString("无法继续时选择 unable。")
	return hints.String()
}

func (e *explorationState) appendRejectedReadHints(hints *strings.Builder, params []*sdk.CallToolParams, history []*state.ToolResult) {
	seen := make(map[string]bool)
	add := func(q rejectedRead) {
		hint := q.historicalPage(history)
		if hint == "" {
			hint = fmt.Sprintf("%q 缺少与本次请求匹配的历史源码。", q.path)
		}
		if !seen[hint] {
			seen[hint] = true
			hints.WriteString("\n" + hint)
		}
	}
	requested := make(map[string]bool)
	for _, param := range params {
		for _, q := range rejectedReads(param) {
			requested[q.path] = true
			add(q)
		}
	}
	// 交接计划中的未读目标也可能是实施阻塞点，例如尚未读过的测试文件。
	if e.Handoff != nil {
		if len(requested) == 0 {
			hints.WriteString("\n未识别出具体读取范围，可参考交接目标的历史记录：")
		}
		for _, target := range e.Handoff.TargetFiles {
			path := normalizedHandoffPath(target)
			if len(requested) == 0 || (!requested[path] && latestHandoffRead(path, history) == nil) {
				add(rejectedRead{path: path})
			}
		}
	}
}
