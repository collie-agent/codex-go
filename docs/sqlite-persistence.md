# SQLite 持久化实现

本文档描述 SQLite 持久化后端的实现细节，包括配置、连接管理、Schema 迁移和运行锁机制。

## 概述

系统支持两种持久化后端：MySQL 和 SQLite。SQLite 适用于单机部署和开发环境，提供本地文件存储，无需外部数据库服务。

配置位于 `internal/config/persistence.go`，数据库操作位于 `internal/database/` 目录。

## 配置

在配置文件中指定 SQLite 驱动和数据库路径：

```yaml
persistence:
  driver: sqlite
  path: runs.db
```

### 配置规则

- `driver` 必须是 `sqlite` 或 `mysql`（默认）
- `path` 在 SQLite 模式下必填，指定数据库文件路径
- 相对路径基于配置文件位置解析为绝对路径，而非命令启动目录
- 数据库文件必须只有一个硬链接（防止多个路径指向同一数据库导致锁失效）

配置解析逻辑位于 `internal/config/persistence.go` 的 `resolve` 方法。

## 数据库打开

### 连接流程

`OpenSQLite` 函数（`internal/database/sqlite.go`）执行以下步骤：

1. **路径解析**：将相对路径转换为绝对路径
2. **URI 构建**：使用 `file://` 协议，路径按 URI 编码（防止文件名中的 `?` 和 `#` 被误解析）
3. **Pragmas 设置**：
   - `busy_timeout(5000)`：锁等待超时 5 秒
   - `foreign_keys(ON)`：启用外键约束
4. **连接验证**：Ping 数据库确认连接可用
5. **硬链接检查**：验证文件只有一个硬链接（`sqliteLinkCount` 函数）
6. **GORM 初始化**：使用 `gormlite` 驱动包装 SQLite 连接

### 驱动选择

使用 `github.com/ncruces/go-sqlite3` 纯 Go 实现，通过 `gormlite` 适配层集成到 GORM。

### 平台差异

硬链接检查使用平台特定实现：

- **Unix**（`sqlite_links_unix.go`）：使用 `unix.Stat` 获取 `Nlink`
- **Windows**（`sqlite_links_windows.go`）：使用 `windows.GetFileInformationByHandle` 获取 `NumberOfLinks`

## Schema 管理

### Schema 定义

表结构定义在 `internal/database/sqlite_schema.sql`，通过 `//go:embed` 指令嵌入到二进制文件：

```go
//go:embed sqlite_schema.sql
var sqliteSchema string
```

### 表结构

包含以下表：

- **conversation**：会话标识（`conv_id` 主键，`create_at`、`update_at` 时间戳）
- **agent_run**：运行记录（`run_id` 主键，`conv_id` 外键，`goal`、`status`、`result`、`error`、`failure_type`、`mode`、`completion_criteria`、`planning_context`、`workspace`、`multi_agent_checkpoint`）
- **step_execution**：步骤执行记录（`step_id`+`run_id` 复合主键，`execution_id`、`status`、`intent`、`completion_criteria`、`completion_evidence`、`observation`、`position`、`revision`）
- **execution_instance**：执行实例（`execution_id` 主键，`run_id`、`result`、`compaction`、`progress`）
- **tool_execution**：工具调用记录（`execution_id`+`position` 复合主键，`call_id`、`run_id`、`name`、`arguments`、`batch`、`batch_position`、`status`、`result`、`error`、`payload`）

### 迁移流程

`migrateSQLite` 函数执行迁移：

1. 开启事务
2. 按 `;` 分割 Schema SQL，逐条执行
3. 任一语句失败则回滚整个事务
4. 使用 `CREATE TABLE IF NOT EXISTS` 和 `CREATE INDEX IF NOT EXISTS` 确保幂等性

迁移必须通过 `codex-migrate` 命令显式调用，运行时不会自动建表。

## 运行锁机制

SQLite 使用独立文件实现运行锁，与 MySQL 的 `GET_LOCK` 机制不同。

### 锁文件结构

锁目录位于 `<database_path>.run-locks/`，文件名为运行 ID 的 SHA256 哈希。

### 获取锁流程

`acquireSQLiteRunLock` 函数（`internal/database/sqlite.go`）：

1. **定位数据库**：通过 `pragma_database_list` 查询主数据库文件路径
2. **解析符号链接**：使用 `filepath.EvalSymlinks` 获取真实路径
3. **创建锁目录**：`<database_path>.run-locks/`，权限 0700
4. **打开锁文件**：使用独立的 SQLite 连接，设置 `busy_timeout(0)`（不等待）
5. **获取写锁**：执行 `BEGIN IMMEDIATE` 开启写事务
6. **绑定 Context**：使用 `SetInterrupt` 将连接中断绑定到运行 Context

### 锁释放

- **正常释放**：调用 `RunLock.Release()` 关闭连接，事务自动回滚
- **进程退出**：操作系统释放文件锁
- **Context 取消**：通过 `SetInterrupt` 中断连接

锁文件保留在磁盘上，避免并发进程分别锁住旧文件和同名新文件。

### 与 MySQL 的差异

| 特性 | MySQL | SQLite |
|------|-------|--------|
| 锁机制 | `GET_LOCK` 命名锁 | 独立文件写事务 |
| 锁粒度 | 数据库连接级别 | 文件级别 |
| 锁存储 | 内存（MySQL 服务器） | 文件系统 |
| 等待策略 | `GET_LOCK(name, 0)` 立即返回 | `busy_timeout(0)` 立即返回 |
| 连接复用 | 锁持有期间使用专用连接 | 主连接池可保存其他运行的检查点 |

## RunStore 集成

`RunStore` 封装了运行相关的数据库操作，通过 `AcquireRunLock` 获取锁。SQLite 模式下调用 `acquireSQLiteRunLock`，MySQL 模式下使用 `GET_LOCK`。

`RunLock.Store()` 返回的 `RunStore` 在 SQLite 模式下使用锁连接，确保检查点事务与锁持有串行化。

## 错误处理

### 常见错误

- **路径缺失**：`persistence.path is required when persistence.driver is sqlite`
- **硬链接检查失败**：`SQLite database must have a single hard link: <path>`
- **锁获取失败**：`run <id> is already running`
- **表不存在**：提示运行 `codex-migrate` 命令

### 迁移提示

`migrationHint` 函数检测表不存在错误，返回友好的迁移提示。

## 测试覆盖

集成测试位于 `integration/sqlite_run_test.go`，单元测试位于 `internal/database/sqlite_runs_test.go`，覆盖：

- 创建失败时的事务回滚
- 运行锁的获取和释放
- 并发运行的互斥
- 硬链接拒绝
- 缺失运行的错误处理

## 相关文档

- [Agent Lifecycle](agent-lifecycle.md)：运行生命周期管理
- [Conversation History](conversation-history.md)：会话和运行记录
- [codex-server](codex-server.md)：HTTP 查询接口
