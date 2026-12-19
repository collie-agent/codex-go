# 12: 通过 MCP 验证 macOS 同步 exec

**What to build:** 使用已通过生命周期验收的 macOS 后端，通过 MCP 集成测试运行一次完整的隔离命令。正式入口在首期宿主授权验收后启用。依据见 [macOS 沙箱规格](../spec.md#macos-命令沙箱设计已确认)。

**Blocked by:** [11 实机验证 macOS 命令进程树回收](11-verify-macos-process-tree-cleanup.md)

**Status:** ready-for-agent

- [x] 在真实 macOS 上通过 MCP `exec` 验证命令及其子进程可读写 Workspace，未授权的外部用户数据不可访问。
- [x] 验证默认禁网，包含宿主本地网络服务及命名 Unix socket，并验证每次调用具有独立的 HOME 和临时目录。
- [x] 验证入口白名单、参数数组、stdin EOF 和当前同步 `exec` 响应契约。普通非零退出返回命令结果，超时和取消保留已捕获输出并返回对应错误。
- [x] 隔离未建立时返回 `sandbox_startup`。命令已运行但清理无法确认时返回 `cleanup`，保留已捕获输出和已知退出码。

## Comments

2026-12-15 在 macOS 26.6.2（25G83）arm64 上复验。Ticket 11 的生命周期探针有 3 个通过用例和 6 个失败子用例。独立进程组中的孙进程在正常退出、超时和取消后均仍存在。孙进程保留输出管道时，三条路径的输出读取均超时。

正式 stdio 入口 `cmd/mcp` 的启动失败路径已验证。通过同一 MCP 连接调用 `exec` 执行 `git --version`，返回 `isError=true`、`error_kind=sandbox_startup`、`exit_code=-1` 和空输出，随后 `read_file` 成功读取测试文件。现有 `TestExecToolStartupFailureLeavesFileToolsAvailable` 通过。

同步 `exec` 已将 `ErrCommandCleanup` 映射为 `isError=true` 和 `error_kind=cleanup`，保留 stdout、stderr 和已知退出码。`TestExecToolCleanupFailurePreservesCommandResult` 通过 MCP `tools/call` 验证了响应，测试在命令执行边界提供清理失败结果。macOS 实机上的清理失败和其余隔离场景仍需通过 ticket 11 的后端验证。

### 2026-12-15 候选后端实机复验

macOS 26.6.2（25G83）arm64 上，[生命周期探针](../verify_macos_lifecycle.py) 通过后，[Darwin 集成测试](../../../internal/mcp/exec_darwin_test.go) 通过内存 MCP 连接调用同步 `exec`，使用同一沙箱策略、独立会话和真实的 `/usr/bin/sandbox-exec`。Go 测试通过内核进程列表复查会话成员。验收入口仅编入 Darwin 测试，允许的入口为 `python3`。

- 父子进程在 Workspace 交换文件，读取和改写外部测试文件均被拒绝。宿主回环 TCP 监听器与 Workspace 内可见的命名 Unix socket 均拒绝连接。连续两次调用的 HOME 和 TMPDIR 均独立可写。
- 白名单拒绝 sh，参数数组保留空串、空格和字面量，stdin 为 EOF。退出 7 为普通结果，结构化响应与文本一致。
- 独立进程组的后台进程保持输出管道打开。正常退出、超时、取消返回时均已回收，后两者保留双流输出并分别报告 timeout 和 canceled。取消由服务端中间件在输出就绪后触发，以便客户端仍能读取工具响应。
- 缺失策略文件返回 sandbox_startup 和退出码 -1。将发送回收信号后的确认时间设为零，实际触发 cleanup，保留双流输出和退出码 7。

从仓库根目录复验，以下两条命令均通过。

```sh
/usr/bin/python3 .scratch/mcp-file-tools/verify_macos_lifecycle.py -v
go test -race ./internal/mcp -run '^(TestMacExec|TestExecTool(RejectsInvalidInputs|StartupFailureLeavesFileToolsAvailable|CleanupFailurePreservesCommandResult))' -count=2
```

限制见 [ticket 11](11-verify-macos-process-tree-cleanup.md#comments)。通用命令对 posix_spawn 的依赖、宿主授权与正式入口仍需在 ticket 13 处理。正式入口在 macOS 继续返回 sandbox_startup。

2026-12-16 验收测试已切换到正式 MCP 注册入口。正式后端使用进程组回收和独立启动状态管道。缺失解释器返回 sandbox_startup，真实退出 127 保留为命令结果，SIGTERM 返回 143。清理确认超时在执行器层验证，MCP 错误映射由 `TestExecToolCleanupFailurePreservesCommandResult` 单独验证。
