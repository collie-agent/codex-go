package agent

import (
	"github.com/collie-agent/codex-go/internal/config"
	state "github.com/collie-agent/codex-go/internal/context"
	filemcp "github.com/collie-agent/codex-go/internal/mcp"
)

// transientResultsContext 仅裁剪决策视图，原始记录继续用于恢复、压缩和回读。
type transientResultsContext struct {
	state.Contexter
	minimumBatch  int
	previousBatch int
}

func (c *transientResultsContext) ModelRequest() state.ModelRequest {
	request := c.Contexter.ModelRequest()
	kept := make([]*state.ToolResult, 0, len(request.ToolResults))
	for _, result := range request.ToolResults {
		switch config.McpToolName(result.ToolName) {
		case config.GlobMCPToolName, config.ListDirMCPToolName:
			// 即使目录结果保留轮数为零，下一轮仍应收到该调用的准入纠错。
			freshRejection := result.Batch == c.previousBatch && result.Status == filemcp.ToolCallRejectedStatus
			if result.Batch < c.minimumBatch && !freshRejection {
				continue
			}
		}
		kept = append(kept, result)
	}
	request.ToolResults = kept
	return request
}
