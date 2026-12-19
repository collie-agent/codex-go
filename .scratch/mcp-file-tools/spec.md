# MCP 文件工具

Status: ready-for-agent

## 已确认的要求

- 使用 `github.com/modelcontextprotocol/go-sdk/mcp` 提供 `list_dir`、`read_file`、`glob`、`grep`、`apply_patch` 和 `exec`。
- `list_dir` 通过 `find` 实现；`read_file` 通过 `sed` 实现；`glob` 和 `grep` 通过 `rg` 实现。
- 启动时指定工作目录，相对路径以该目录为基准。只允许访问工作目录内的文件，符号链接同样遵守此范围。
- `read_file.offset` 是从 1 开始的起始行，默认 1；`limit` 是最多读取的行数，默认 200；结果附带行号。
- `glob` 和 `grep` 默认遵循 `.gitignore`，搜索隐藏文件但排除 `.git/`；提供参数允许搜索被忽略的文件。
- `apply_patch` 用 Go 移植 `/home/xzp/workspace/atom-mcp` 的 unified diff 解析和匹配规则，支持新增、修改、删除，不支持重命名；仅处理 UTF-8 非二进制普通文件，拒绝符号链接目标，保留错误码 1201–1206。
- 所有工具共用启动时指定的工作目录，不提供工具级 `cwd` 参数；补丁中的路径以启动工作目录为基准。
- 提供工具注册函数和 stdio 启动入口，通过启动参数指定工作目录。
- `list_dir` 默认只列直接子项，包含隐藏文件、排除 `.git`；支持 `depth`，返回相对工作目录的路径和条目类型，不跟随符号链接递归。
- `glob` 接受 `pattern` 和可选 `path`，只返回文件；匹配以搜索目录为基准，结果路径相对工作目录，按路径排序。
- `grep` 默认正则搜索且区分大小写，支持字面搜索、忽略大小写和 glob 文件过滤；每条结果包含路径、行号、匹配行文本。
- 工具返回结构化结果及可读文本；列表和搜索默认最多 200 条，允许调整；单次响应最多 1 MiB，截断时明确标记。
- 命令默认超时 30 秒，支持请求取消，使用参数数组直接执行命令。
- 补丁在解析、路径验证或匹配失败时不修改任何文件；写入阶段失败不回滚已经完成的修改，错误结果明确报告已完成和失败的路径。
- `list_dir`、`glob`、`grep` 支持从 0 开始的 `offset` 和默认 200 的 `limit`，返回 `truncated` 和 `next_offset`；结果顺序固定，文件变化可能影响跨请求分页。
- 达到 1 MiB 响应上限时明确截断；`read_file` 返回下一次读取的行号。
- `read_file` 只读取 UTF-8 非二进制普通文件；允许读取最终目标仍在工作目录内的符号链接；起始行超过 EOF 时返回空结果，`offset<1` 或 `limit<1` 返回参数错误。
- 启动必须提供 `--workspace`，启动时检查目录以及 `find`、`sed`、`rg`，失败则退出；stdio 日志写入 stderr。
- 搜索无匹配返回成功的空列表；执行失败返回 MCP 工具错误。

## 参数契约

参数类型：路径、模式和补丁为字符串；`depth`、`offset`、`limit` 为整数；开关为布尔值。下表中未标默认值的参数必填，标为可选的参数允许省略。

| 工具 | 参数 |
| --- | --- |
| `list_dir` | `path="."`、`depth=1`、`offset=0`、`limit=200` |
| `read_file` | `path`、`offset=1`、`limit=200` |
| `glob` | `pattern`、`path="."`、`include_ignored=false`、`offset=0`、`limit=200` |
| `grep` | `pattern`、`path="."`、`glob`（可选文件过滤）、`literal=false`、`ignore_case=false`、`include_ignored=false`、`offset=0`、`limit=200` |
| `apply_patch` | `patch` |
| `exec` | `command`、`args=[]`（字符串数组） |

- 不提供工具级 `cwd`。
- `grep.path` 可以是文件或目录；`list_dir.path` 和 `glob.path` 必须是目录。
- `depth>=1`；列表和搜索的 `offset>=0`；读取的 `offset>=1`；所有 `limit>=1`。
- 可调整 `limit`，响应仍受 1 MiB 上限约束。

## 路径与顺序

- 启动参数 `--workspace` 必填，必须指向存在的目录；所有工具共享该目录。
- 工具只接受相对工作目录的路径，拒绝绝对路径；允许解析后仍在工作目录内的 `..`。
- 补丁路径遵循参考实现的规则，包括去除 git 的 `a/`、`b/` 前缀和使用 `/dev/null` 表示新增或删除。
- `list_dir.depth=1` 只列直接子项，不包含搜索目录自身；深度相对指定目录计算。
- `list_dir` 可以列出符号链接条目，不跟随链接递归；`glob` 和 `grep` 不跟随符号链接；读取链接的最终目标必须仍在工作目录内；补丁拒绝符号链接目标。
- 返回路径相对工作目录；目录列表和 glob 按路径排序，grep 按路径、行号排序。
- 对固定顺序的结果先应用 `offset`，再应用条数和响应字节上限；工作目录变化时不保证跨请求分页快照一致。

## 返回契约

- 结构化结果是唯一数据来源，可读文本从结构化结果生成。
- `list_dir`、`glob`、`grep` 返回 `items`、`truncated`、`next_offset`。目录条目包含路径和类型，glob 条目包含路径，grep 条目包含路径、行号和匹配行文本。
- `read_file` 返回带行号的 `lines`、`truncated`、`next_offset`；读取的下一偏移是行号。
- `next_offset` 在结果结束时为 `null`；发生条数或字节截断时标记 `truncated=true`，提供继续读取的偏移。
- 响应上限是完整 MCP 工具响应的 JSON 字节数，最多 1 MiB；结构化结果和可读文本都计入。
- 单条记录超过响应上限时返回明确错误，不能返回无法前进的分页结果。
- `apply_patch` 成功结果包含相对工作目录的 `affected` 路径；写入阶段失败时报告已完成和失败的路径。
- 空目录、搜索无匹配和读取偏移超过文件末尾均返回成功的空结果。
- 参数错误和执行错误返回 MCP 工具错误；补丁保留参考错误码：1201 无效补丁、1202 无效路径、1203 冲突或目标缺失、1204 目录目标、1205 符号链接目标、1206 写入失败。

## 执行与启动

- 使用 `github.com/modelcontextprotocol/go-sdk/mcp`，提供注册函数和 stdio 服务入口。
- 必须使用 `find`、`sed`、`rg` 实现已经指定的操作，以参数数组直接执行，不经过 shell 拼接。
- 启动检查工作目录和三个命令，缺少依赖时退出；stdio 日志写入 stderr。
- 启动参数 `--timeout` 默认 `30s`，统一控制各工具执行，支持请求取消。
- 补丁开始写入后发生超时或取消，按写入阶段失败规则报告完成情况，不承诺回滚。

## 设计状态

原有文件工具及新增命令 sandbox 的完整设计均已由用户最终确认，无待定设计分支。实现以本规格及相关 ADR 为准。

## 新增命令 sandbox（已确认）

### 已确认

- 在 `internal/mcp/exec.go` 新增独立的内部命令执行器；现有文件工具的命令调用不接入它。按后续用户要求将其注册为 MCP `exec` 工具。
- 使用 bwrap 构建 sandbox，入口命令仅允许 `find`、`git`、`grep`、`npm`、`poetry`、`python`、`python3`、`rg`、`sed`、`ts-node`、`tsx`。
- 白名单只约束入口命令；允许入口命令启动其他程序，整个子进程树受同一 sandbox 边界约束。
- sandbox 内允许读写整个 Workspace，包括删除文件、修改 `.git` 和在工作区内安装依赖。
- Workspace 根目录下已存在的 `.git` 目录额外以 bwrap `--bind` 显式读写挂载，避免继承只读子挂载；不跟随 `.git` 符号链接，也不额外暴露工作区外的 Git 元数据。
- 禁止访问工作区外的用户数据；运行必需的系统文件只读暴露，临时目录单独隔离。
- 默认完全禁网，包括访问宿主机网络服务；在线依赖下载与 Git 远程操作不可用。
- 上述 sandbox 保证适用于新增执行器，不代表现有文件工具或 Go 进程中的 `apply_patch` 已由 bwrap 隔离。
- 内部接口接受 context、Workspace、命令名和参数数组；固定在 Workspace 根目录执行，不提供 shell 字符串或独立 cwd。
- 命令名必须精确匹配入口白名单，不接受可执行文件路径。
- 仅自动暴露必要的系统运行目录；其他运行时目录由宿主配置显式加入并只读挂载，命令调用方不能扩大挂载范围。不自动挂载整个 HOME；显式加入目录的内容对 sandbox 内所有程序可读。
- 清空继承环境，仅设置必要的 PATH、语言环境以及指向隔离目录的 HOME 和缓存目录；不继承 token、SSH agent 或代理配置。Workspace 内的敏感文件仍包含在完整读写授权内。
- Linux 后端缺少 bwrap、所需隔离不可用或 sandbox 创建失败均返回错误，绝不退回宿主执行；相关检查仅影响新增执行器。
- 入口命令是否安装在调用时检查，不要求预先安装全部 11 个入口命令。
- 默认超时 30 秒并支持 context 取消；超时、取消或入口命令退出后清理全部子进程，不支持跨调用存活的后台任务。
- 非交互执行，stdin 关闭并呈现 EOF；分别完整返回 stdout、stderr 和退出码，不返回截断标记，不限制捕获或响应大小。
- 普通非零退出码作为执行结果返回；参数错误、sandbox 启动失败、超时和取消返回可区分的错误，并保留已捕获输出。
- 第一版只限制执行时间和捕获输出，不设置 CPU、内存、进程数或工作区磁盘配额；用户接受超时前仍可能耗尽这些宿主资源，不能将此版本描述为具备恶意代码资源隔离能力。
- 执行器初始化时固定受控 PATH 的目录集合，包含必要系统目录和宿主显式配置的运行时目录；入口命令仅从该集合解析，不搜索 Workspace。子进程使用同一初始 PATH，仍允许项目脚本显式运行工作区内的程序。
- 新增执行器额外拒绝将 `/` 用作 Workspace，拒绝 Workspace 与系统运行目录重叠，拒绝将整个宿主根目录或 HOME 作为额外运行时目录挂载。Workspace 本身仍由宿主明确授权；其中的虚拟环境按工作区权限访问。
- 使用独立的进程、网络、IPC、主机名和用户命名空间并移除 capabilities；只提供隔离的 `/proc`、最小 `/dev`、临时目录和必需系统配置，不暴露宿主 socket 或额外文件描述符。
- 使用继承到子进程的 seccomp 过滤器禁止创建 Unix socket，防止通过只读运行时目录或 Workspace 中的 pathname socket 连接宿主服务；允许匿名 `socketpair` 用于内部 IPC。禁止可绕过该限制的 `io_uring`、旧式 `socketcall` 和非本机 ABI；过滤器不可用时拒绝执行。
- 所需隔离能力不可用时拒绝执行；进程树清理必须覆盖命令正常退出、超时和取消，不能只杀死入口命令。

### 确认状态

- Q1–Q14 均已逐项确认，当前设计问题前沿为空。
- 用户已最终确认本节完整表达其意图，设计访谈结束，实现任务可执行。
- 实现任务见 `issues/06-bwrap-command-executor.md`；安全边界见 `docs/adr/0002-command-sandbox-boundary.md`。

### MCP exec 接入（后续用户要求）

- MCP 默认注册 `exec`；Agent 通过 `allow_tools: [exec]` 显式允许调用，工具名配置接受 `exec`。
- 接受必填字符串 `command` 和可省略的字符串数组 `args`（默认空数组）；拒绝 `null`、shell 字符串、可执行文件路径及 `cwd`、环境、挂载等额外参数。执行器保持现有入口白名单和 sandbox 边界。
- Workspace 固定为启动时配置；宿主可通过 `Config.RuntimeDirs` 或可重复的 `--runtime-dir` 指定只读运行时目录，工具调用不能扩大挂载范围。三个 CLI 入口均支持该参数。
- 返回 `stdout`、`stderr`、`exit_code`、`truncated`；普通非零退出仍为成功的工具调用。执行错误设置 MCP `isError`，另返回 `error_kind`（`parameter`、`sandbox_startup`、`timeout`、`canceled`、`cleanup`）及 `error`，保留已有输出；未运行命令时 `exit_code=-1`。Schema 校验失败由 MCP SDK 返回工具错误。
- 执行时限为服务端 `--timeout` 与内部 30 秒上限中的较短者，同时支持请求取消；不提供工具级超时参数。
- exec 完整返回两路输出，结构化结果和 JSON 文本保持一致，不适用文件工具的 1 MiB 响应上限，不返回 `truncated` 字段。非法 UTF-8 字节在文本表示中替换为 U+FFFD。
- 平台沙箱依赖或宿主运行时配置不可用时，仅 `exec` 返回启动错误；文件工具及 MCP 工具发现仍可用，绝不退回宿主执行。
- 任务见 `issues/10-register-exec-mcp-tool.md`。

### 访谈记录

- 第一轮：用户修正 Q1，现有命令调用不接入新增执行器；其余确认入口白名单语义、工作区读写边界和默认禁网。
- 第二轮：用户全部确认 Q5–Q9，确定调用接口、显式只读运行时目录、环境清理、隔离失败时拒绝执行和进程树生命周期。
- 第三轮：用户全部确认 Q10–Q14，确定非交互输入输出、错误与输出上限、资源配额不在第一版范围内、受控 PATH、根目录约束和命名空间隔离要求。
- 最终确认：用户回复 `confirm`，确认完整设计，实现任务标记为 `ready-for-agent`。

## 参考实现事实

- `atom-mcp` 接受标准 unified diff，支持新增、修改、删除，不支持重命名。
- 先检查所有路径并在内存中应用所有补丁，再开始写入；写入阶段失败不会回滚已经写入的文件。
- 匹配依次使用精确文本、忽略行尾空白、忽略首尾空白、有限标点归一化；按顺序向前寻找匹配，容忍过时行号。
- 补丁仅处理 UTF-8 非二进制普通文件，拒绝符号链接目标。
- 错误码为 1201–1206，成功返回相对工作目录的受影响路径。
- 来源：`/home/xzp/workspace/atom-mcp/src/atom_mcp/tools/apply_patch.py` 和 `docs/adr/0005-deterministic-patch-hunk-matching.md`。

## 设计访谈

- 第一轮：用户确认路径范围、读取分页和搜索默认范围；指定 `atom-mcp` 作为 `apply_patch` 的实现参考。
- 第二轮：用户确认注册函数与 stdio 入口、目录递归、glob 和 grep 接口、输出上限与命令执行约定。
- 第三轮：用户确认 Go 移植补丁规则、写入失败保证、分页、特殊文件处理和启动错误处理；明确移除工具级 `cwd`。
- 第四轮：用户确认完整参数表、相对路径和结果顺序、响应格式与字节上限、统一超时配置。


### Agent 对超长 exec 结果的保存

exec MCP 工具本身不截断输出。Agent 对超过约 8192 token 的 content 按预算分块累计总结，将摘要作为同一调用的工具结果保存，不保留原始 stdout、stderr；退出码、工具错误、调用标识及参数由程序保留。read_tool_result 只能读到保存的摘要。总结失败保存错误说明及已确认的执行状态，停止本轮调度，不重新执行命令。恢复直接复用已保存的结果。


### 宿主网络与环境授权

- `--exec-network none|host` / YAML 顶层 `exec_network`：默认 none；host 允许整个命令进程树使用宿主网络。Unix socket 的 seccomp 限制不变。
- 可重复的 `--exec-env NAME` / YAML 顶层 `exec_env: [NAME]`：只授权变量名，初始化时固定已设置的宿主值；其余宿主环境不透传，不允许覆盖执行器管理的环境变量。
- 命令行显式设置优先；环境变量列表替换 YAML 列表。新建、恢复、consumer、进程内和外部 MCP 均传递策略；exec 工具参数不提供网络或环境覆盖。

## macOS 命令沙箱（设计已确认）

- 首期目标是通过 macOS 的 `sandbox-exec` 支持同步 `exec`。同步执行必须满足现有的资源访问和进程生命周期契约，包括 Workspace 读写、宿主资源按授权开放、默认禁网，以及命令退出、超时或取消时回收整棵进程树。所需隔离能力不可用时返回 `sandbox_startup`，拒绝执行。
- macOS 首期开放同步 `exec`。`exec_start`、`exec_poll`、`exec_stop` 的开放取决于进程会话生命周期的独立验证，见 [ADR-0006](../../docs/adr/0006-execution-owned-process-sessions.md)。
- 在真实 macOS 上验证正常退出、超时和请求取消三条路径均能回收整棵进程树，包括入口已退出但后台子进程仍在运行的情况。验证通过后才开放后端。原生方案无法满足清理契约时，macOS 上的 `exec` 继续返回 `sandbox_startup`。
- 通过验收后按操作系统自动选择后端。macOS 使用系统的 `/usr/bin/sandbox-exec`。所需程序缺失或隔离初始化失败时，`exec` 返回 `sandbox_startup`，文件工具仍可用。
- 首期支持受控 PATH、显式只读运行时目录和显式宿主环境变量授权。支持 `exec_network: host` 开放 IP 网络和系统 DNS 解析，其他命名 Unix socket 仍禁止连接。宿主命令自动发现和持久可写缓存各自通过验证后再开放。宿主显式使用未支持的策略时，`exec` 返回指出相关设置的启动错误。
- 首期在 macOS 26.6.2 arm64 上验收。文档只列实际验证过的系统和架构。运行时仍检查沙箱能力，系统版本及二进制文件存在均不能代替该检查。
- 命令已运行但无法确认整棵进程树已清理时，`exec` 返回 MCP 工具错误 `error_kind: cleanup`，保留已捕获的输出和已知退出码。
- 有效 GOROOT 可按现有策略默认只读授权。外部 Go 模块缓存仅在宿主显式授权时只读使用。复用 `runtime_dirs` 显式授权宿主 Go 所报告的规范缓存目录，由执行器设置 `GOMODCACHE`。Go 代理固定为 `off`，显式设置其他代理值时返回指出 `exec_go_proxy` 的启动错误。
- 决策背景见 [macOS 沙箱 ADR](../../docs/adr/0009-macos-command-sandbox-contract.md)。

### 首期验收

- 先在真实 macOS 上验证进程生命周期，再开放 MCP `exec`。验证正常退出、超时和取消后均无残留进程，包括入口退出时仍在运行的后台子进程。未证明该契约之前，macOS 上的 `exec` 返回 `sandbox_startup`。
- 验证 Workspace 读写、外部用户数据访问限制、显式运行时目录只读、环境变量按授权传入、每次调用使用独立临时目录和 HOME、默认禁网及宿主本地服务访问限制。
- 通过 MCP 验证普通非零退出与沙箱启动失败可区分，错误时保留已有输出，未支持的宿主配置在命令运行前报错。同步执行能力通过验收后，进程会话工具仍报告 macOS 暂不支持，文件工具可用。补跑 Linux 执行器回归测试。
