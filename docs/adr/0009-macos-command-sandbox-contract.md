# macOS 命令执行沿用现有沙箱边界

为支持 macOS 本地开发，首期验证使用系统 `sandbox-exec` 提供同步 `exec`。`sandbox-exec` 已弃用，启动命令成功只能证明启动路径可用。进程生命周期须单独验收，因为 [ADR-0002](0002-command-sandbox-boundary.md) 要求命令正常退出、超时和取消时均回收整棵进程树。隔离能力无法满足该约定时拒绝执行。

验收后按操作系统选择后端。macOS 的进程会话在满足 [ADR-0006](0006-execution-owned-process-sessions.md) 的生命周期约定后另行开放。宿主授予的平台特定能力必须得到执行器支持，未支持的授权在启动命令前报错。

## macOS 平台例外

[ADR-0002](0002-command-sandbox-boundary.md) 默认只读挂载宿主 Go 模块缓存。macOS 收紧了这项授权，以免将含有私有模块源码的宿主目录自动暴露给命令。仅当 `runtime_dirs` 显式包含宿主 Go 报告的规范缓存目录时，才只读开放该缓存并设置 `GOMODCACHE`。有效的 GOROOT 仍默认只读开放。Linux 沿用原策略。

## 生命周期与兼容性

逐个查询 PID 的方案无法可靠覆盖回收期间新派生的进程。macOS 启动器创建独立会话，沙箱禁止 `setsid`、`setpgid` 和 `posix_spawn`，使命令及后代保持在同一进程组。每次运行前，Command Line Tools 的隔离 Python 解释器通过子进程验证这些限制。依赖上述调用的工具可能失败。命令启动成功由独立的状态管道确认，命令不能继承该管道。

正常退出、超时或取消后，执行器向整组发送终止信号。只有内核报告进程组已不存在才确认回收完成。确认或输出读取超时返回 `cleanup`。验收记录见 [工单 11](../../.scratch/mcp-file-tools/issues/11-verify-macos-process-tree-cleanup.md) 和 [工单 13](../../.scratch/mcp-file-tools/issues/13-enable-macos-sync-exec.md)。

## 宿主网络

同步 `exec` 默认禁网。宿主显式设置 `exec_network: host` 时，沙箱允许命令进程树通过 IP 连接、绑定和接收入站流量。授权覆盖所有地址和端口。macOS 的系统名称解析需要连接 `/private/var/run/mDNSResponder`，因此仅对此路径授权出站 Unix socket 连接。其他命名 Unix socket 仍受限。文件、环境变量和进程组策略保持不变。
