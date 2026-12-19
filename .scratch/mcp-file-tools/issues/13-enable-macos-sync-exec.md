# 13: 验收宿主授权并启用 macOS 同步 exec

**What to build:** 在已通过隔离验收的 macOS 上，通过现有宿主配置使用只读运行时和离线 Go 依赖。首期验收通过后，现有 MCP `exec` 自动采用系统 macOS 后端。依据见 [macOS 沙箱规格](../spec.md#macos-命令沙箱设计已确认)。

**Blocked by:** [12 通过 MCP 验证 macOS 同步 exec](12-verify-macos-sync-exec-via-mcp.md)

**Status:** ready-for-agent

- [x] 通过实际 MCP 调用验证受控 PATH、显式只读运行时目录和显式环境变量授权。入口解析排除 Workspace，仅授权的宿主环境变量可透传。
- [x] 验证默认只读使用有效 GOROOT，通过 `runtime_dirs` 显式授权外部 Go 模块缓存，并验证缓存只读、Go 代理为 `off`。
- [x] 宿主设置自动命令发现、持久可写缓存、`exec_network: host` 或在线 Go 代理时，`exec` 在执行命令前返回 `sandbox_startup`，指出不支持的设置。
- [x] 首期验收通过后，macOS 使用系统 `/usr/bin/sandbox-exec`。缺少程序或无法建立所需隔离时返回 `sandbox_startup`。文件工具继续可用，`exec_start`、`exec_poll`、`exec_stop` 在 macOS 报告暂不支持。
- [x] 更新使用文档，标明实际验证的系统和架构。通过正式 MCP 入口复验 macOS 行为，并在 Linux 上通过现有执行器和进程会话回归测试。

## Comments

2026-12-16 在 macOS 26.6.2（25G83）arm64 验收。内存 MCP 验证受控 PATH、显式入口替换、环境变量快照、只读目录、Go 缓存授权、未支持策略及三个进程会话工具的报错。通过 `cmd/mcp` 的 stdio 入口执行 git --version、go list、go build 和 Python，退出码均为 0。同一连接中 exec_start 报告 macOS 暂不支持，read_file 可用。

Linux 回归使用 Debian 13 arm64、bwrap、独立 GOROOT 和 npm。执行器、离线依赖与进程会话共 74 项测试通过，无跳过项。复验命令如下。

```sh
go test ./internal/mcp -run '^Test(Exec|CommandExecutor|NewCommandExecutor|GoTidy|HostNetwork)' -count=1
```

macOS 平台限制见 [ADR-0009](../../../docs/adr/0009-macos-command-sandbox-contract.md)。
