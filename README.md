# codex-go

[效果](https://theviper.world/posts/codex-go/)

一个基于 Go 实现的 coding agent，支持代码读写、命令执行、计划执行与多代理协作，可在本地和服务端运行任务。

## Agent runtime 组件

### Agent Loop / Orchestrator（核心调度器）

核心采用“模型决策 → 执行工具 → 回填结果 → 再次决策”的 ReAct 循环。模型只提出动作，执行器负责校验、执行和状态推进；无工具调用时解析结构化结果，以 `completed` 或 `failed` 收尾。每个 ReAct 执行实例最多运行 100 轮。

`ProcessorOrchestrator` 按处理器返回的后继类型调度，支持直接 ReAct、planner 生成有序计划后由 ReAct 逐步执行，以及运行中通过 `switch_to_plan_execute` 升级为计划执行。同批分支可并发执行，结束后按调度顺序合并；计划步骤顺序推进，保存观察和完成证据。

运行中切换默认关闭；需要时在 ReAct 的 `allow_tools` 中显式添加 `switch_to_plan_execute`，例如参见 [`examples/react-and-plan-execute.yaml`](examples/react-and-plan-execute.yaml)。该工具仅在独立 ReAct 且尚未进入计划步骤时可用。

Multi-agent 模式由 `MultiAgentProcessorOrchestrator` 调度，每个代理复用 `MultiAgentReactProcess` 执行自己的 ReAct 循环。YAML 中通过 `name: multi-agent` 启用，以 `multi-agent.entry` 指定入口，在 `agents` 中定义各代理的职责、模型、工具权限和 `next_agents`，组成允许委派的有向图。可配置 supervisor/worker 分工，也支持 worker 继续向其他代理委派；模型只能选择当前代理的 `next_agents` 中的目标。

代理通过结构化结果 `MultiAgentResult.next` 提出委派，每个新子任务携带目标、完成标准和相关上下文。调度器并发执行同批子任务，等待整批结束后按委派顺序收集报告，再交回调用者决定继续委派或汇总答案。子代理以空 `next` 结束时自动回报调用者，入口代理结束时返回最终结果；子任务的业务失败作为报告交回调用者处理，执行错误则中止运行。`max_rounds` 限制整条执行链的代理调用总数，`max_parallel` 限制同时执行的代理调用数，与单个 ReAct 实例的 100 轮上限分别计数。

各次委派拥有独立的执行状态与工具历史，通过显式上下文和带来源的报告协作，同时共享工作目录。调度器将委派关系、每轮状态和子任务结果保存为检查点，恢复时复用已完成结果，继续未完成的委派。

实现入口：[`internal/agent/orchestrator.go`](internal/agent/orchestrator.go)、[`react.go`](internal/agent/react.go)、[`planner.go`](internal/agent/planner.go)、[`multi_agent.go`](internal/agent/multi_agent.go)、[`multi_agent_react.go`](internal/agent/multi_agent_react.go)、[`internal/config/agent.go`](internal/config/agent.go)。

### 探索预算与实施交接

普通 ReAct、计划中的实施步骤和修改型子代理共用运行时探索预算。探索按模型决策轮次累计，批量调查仍计一轮，新证据、实际修改或重新交接均不清零。模型取得上下文后分类，纯分析任务给出依据后可继续分析；有具体证据证明无需修改时可正常完成。

```yaml
base:
  exploration_budget:
    initial_turns: 12
    extension_turns: 4
    max_extensions: 2
    decision_retries: 1
    modification_window_turns: 3
agents:
  worker1:
    exploration_budget:
      initial_turns: 16
      max_extensions: 0
      decision_retries: 0
```

以上为可合入现有配置的片段。`base` 设置默认策略，`agents` 按实际配置名称逐字段覆盖；普通 ReAct 和计划实施步骤使用 `react`，多代理使用各节点名称。显式零次延期或纠错有效。不同计划步骤、不同委派及独立调用拥有独立额度；同一未完成实例恢复沿用已保存策略、消耗、延期、纠错及修改窗口，修改 YAML 不刷新其预算。

额度耗尽时必须独立提交实施、申请延期或无法完成决策，运行时校验和保存后下一轮才执行工具；同一响应中的工具及调度委派不会执行。延期需说明具体缺口、阻塞原因、定向调查和补齐条件，由运行时在次数和总预算内审批。实施交接需包含目标文件、预期变更、已有证据和下一项操作，默认三个业务决策轮内取得可确认目标变化。重复交接不刷新窗口，窗口不赠送探索额度；调用命令或声明修改不能替代文件变化证据。

普通输出使用 `exploration`；多代理使用 `result.exploration`，阶段响应省略业务 `status`、`answer` 并令 `next` 为空。Line Protocol 在相应的 `RESULT` 内放置 `EXPLORATION` 块，多代理需要放在内层 `RESULT` 中。例如：

```json
{"result":{"exploration":{"task_type":"modification","basis":"用户要求修复返回值","choice":"implement","target_files":["main.go"],"target":"修正返回值","evidence":"已读取错误分支","next_operation":"应用补丁"}},"next":[]}
```

真实修改后，支持的 `go test` 命令和对已确认目标的 `git diff -- <paths>` 核验不扣探索；重新调查源码仍扣探索，无法识别用途的命令保守按调查处理。默认最多 20 轮探索，整个实例仍受现有总决策预算和停滞机制限制。失败收尾保留确认变更、验证记录、未完成条件和停止原因；worker 的预算失败作为结构化失败报告交给调用者，工具结果未知或保存失败则停止自动执行。日志包含执行实例、任务类型、阶段、累计探索额度、延期次数、窗口余量及拒绝／停止原因。

### Model Runtime / LLM Adapter（模型层）

模型层通过 OpenAI Go SDK 对接 Responses API 及兼容接口，将与 provider 无关的 `ModelRequest` 转换为模型请求，并将 MCP 工具定义转换为原生函数工具。工具调用与返回按调用 ID 配对，供后续请求重放。流式与非流式请求共享输出处理逻辑；流式正文可实时输出，工具调用在响应完成后统一处理。

模型输出支持 JSON 和 Line Protocol，分别进行协议解析及业务校验。ReAct 和观察器的格式解析错误可累计纠正 3 次，第 4 次终止；模型请求错误和业务校验失败直接返回。基础代理配置和代理独立配置决定模型、接口地址、提示词及输出格式，目前没有多厂商专用适配层。

实现入口：[`internal/provider/responses.go`](internal/provider/responses.go)、[`parser.go`](internal/provider/parser.go)、[`internal/config/agent.go`](internal/config/agent.go)。

### Context & State（上下文与状态）

`ReactContext` 组装系统提示词、会话历史、目标、完成标准、观察、原生工具消息与持久状态；`ModelRequest` 提供请求快照。`DurableState` 表达运行身份、计划步骤和当前进度；计划步骤使用 `pending → running → completed/failed` 状态流转。不同步骤和独立委派拥有各自的执行实例，恢复时延续原实例。

观察区分已确认事实 `ConfirmedFacts`、已报告错误 `ReportedErrors` 和待验证推断 `ModelInferences`。顶层 `observe` 默认关闭。设为 `true` 后，每次 `exec` 返回已确认的结果时，观察器异步分析该结果。工具结果照常传给下一轮 ReAct，模型无需等待观察器。运行级完成标准可通过一次性的 `update_completion_criteria` 设置，计划步骤另有自己的验收标准。

实现入口：[`internal/context/context.go`](internal/context/context.go)、[`observation.go`](internal/context/observation.go)、[`internal/agent/observe.go`](internal/agent/observe.go)。

### Context Compaction（上下文压缩）

每次 ReAct 模型请求前检查输入 token 预算：上一请求报告的输入 token 数或当前上下文估算超过 24 × 1024 时，启动异步压缩；达到 32 × 1024 时，先等待压缩、保存检查点并复检预算，再继续请求。每个执行实例同时最多运行一个压缩任务，后台任务限时 2 分钟。估算按 ASCII 约四字符一个 token、其他字符一个 token 计算，并计入累计纠错消息及其中引用的非法输出。

压缩模型将旧摘要与新增工具记录合并为事实、已执行操作、未解决问题和剩余工作，并通过原调用 ID 保留证据来源。后续推理使用摘要和摘要未覆盖的完整工具交互，后台压缩期间追加的记录也会保留。每次摘要生成后最多复检、重试 3 轮；压缩或检查点保存失败时停止执行，保留已有检查点和完整工具记录。

压缩仅改变模型视图，完整执行记录仍按执行实例保存，可用本地工具 `read_tool_result` 按 `call_id` 分页回读，不会重新执行原工具。恢复时沿用摘要及其覆盖批次，新计划步骤和独立委派使用各自的摘要；工具结果未知时仍停止自动恢复。

压缩模型默认继承 `base.llm`，可通过 `agents.compact` 独立配置，不提供工具调用。`llm` 整块替换，独立配置时需提供模型和凭据来源：

```yaml
agents:
  compact:
    llm:
      api_key_env: OPENAI_API_KEY
      model: your-compact-model
      output_schema: json_llm_output # 或 line_protocol_llm_output
      stream: false
      reasoning_effort: high # 省略时为 none；取值需由模型支持
    sys_prompt: |
      保留与当前目标有关的关键证据。
```

`llm.reasoning_effort` 设置 Responses API 的 `reasoning.effort`，例如 `none`、`minimal`、`low`、`medium`、`high`、`xhigh`。配置值原样传给服务端，具体支持值由模型和网关决定；省略时保持 `none`。流式和非流式均生效；代理省略专用 `llm` 时继承 `base.llm`，提供专用 `llm` 时在该块单独设置。

`llm.max_output_tokens` 可设置单次响应的输出预算，例如 `32768`（需在模型和网关允许的范围内）；省略或设为 `0` 时使用服务端默认值，负数不合法。遇到 `status=incomplete`、`incomplete reason=max_output_tokens` 时，可调高此值，并检查网关的输出限制，将大型文件写入拆成多次工具调用。此设置与输入上下文压缩阈值独立；配置了代理专用 `llm` 时需在该块设置。截断响应仍作为失败处理，避免执行不完整的工具参数。

`sys_prompt` 追加到内置压缩指令，省略时继承 `base.sys_prompt`。已有数据库升级后需先执行 `./bin/codex-migrate --config agent.yaml`，添加 `execution_instance.compaction` 列。完整预算规则、同步等待日志、输出纠错和回读参数见 [ReAct 上下文压缩](docs/react-compaction.md)。

实现入口：[`internal/agent/compact.go`](internal/agent/compact.go)、[`read_tool_result.go`](internal/agent/read_tool_result.go)。

### Tool Runtime（工具执行层）

ReAct 通过 MCP stdio 连接独立工具进程，从服务获取工具定义，并根据 `allow_tools` 筛选模型可用能力。执行前再次检查权限和输入 schema，同轮独立调用并发执行；参数或工具错误作为工具结果回填，让模型根据实际错误调整操作。

内置 `read_file`、`list_dir`、`glob`、`grep`、`apply_patch` 和 `exec`，分别负责读取、浏览、匹配、搜索、补丁修改及命令执行。另有技能加载工具 `load_skill`，以及由执行流程开放的完成标准和模式切换控制工具。启动时扫描 `~/.agents/skills` 的技能名称与描述，正文按需加载到工具历史中。文件工具的路径边界与命令沙箱分别实施。

在 Linux 上需要启动服务、根据日志和接口响应逐步验证时，使用 `exec_start`、`exec_poll` 和 `exec_stop` 管理进程会话；验证命令继续通过 `exec` 执行。须在 `allow_tools` 中显式启用这些工具。进程会话随所属 ReAct 执行结束清理，完整配置和调用示例见 [服务启动与逐步验证](docs/exec-sessions.md)。

实现入口：[`internal/agent/base_react.go`](internal/agent/base_react.go)、[`tool_validation.go`](internal/agent/tool_validation.go)、[`skills.go`](internal/agent/skills.go)、[`internal/mcp/`](internal/mcp/)。

### Memory（记忆系统）

当前记忆由执行实例内的工具交互、结构化观察、计划步骤记录和同一会话的历史运行组成。新建或恢复运行时，应用层按运行顺序加载此前记录：已完成运行提供目标与结果，失败或主动中断的运行还提供执行进度、工具交互及错误。历史仅作为当前任务的参考，不恢复旧任务的调度状态，也不代表当前任务已经完成。

工具历史完整保留调用参数、结果及错误。可在 `base` 或 `agents.<name>` 中设置 `discovery_result_retention_turns`。默认保留 `glob` 和 `list_dir` 的调用与结果供后续 3 轮决策使用。设为 `-1` 时取消按轮次过期，设为 `0` 时下一轮即移除。同轮格式纠错沿用当前窗口，恢复执行时按已有工具批次继续计算。完整执行记录仍用于恢复、压缩及原文回读。当前没有独立的向量数据库、语义检索或自动提炼跨会话长期记忆；技能文件提供显式知识和流程复用。

实现入口：[`internal/application/history.go`](internal/application/history.go)、[`run.go`](internal/application/run.go)、[`internal/context/history.go`](internal/context/history.go)。

### Execution Environment / Sandbox（执行环境）

文件工具以 Workspace 为路径边界，校验相对路径和符号链接，拒绝越界访问。`exec` 在 Linux 上使用 bwrap 与 seccomp 隔离整个命令进程树：工作目录可读写，必要运行时目录只读挂载，临时目录独立，默认禁网，不继承宿主 HOME 或凭据环境。入口命令受白名单约束，允许的构建工具仍可启动项目脚本及子进程。

#### macOS 同步执行

在 macOS 26.6.2（25G83）arm64 上通过验收。同步 `exec` 自动使用系统 `/usr/bin/sandbox-exec`，需要 Command Line Tools 自带的 Python 3。每次启动时都会验证进程组隔离。缺少依赖或隔离失败会返回 `sandbox_startup`，文件工具仍可用。系统已弃用 `sandbox-exec`，升级系统后建议重新运行[生命周期验收](.scratch/mcp-file-tools/issues/11-verify-macos-process-tree-cleanup.md)。

- 每次执行使用独立的 HOME 和临时目录。Workspace 可读写，运行时目录只读。默认禁止网络和命名 Unix socket 连接。支持 `--exec-env`、`--exec-command` 和 `--runtime-dir`。显式命令列表替换默认列表。
- 自动只读授权有效的 GOROOT。Go 代理固定为 `off`。需要复用已下载的依赖时，先在宿主执行 `go mod download`，再使用 `codex-mcp --workspace "$PWD" --runtime-dir "$(go env GOMODCACHE)"`。只有明确授权该缓存目录时，执行器才将 GOMODCACHE 指向宿主缓存。
- 在 YAML 顶层设置 `exec_network: host` 或使用 `--exec-network host`，可让同步命令及其子进程连接宿主网络并监听端口。授权范围包括外部网络和本机服务，例如 `127.0.0.1:3307`。仅允许访问系统 DNS 解析器的 Unix socket，其他命名 Unix socket 仍受限。省略该设置或使用 `none` 时禁网。
- 暂不支持宿主命令自动发现、可写持久缓存、在线 Go 代理和进程会话。启用上述宿主策略会导致同步执行在启动前报错。
- 沙箱禁止 `setsid`、`setpgid` 和 `posix_spawn`。依赖这些操作的工具可能无法运行。命令因信号退出时返回 128 加信号编号。无法确认进程组清理完成时返回 `cleanup`，保留输出和已知退出码。详见 [ADR-0009](docs/adr/0009-macos-command-sandbox-contract.md)。

#### Linux 执行策略

默认只读挂载宿主程序的 GOROOT（目录及 bin/go 存在时），支持直接执行 Go 命令；不会从宿主 PATH 搜索 Go。其他外部工具链可在启动时通过 `--runtime-dir` 或 YAML 顶层 `runtime_dirs` 显式授权，例如 `--runtime-dir /home/user/go`。该目录只读挂载，目录本身及其 `bin` 子目录会加入受控 PATH；Go 需要授权完整的 GOROOT，而不只是 `bin`。修改配置或程序后需重启提供工具的进程。

可显式开启 `--discover-host-commands`，在初始化时从宿主 PATH 发现受控 PATH 中缺少的白名单命令。例如：

```sh
codex-mcp --workspace /path/to/project --discover-host-commands --exec-command poetry --exec-command python3
```

#### 宿主命令与运行时配置

Agent、CLI 和 consumer 通过 `--config` 加载的 YAML 支持以下顶层字段，适用于新建和恢复运行，包含内置工具及外部 MCP：

| YAML 字段 | 命令行参数 | 省略时的行为 |
| --- | --- | --- |
| `discover_host_commands` | `--discover-host-commands` | `false`，不从宿主 PATH 发现命令 |
| `exec_commands` | `--exec-command`（可重复） | 使用内置入口白名单 |
| `runtime_dirs` | `--runtime-dir`（可重复） | 不添加额外运行时目录；仍保留默认 Go 运行时策略 |

```yaml
discover_host_commands: true
exec_commands: [poetry, python3]
runtime_dirs: [/home/user/go]
```

命令行显式参数优先于对应配置；重复的 `--exec-command`、`--runtime-dir` 分别替换 YAML 中的列表。使用 `--discover-host-commands=false` 可覆盖 YAML 的 `true`。省略配置时保持原有默认行为：不开启宿主命令发现、使用内置入口白名单、不添加额外运行时目录。运行时授权属于顶层全局配置，不能由 agent 独立配置覆盖。

上述 YAML 片段需合入包含 `name`、`base.llm` 等必填字段的 Agent 配置。要让代理调用命令，还需在 `base.allow_tools` 或代理独立配置的 `allow_tools` 中启用 `exec`；宿主入口白名单与代理工具允许列表分别控制命令入口和工具调用权限。完整配置示例见 [`examples/react-agent.yaml`](examples/react-agent.yaml)。

例如，保留 YAML 中的运行时目录，仅关闭自动发现并将命令白名单替换为 `git`：

```sh
./bin/codex-cli --config agent.yaml --workspace /path/to/project \
  --task '检查 Git 工作区状态' \
  --discover-host-commands=false --exec-command git
```

独立启动 `codex-mcp` 时使用命令行参数；它不直接加载 Agent YAML。CLI 会将合并后的设置传给该子进程。

`--exec-command` 可重复，提供时替换 YAML 或默认入口白名单；命令行与 YAML 均省略时沿用内置白名单。上述参数同样适用于 Agent、CLI 和 consumer 入口，并传递给外部 MCP 进程。发现结果在初始化后固定，工具调用不能追加授权。发现器解析符号链接，只读挂载入口真实目录；若入口位于含 `pyvenv.cfg` 的 `bin` 目录，则只读挂载该虚拟环境以包含 Python 依赖。工作区中的入口、整个 HOME、工作区祖先和不安全目录不会自动授权。宿主 PATH 应由操作者控制；授权目录的完整内容会对沙箱可读。

自动发现不安装依赖、不继承宿主 HOME 或凭据环境。复杂工具链的额外解释器、模块或项目环境仍需通过 `--runtime-dir` 显式授权，或预先准备在工作区内；默认禁网保持不变。

MySQL 等集成测试可通过 `--exec-network host` 允许命令及其子进程使用宿主网络，配合可重复的 `--exec-env CODEX_TEST_MYSQL_URL` 传入指定宿主环境变量。默认 `none` 保持独立网络命名空间。`host` 授权整个宿主网络，并非仅开放数据库端口；Unix socket 的 seccomp 限制仍保留，不需要挂载 Docker socket。连接 Docker 发布到宿主的端口时使用宿主地址，例如 `127.0.0.1:3307`。

Agent YAML 顶层同样支持：

```yaml
exec_network: host
exec_env:
  - CODEX_TEST_MYSQL_URL
```

在启动 consumer/CLI 前 export `CODEX_TEST_MYSQL_URL`，变量值不会写入 YAML 或 MCP 启动参数。`--exec-network none` 可显式覆盖 YAML 的 `host`；命令行提供 `--exec-env` 时替换 YAML 列表，YAML 的 `exec_env: []` 表示不透传。只接受变量名，不接受 `NAME=value`；未设置的变量不传入，已设置的空值保留。授权值在执行器初始化时固定，更改宿主环境需要重启。`PATH`、`HOME`、`LANG`、`TMPDIR`、`XDG_CACHE_HOME` 和执行器管理的 Go 环境变量不能覆盖。网络/环境授权在新建、恢复、consumer、进程内工具和外部 MCP 中一致生效，工具调用无法追加授权。仅提供 MCP 工具的 `codex-mcp` 直接使用上述启动参数，Agent YAML 由 consumer/CLI 解析并传递。

#### 依赖代理与持久缓存

需要让 exec 下载 Go 依赖时，使用专用代理配置和可写缓存，不要将 `GOPROXY` 放进 `exec_env`：

```yaml
exec_network: host
exec_go_proxy: https://goproxy.io,direct
exec_caches:
  - name: go-mod
    # 宿主目录
    directory: /home/user/.cache/codex-exec/go-mod
    env: [GOMODCACHE]
  - name: pip
    directory: /home/user/.cache/codex-exec/pip
    env: [PIP_CACHE_DIR]
  - name: npm
    directory: /home/user/.cache/codex-exec/npm
    env: [npm_config_cache]
```

`exec_caches` 是语言无关的宿主授权：每项把一个专用绝对目录可写挂载到 `/run/caches/<name>`，并将 `env` 中的变量设为该沙箱路径。目录不存在时创建；缓存跨工具调用、进程会话和服务重启保留。接入其他语言只需增加目录与缓存变量映射，无需添加执行器分支。缓存名只能包含字母、数字、下划线和连字符，且以字母或数字开头。拒绝重复名称、重复变量、与 `exec_env` 冲突，以及与工作目录、系统目录、运行时或其他缓存重叠的目录；不能授权整个 HOME。所有沙箱命令都能修改授权缓存，请按信任范围分配目录；缓存没有自动清理或配额。

CLI、consumer 和独立 MCP 支持 `--exec-go-proxy VALUE`，以及可重复的 `--exec-cache '{"name":"go-mod","directory":"/home/user/.cache/codex-exec/go-mod","env":["GOMODCACHE"]}'`。显式 CLI 缓存列表替换 YAML 列表；`--exec-cache '[]'` 清空列表。`exec_caches: []` 同样不授权持久可写缓存。

省略配置时保留原有离线策略及宿主 Go 模块缓存只读挂载。host 网络模式只读提供系统公开 CA 证书目录以支持 HTTPS 校验。`exec_go_proxy` 只设置 `GOPROXY`，不开放网络；下载需要同时配置 `exec_network: host` 和 `GOMODCACHE` 可写缓存。可用 `exec_go_proxy: off` 显式关闭代理。`GOSUMDB=off`、`GOTOOLCHAIN=local` 保持原有设置，不自动下载 Go 工具链；更改配置后需重启提供工具的进程。

seccomp 进一步限制命名 Unix socket、io_uring 和非本机 ABI；隔离不可用时拒绝执行，不回退宿主。命令退出、超时或取消时清理整个沙箱。当前限制执行时间，`exec` 最长 5 分钟，stdout 和 stderr 完整返回且不截断；Agent 对超过约 8K token 的 exec 结果分块总结，只保存摘要及执行状态（见 [上下文压缩](docs/react-compaction.md)）；没有 CPU、内存、进程数或磁盘配额，也不会自动撤销工作目录中的文件修改。

实现入口：[`internal/mcp/exec_runtime.go`](internal/mcp/exec_runtime.go)、[`exec_seccomp_linux.go`](internal/mcp/exec_seccomp_linux.go)、[命令隔离 ADR](docs/adr/0002-command-sandbox-boundary.md)。

### Persistence & Recovery（持久化与恢复）

运行数据库（MySQL 或 SQLite）保存会话、代理运行、计划步骤、执行实例及工具执行记录，迁移由 `codex-migrate` 显式执行。工具执行前先事务登记整批调用，再逐项保存结果；运行检查点保存目标、模式、完成标准、计划和委派进度。保存失败或运行锁失效会停止后续调度，最终答案在保存成功后才输出。

通过 `--run-id` 显式恢复原运行，重放已确认的工具历史、跳过已完成步骤、恢复委派进度；已完成运行直接返回保存结果。若调用已登记但结果缺失，则标记为工具执行结果未知并停止自动恢复，避免重复副作用。这是检查点与确认记录机制，不保证外部工具副作用恰好执行一次。

同一运行同一时刻只允许一个进程执行。进程崩溃后可显式接管；用户主动中断会保存终态，后续输入创建新运行并参考旧历史。凭据和完整 YAML 配置不写入运行记录，恢复使用当前模型与工具配置。

实现入口：[`internal/application/resume.go`](internal/application/resume.go)、[`internal/database/runs.go`](internal/database/runs.go)、[`executions.go`](internal/database/executions.go)、[恢复边界 ADR](docs/adr/0003-resume-at-execution-boundaries.md)。

## 快速开始

以下以 `codex-cli` 为例，从构建、配置模型和初始化数据库开始，运行一个读取项目并说明模块职责的任务。`codex-cli` 会启动独立的 `codex-mcp` 子进程来执行工具调用。

### 环境准备

- Go 1.26.0 或兼容该 `go.mod` 的工具链。
- 文件工具依赖 `find`、`sed` 和 ripgrep（`rg`）；独立 MCP 服务启动时会检查这三个命令。
- Agent 运行需要已迁移的 MySQL 数据库或 SQLite 文件，配置见[运行数据库](#运行数据库)；纯 MCP 服务不需要数据库。
- 可访问的 OpenAI Responses API 或兼容接口，以及支持所选输出格式和函数工具调用的模型。
- Linux 上的 `exec` 需要 bwrap 和 seccomp。macOS 同步执行需要系统 sandbox-exec 和 Command Line Tools。

### 构建并运行 codex-cli

```sh
make build
```

构建产物为 `bin/codex-mcp`、`bin/codex-cli`、`bin/codex-consumer`、`bin/codex-server` 和 `bin/codex-migrate`，使用 `-trimpath` 和 `-s -w` 减小二进制体积。可以用 `GOOS`、`GOARCH`、`BUILD_DIR` 覆盖构建目标和输出目录。

创建 `agent.yaml`，将 `your-model` 替换为实际模型名；使用兼容接口时，将 `base_url` 替换为对应的 Responses API 基础地址：

```yaml
name: react
observe: false # 设为 true 后异步观察 exec 结果
log_level: info # debug 额外打印流式文本片段；error 减少诊断详情
# 可选：启用 Redis Stream 输出时取消注释，并填写实际连接信息。
# redis:
#   addr: 127.0.0.1:6379
#   password_env: CODEX_REDIS_PASSWORD
#   db: 0
base:
  llm:
    base_url: https://api.openai.com/v1
    api_key: OPENAI_API_KEY
    model: your-model
    output_schema: json_llm_output
    stream: false # true 使用流式 Responses API
  allow_tools:
    - read_file
    - list_dir
    - glob
    - grep
    - apply_patch
  sys_prompt: |
    只处理用户要求的任务，只修改工作目录中的目标文件，完成时简要说明结果和验证情况。
agents:
  observe:
    # 清除继承的任务执行提示词，只保留观察器内置提示词。
    sys_prompt: ""
```

`agents.observe` 继承 `base.llm`，不具备工具调用能力。Redis 输出默认未启用；需要时按 [Redis 输出](docs/redis-output.md) 配置。

### 运行数据库

本机使用 SQLite 时，把以下设置加到完整的 `agent.yaml` 顶层，与 `base` 同级：

```yaml
persistence:
  driver: sqlite
  path: ./runs.db
```

`path` 必填，可填绝对路径。相对路径以 YAML 所在目录为基准，例如 `/srv/codex/agent.yaml` 中的 `./runs.db` 指向 `/srv/codex/runs.db`。先准备可写的父目录，迁移命令会创建库文件。CLI、Consumer 和 Server 可在同一台机器上共享该文件。

使用 MySQL 时，先创建数据库，设置 `CODEX_MYSQL_URL`（例如 `mysql://user:password@127.0.0.1:3306/codex-go`）。可显式设置 `persistence.driver: mysql`，省略驱动时也默认使用 MySQL。

首次使用或升级时，先用同一份配置显式迁移，再执行任务。迁移可重复执行。迁移命令和 Server 只读取配置中的持久化设置，也接受仅含 `persistence` 的 YAML；这两个命令省略 `--config` 时沿用 MySQL 环境变量。

```sh
./bin/codex-migrate --config agent.yaml
export OPENAI_API_KEY='your-key'
./bin/codex-cli --config agent.yaml \
  --task '阅读项目并说明主要模块的职责' \
  --workspace /path/to/workspace \
  --mcp-command ./bin/codex-mcp
```

恢复时，将 `RUN_ID` 设为原运行 ID，并使用指向同一数据库的配置：

```sh
./bin/codex-cli --config agent.yaml --run-id "$RUN_ID" --mcp-command ./bin/codex-mcp
```

## 架构

下面以 `codex-cli` 入口展示运行时架构。实线表示主要调用或数据访问关系，虚线表示异步观察或可选输出。

```mermaid
flowchart TD
    CLI["codex-cli 命令行入口"] --> APP["Application 运行生命周期与恢复"]
    YAML["agent.yaml 模型、工具与代理配置"] --> APP
    APP --> ORCH["ProcessorOrchestrator 核心调度器"]
    ORCH --> PLAN["Planner 生成有序计划"]
    ORCH --> REACT["ReAct 模型与工具循环"]
    APP --> MULTI["Multi-agent 委派与报告汇总"]
    MULTI --> REACT
    REACT --> CTX["Context 上下文、历史与运行状态"]
    PLAN --> MODEL["Model Runtime 请求适配与输出解析"]
    REACT --> MODEL
    MODEL --> API["Responses API 或兼容接口"]
    REACT --> CHECK["工具权限与参数校验"]
    CHECK --> MCP["codex-mcp 独立进程 / MCP stdio"]
    MCP --> FILE["文件工具 / 路径边界校验"]
    MCP --> EXEC["exec / 平台命令沙箱"]
    FILE --> WS["Workspace 工作目录"]
    EXEC --> WS
    REACT -. "exec 结果（observe: true）" .-> OBS["Observer 异步观察器"]
    OBS --> MODEL
    OBS -. "回填观察" .-> CTX
    APP --> STORE["Persistence 运行锁、检查点与执行记录"]
    REACT --> STORE
    ORCH --> STORE
    MULTI --> STORE
    STORE --> DB[("MySQL / SQLite")]
    APP --> OUTPUT["Outputer 运行事件输出"]
    MODEL --> OUTPUT
    OUTPUT --> STDERR["codex.log 诊断信息"]
    OUTPUT -. "可选" .-> REDIS[("Redis Stream")]
    APP --> ANSWER["codex.log 已保存的最终答案"]
```

`codex-cli` 在宿主进程中组织模型调用和状态推进，`codex-mcp` 通过 stdio 提供工具服务；命令隔离在 `exec` 内部实施。运行数据库保存恢复所需的运行记录，Redis Stream 用于可选的事件输出。

### 各执行文件的职责与关系

`make build` 生成以下五个执行文件，默认输出到 `bin/`：

| 执行文件 | 作用 | 与其他组件的关系 |
| --- | --- | --- |
| `codex-cli` | 从命令行执行或恢复 Agent 任务，输出最终答案 | 调用共享 Application 运行层，访问模型接口和运行数据库，默认启动 `codex-mcp` 子进程；可选 Redis 输出 |
| `codex-server` | 提供 HTTP 任务提交、恢复、中断及 SSE 事件接口 | 将任务写入 Redis List，由 Consumer 执行；读取 Redis Stream 推送事件，并访问运行数据库查询运行与工具调用快照 |
| `codex-consumer` | 消费 Redis List 中的任务，执行或恢复 Agent 运行 | 与 CLI 复用 Application 运行层，访问模型接口和运行数据库，向 Redis Stream 写入事件；默认使用进程内工具，可通过 `--mcp-command` 启动独立 MCP 子进程 |
| `codex-mcp` | 提供文件读写、搜索与命令执行等 MCP stdio 工具 | 由 CLI、配置了 `--mcp-command` 的 Consumer 或其他 MCP 客户端连接；工具作用于指定 Workspace，独立运行无需数据库 |
| `codex-migrate` | 显式迁移所选数据库 | 在首次运行或数据库结构升级时单独执行，为 CLI、Consumer 和 Server 准备持久化表 |

```mermaid
flowchart TD
    USER["终端用户"] --> CLI["codex-cli"]
    CLIENT["HTTP / SSE 客户端"] --> SERVER["codex-server"]
    SERVER -->|任务入队| QUEUE[("Redis List")]
    QUEUE -->|消费任务| CONSUMER["codex-consumer"]
    CLI -->|启动 / MCP stdio| MCP["codex-mcp"]
    CONSUMER -. "指定 --mcp-command" .-> MCP
    CONSUMER -->|默认| LOCAL["进程内工具"]
    MCP --> WS["Workspace / 文件工具与命令沙箱"]
    LOCAL --> WS
    CLI --> API["Responses API 或兼容接口"]
    CONSUMER --> API
    CLI -->|"运行、检查点与运行事件"| DB[("MySQL / SQLite")]
    CONSUMER -->|"运行、检查点与运行事件"| DB
    SERVER -->|运行与工具调用快照查询| DB
    MIGRATE["codex-migrate"] -->|创建 / 升级表结构| DB
    CONSUMER -->|输出事件| STREAM[("Redis Stream")]
    CLI -. "可选输出" .-> STREAM
    STREAM -->|读取任务事件| SERVER
    SERVER -->|SSE 推送| CLIENT
```

命令行路径由 `codex-cli` 直接执行任务；HTTP 路径由 `codex-server` 接收请求，经 Redis 队列交给 `codex-consumer` 执行。Server 和 Consumer 是分别启动的进程，通过 Redis 协作；HTTP 提交成功表示任务已入队。CLI 与 Consumer 共享上述运行时组件，Consumer 不需要调用 CLI 二进制。

首次启动前按[运行数据库](#运行数据库)执行迁移。HTTP 部署还需启动 Redis、Consumer 和 Server，并让 Server 与 Consumer 使用相同的 Redis 数据库和运行数据库。接入方式见 [HTTP / SSE 服务](docs/codex-server.md)和 [Redis 任务消费](docs/redis-consumer.md)。

## 项目功能

### 任务执行与代理协作

- **单代理执行**：通过 ReAct 循环调用工具、处理结果并完成任务。
- **计划执行**：先生成有序计划，再逐步执行；支持运行中切换到计划模式。
- **多代理协作**：按职责和允许的委派关系分工，支持并发子任务、继续委派和报告汇总。
- **代理生命周期**：记录主代理和各次独立委派的父子关系、状态与输出归属。详见 [代理生命周期协议](docs/agent-lifecycle.md)。

### 模型接入与工具能力

- **模型配置**：接入 Responses API 及兼容接口，支持代理独立配置、流式输出、JSON 与 Line Protocol 输出格式。
- **文件操作**：读取文件、浏览目录、匹配路径、搜索内容和应用补丁。
- **命令沙箱**：在 Linux 和 macOS 上隔离同步命令，限制文件访问、网络和运行时间。
- **技能加载**：发现本地技能，按需加载正文，复用知识和工作流程。
- **工具权限**：按代理配置工具允许列表，并在执行前校验权限和参数。

### 上下文管理与运行恢复

- **任务上下文**：维护目标、完成标准、计划进度、工具交互和结构化观察。
- **上下文压缩**：超过 24K token 启动异步摘要，达到 32K 等待压缩并复检预算；保留完整执行记录，支持原文回读及摘要恢复。详见 [ReAct 上下文压缩](docs/react-compaction.md)。
- **会话延续**：新任务可引用同一会话此前运行的结果及已保存历史。详见 [会话历史与恢复](docs/conversation-history.md)。
- **检查点恢复**：恢复已确认的工具历史，跳过已完成步骤，继续未完成委派；工具执行结果未知时停止自动恢复。
- **主动中断**：停止整个运行及其子任务并保存中断状态；后续通过新运行延续会话，中断后的原运行不能恢复。详见 [HTTP 中断接口](docs/codex-server.md#主动中断运行)。

### 服务接入与事件输出

- **命令行入口**：直接执行或恢复任务，输出最终答案。
- **HTTP 与任务队列**：通过 HTTP 提交任务，由 Redis 队列交给 Consumer 执行，支持配置消费并发数。详见 [HTTP / SSE 服务](docs/codex-server.md) 和 [Redis 任务消费](docs/redis-consumer.md)。
- **实时事件**：通过 Redis Stream 和任务级 SSE 订阅正文、工具交互、用量与生命周期事件。详见 [Redis 输出协议](docs/redis-output.md)。
- **持久历史与回放**：保存运行与工具调用快照，任务级 SSE 支持 Redis 保留期内的游标接续。详见 [恢复代理视图与接续输出](docs/output-replay.md)。
- **会话查询**：查询会话内各次运行的状态、结果、错误及工具调用快照。详见 [会话运行查询](docs/codex-server.md#查询会话的全部代理运行)。

## 代码结构

```text
cmd/main.go           源码入口：直接 ReAct 或 MCP stdio 服务，不纳入 make build
cmd/codex-cli/        编排任务的 CLI，连接独立 MCP 子进程
cmd/codex-server/     HTTP 任务接口、历史查询与 SSE 订阅
cmd/codex-consumer/   Redis 队列消费者，执行或恢复任务
cmd/mcp/              独立 MCP stdio 服务
cmd/migrate/          显式创建/升级持久化表
internal/config/      YAML 校验、基础配置与独立配置解析
internal/database/    MySQL / SQLite 连接、显式迁移与运行存取
internal/application/ CLI 与 Consumer 共享的持久化运行生命周期
internal/server/      HTTP 路由、任务事件流与运行快照查询
internal/consumer/    队列任务消费、并发控制与终态通知
internal/rdb/         Redis 连接、队列与中断信号
internal/agent/       编排器、ReAct、planner、观察器与 worker
internal/context/     运行状态、步骤记录、上下文格式与提示词
internal/provider/    Responses API、输出 schema、协议解析与请求日志
internal/mcp/         文件工具、路径校验、补丁处理与命令隔离
examples/             YAML 配置示例
docs/adr/             架构决策
```

领域术语见 [GLOSSARY.md](GLOSSARY.md)。本地议题以 Markdown 记录在 `.scratch/<feature>/`，规则见 [议题跟踪说明](docs/agents/issue-tracker.md)。

Go 离线依赖：启动时读取宿主 Go 的 GOMODCACHE，将存在且通过目录边界校验的缓存只读挂载到 `/run/go-mod-cache`，并设置沙箱 GOMODCACHE。沙箱 GOPROXY=off、GOSUMDB=off、GOTOOLCHAIN=local；构建缓存仍位于隔离临时目录。请先在宿主运行 `go mod download` 预填充项目依赖，再启动或重启服务；缺失依赖不会自动下载。不会挂载整个 GOPATH 或宿主 HOME。

### 日志目录

命令行诊断、最终答案、consumer 状态和 agent/provider/server 运行日志统一追加写入进程当前目录下的 `./logs/codex.log`，目录不存在时自动创建。
可在 YAML 顶层配置：

```yaml
log_dir: /var/log/codex
```

`cmd`、`codex-cli` 和 `codex-consumer` 均支持 `--log-dir /path/to/logs`，
优先级为命令行参数 > YAML `log_dir` > `./logs`。新运行与恢复运行使用相同规则；
相对路径以进程当前目录为基准。日志追加写入，文件写入错误会返回给调用方。
日志格式为 `YYYY/MM/DD HH:MM:SS [INFO|ERROR] 内容`，最终答案也写入日志文件。
`codex-mcp`、`codex-server` 和迁移命令同样支持 `--log-dir`（默认 `./logs`）。
MCP stdio、HTTP/SSE 响应及 `--help` 保留原有协议或帮助格式；日志目录本身无法打开时，启动错误回退到带时间和级别的 stderr。
