# Exploration Phase 跳转

每个执行实例从 `exploring` 开始，并在运行检查点中保存 `Exploration.Phase`。阶段值有三个：`exploring`（探索或修改后的验证）、`implement`（履行实施交接）、`unable`（决定无法继续）。`analysis` 和 `modification` 是任务分类，`decision_required` 是根据预算和纠错状态计算的门禁。图中的结束节点表示执行结束。

```mermaid
stateDiagram-v2
    [*] --> exploring: 初始化
    exploring --> exploring: 分类、获批延期或交接前确认修改
    exploring --> implement: 实施交接获批
    exploring --> unable: 接受 unable 决策
    implement --> implement: 获批延期或继续履行交接
    implement --> exploring: 确认交接目标发生变化
    implement --> unable: 接受 unable 决策
    exploring --> [*]: 正常完成或触发停止条件
    implement --> [*]: 未确认修改便收尾、窗口耗尽或总预算耗尽
    unable --> [*]: 返回原因和已确认的执行状态
```

## 跳转条件

| 当前阶段 | 触发条件 | 下一阶段或结果 |
| --- | --- | --- |
| `exploring` | 分类通过。分类须有依据，已归为修改的任务改判为分析时还须提供无需修改的具体证据 | 保持 `exploring`。获准的分析分类可继续回答，并免于探索额度门禁 |
| `exploring` | `exploration.choice=implement` 通过校验，提供目标、证据和下一项实际修改操作，目标文件路径须相对于工作区 | 进入 `implement`，将任务归为 `modification`，开启新的修改窗口 |
| `exploring` / `implement` | `exploration.choice=extend` 通过校验，具备信息缺口、阻塞原因、调查计划及退出条件，同时满足延期次数和剩余总决策预算要求 | 保持原阶段，增加探索额度。已有修改窗口保持原余额 |
| `implement` | 运行时从可确认的工具批次证据中看见本次交接目标的文件内容或存在状态发生变化 | 回到 `exploring`，登记修改证据并清空窗口，沿用已消耗的探索额度和延期次数 |
| `exploring` / `implement` | `exploration.choice=unable` 提供原因和已确认的执行状态 | 保存 `unable`，结束执行 |

阶段决策可以在探索额度耗尽前主动提交。实施期间的阶段决策须单独提交。当前交接尚无确认修改时，重复提交 `implement` 会被拒绝。回到 `exploring` 后可以先验证，后续如需继续修改，可再次提交实施交接，由新窗口确认本次目标变化。

## 门禁和停止条件

- 非分析任务用完探索额度后触发门禁，最后一个预扣额度的探索轮仍可执行。已有待纠错的决策也会触发门禁。一般的决策拒绝会保留当前阶段并进入纠错，累计无效次数超过 `decision_retries` 时结束执行。
- `implement` 的修改窗口有余量时，探索额度触顶会限制调查批次，修改和符合规则的工作区检查仍可进行。额度不足时，含调查的批次整批拒绝并保留窗口余额。等待目标修改期间，无效阶段决策消耗一轮修改窗口。窗口耗尽仍无确认修改，或模型在确认修改前直接给出无工具的收尾响应，都会进入失败收尾。
- 已确认修改且没有待纠错决策时，探索额度触顶后仍允许独立验证，也可按正常协议提交 `completed`。若模型把验证和调查放在同一批次，运行时会拒绝整批，每个执行实例有一次单独重试验证的机会。如果修改发生在首次实施交接之前，阶段保持 `exploring`，在阈值处完成还要求最近一次修改之后的最近一批验证明确成功。验证失败后可依据已有证据提交后续实施交接，或获批延期后继续调查。
- 达到总决策预算的停止边界时，可从当前阶段直接收尾。`unable` 仅由有效的 `unable` 决策写入。

## 恢复

恢复沿用检查点中的阶段、交接、计数和剩余窗口。若工具结果已经保存但阶段尚未更新，恢复时会用已落盘的批次证据完成确认，满足条件时从 `implement` 回到 `exploring`。恢复时遇到已保存的 `unable`、耗尽的修改窗口或耗尽的纠错预算，会在请求下一次模型决策前收尾。

预算配置、工具准入和计费见[探索预算](exploration-budget.md)。实现见[阶段决策](../internal/agent/exploration_phase.go)、[实施交接与变更确认](../internal/agent/exploration_modification.go)、[批次记账和恢复](../internal/agent/exploration_accounting.go)及 [ReAct 执行循环](../internal/agent/base_react.go)。
