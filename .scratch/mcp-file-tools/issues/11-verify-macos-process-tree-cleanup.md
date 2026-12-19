# 11: 实机验证 macOS 命令进程树回收

**What to build:** 在 macOS 26.6.2 arm64 上验证使用系统 `sandbox-exec` 的同步执行方案能回收整棵命令进程树。记录可复验的结果，作为开放 macOS 后端的前置条件。依据见 [macOS 沙箱规格](../spec.md#macos-命令沙箱设计已确认)。

**Blocked by:** None (can start immediately)

**Status:** needs-triage

- [x] 在真实 macOS 26.6.2 arm64 上运行生命周期验收，记录系统版本、架构和每种退出路径的结果。
- [x] 验证正常退出、超时和请求取消后，同步调用返回时整棵命令进程树已回收。
- [x] 验证入口先退出时，仍在运行或持有输出管道的后台子进程也会被回收，调用可以按时返回。
- [x] 应用入口在生命周期验收通过前继续返回 `sandbox_startup`。若不能证实整棵进程树已回收，记录缺失的保证，保留后端禁用状态及下游阻塞。

## 实机结果

在 macOS 26.6.2（构建 25G83）arm64 上，用系统 `/usr/bin/sandbox-exec` 和 `/usr/bin/python3` 3.9.6 运行[生命周期探针](../verify_macos_lifecycle.py)。候选方案给入口创建新会话，在入口退出、超时或收到取消时向入口的进程组发送 SIGKILL，再读取输出。探针只对固定测试命令运行，夹具创建子进程和孙进程，在候选调用返回后检查两个 PID，然后清理残留夹具。

| 进程布局 | 正常退出 | 超时 | 请求取消 |
| --- | --- | --- | --- |
| 同一进程组，后代继承输出管道 | 全部回收，约 0.27 秒返回 | 全部回收，约 1.00 秒返回 | 全部回收，约 0.22 秒返回 |
| 孙进程处于独立进程组，已关闭输出管道 | 孙进程仍存在，约 0.22 秒返回 | 孙进程仍存在，约 1.01 秒返回 | 孙进程仍存在，约 0.21 秒返回 |
| 孙进程处于独立进程组，保留输出管道 | 孙进程仍存在，读取输出超时 | 孙进程仍存在，读取输出超时 | 孙进程仍存在，读取输出超时 |

命令超时用例设为 1 秒。保留管道的独立进程组用例在回收后继续等待读取输出，三个用例均触发额外 1 秒的读取上限。同组正常退出用例在加入进程组回收前也触发了该上限。

从仓库根目录运行以下命令可复验。当前候选方案有 3 个通过用例和 6 个失败子用例，探针退出状态为 1。

```sh
sw_vers
uname -m
/usr/bin/python3 .scratch/mcp-file-tools/verify_macos_lifecycle.py -v
go test ./internal/mcp -run '^TestExecToolStartupFailureLeavesFileToolsAvailable$' -count=1 -v
```

另外通过默认配置的 stdio 入口（`go run ./cmd/mcp --workspace <临时目录>`）调用 `exec` 执行 `git --version`，实际返回 `isError=true`、`error_kind=sandbox_startup`、`exit_code=-1` 和空输出。同一 MCP 连接的 `read_file` 成功读取 Workspace 中的测试文件。

**首轮验收未通过。** 入口进程组的回收无法保证位于其他进程组的后代已退出，也无法保证其输出管道及时关闭。macOS 后端继续禁用。[Ticket 12](12-verify-macos-sync-exec-via-mcp.md) 和 [ticket 13](13-enable-macos-sync-exec.md) 仍受阻。

## Comments

2026-12-15 在相同系统上复验。原方案再次出现 6 个失败子用例。按会话 ID 重复查找和回收后代后，原来的 9 个场景通过，但新加的 `setsid()` 场景仍有残留。仅禁止 `setsid()` 时，`posix_spawn(..., setsid=True)` 仍能创建新会话。

[候选沙箱策略](../../../internal/mcp/macos_exec.sb) 同时拒绝两种系统调用。使用上面的 Python 命令复验，6 个测试方法覆盖的 11 个场景均通过，包括独立进程组的全部 6 种组合和两种新会话尝试。返回时未发现存活的夹具进程，未发生管道超时。正常退出约 0.26–0.43 秒，超时约 1.03–1.08 秒，取消约 0.23–0.32 秒。

该结果允许 ticket 12 验证固定命令。策略会禁止所有 `posix_spawn`，包括普通子进程启动。系统 Python 启动器也受影响，因此探针直接运行 Command Line Tools 的解释器。会话扫描与发送信号之间仍存在 PID 复用的竞态。结果限于已测场景，不能作为开放通用宿主命令的依据。正式入口继续禁用。

2026-12-16 在同一台 macOS 26.6.2 arm64 机器复验。正式策略增加对 `setpgid` 的限制。探针中的 separate-open 和 separate-closed 用例现在验证进程组切换被拒绝后，保留和关闭管道的后代均被回收。执行器使用进程组信号，取消逐 PID 扫描。组消失前遇到 EPERM 继续等待，只有 ESRCH 确认清理完成。6 个测试方法的 11 个场景均通过。另通过正式 MCP 测试 `TestMacExecForkDuringCleanup` 验证关闭输出管道后连续派生的后代没有残留，也没有延迟写入。
