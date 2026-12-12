package agent

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/collie-agent/codex-go/internal/config"
	filemcp "github.com/collie-agent/codex-go/internal/mcp"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func normalizeExtensionPaths(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, fmt.Errorf("extend requires investigation_paths with explicit workspace-relative paths")
	}
	normalized := make([]string, 0, len(paths))
	for _, path := range paths {
		clean := normalizedHandoffPath(path)
		if strings.TrimSpace(path) == "" || filepath.IsAbs(path) || clean == ".." || strings.HasPrefix(clean, "../") {
			return nil, fmt.Errorf("invalid investigation_paths entry %q; use a workspace-relative file or directory", path)
		}
		if !slices.Contains(normalized, clean) {
			normalized = append(normalized, clean)
		}
	}
	return normalized, nil
}

func extensionDirectories(workspace string, paths []string) []string {
	directories := make([]string, 0)
	for _, path := range paths {
		resolved, directory, err := filemcp.ResolveInvestigationPath(workspace, path)
		if err == nil && directory && path != "." && path == resolved {
			directories = append(directories, path)
		}
	}
	return directories
}

func (e *explorationState) allowsExtensionPath(workspace, path string, rootListing bool) bool {
	clean := normalizedHandoffPath(path)
	if filepath.IsAbs(path) {
		return false
	}
	if clean == "." {
		return rootListing && slices.Contains(e.ExtensionPaths, ".")
	}
	resolved, directory, err := filemcp.ResolveInvestigationPath(workspace, path)
	if err != nil {
		return false
	}
	if clean == resolved && !directory && slices.Contains(e.ExtensionPaths, clean) {
		return true
	}
	// 同时约束请求路径和符号链接解析结果，目录授权不能通过链接扩张。
	for _, scope := range e.ExtensionDirectories {
		if pathInExtensionDirectory(clean, scope) && pathInExtensionDirectory(resolved, scope) {
			return true
		}
	}
	return false
}

func pathInExtensionDirectory(path, directory string) bool {
	return path == directory || strings.HasPrefix(path, directory+"/")
}

func (e *explorationState) scopeDecisionRequired() bool {
	return e.Pending && e.ExtensionScopeRejections > e.Policy.DecisionRetries
}

func (e *explorationState) recordExtensionScopeRejection(reason string) {
	e.ExtensionScopeRejections++
	if e.ExtensionScopeRejections > e.Policy.DecisionRetries {
		e.Pending = true
		e.Rejection = reason
	}
}

// 延期仅授权明确路径上的原生调查工具，任意命令的读取范围无法从参数可靠判断。
func (e *explorationState) extensionScopeRejection(workspace string, params []*sdk.CallToolParams, calls map[string]string) string {
	if len(e.ExtensionPaths) == 0 {
		return ""
	}
	var rejected []string
	for _, param := range params {
		id, _ := param.Meta[toolCallIDMetaKey].(string)
		if calls[id] != "investigation" {
			continue
		}
		switch config.McpToolName(param.Name) {
		case config.ReadFileMCPToolName, config.GrepMCPToolName, config.GlobMCPToolName, config.ListDirMCPToolName:
			var args struct {
				Path  string
				Depth *int
			}
			raw, err := json.Marshal(param.Arguments)
			if err == nil && json.Unmarshal(raw, &args) == nil {
				path := normalizedHandoffPath(args.Path)
				rootListing := param.Name == string(config.ListDirMCPToolName) && (args.Depth == nil || *args.Depth == 1)
				if e.allowsExtensionPath(workspace, args.Path, rootListing) {
					continue
				}
				rejected = append(rejected, fmt.Sprintf("%s call_id=%q path=%q", param.Name, id, path))
				continue
			}
		}
		rejected = append(rejected, fmt.Sprintf("%s call_id=%q", param.Name, id))
	}
	if len(rejected) == 0 {
		return ""
	}
	return fmt.Sprintf("延期调查超出获批范围，整批未执行。获批路径：%q。被拒调用：%s。已知文件路径时，请在获批范围内用 read_file 读取当前源码。需要定位时，用 grep、glob 或 list_dir。根目录仅可用 list_dir 查看一层。仅在需要核对当时的证据时，用 read_tool_result 回读本次执行的成功结果。若需要其他路径，请单独提交新的 extend 并提供 investigation_paths，或在证据充分时直接进入实施。", e.ExtensionPaths, strings.Join(rejected, "；"))
}
