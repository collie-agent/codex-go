# 01: 按配置迁移数据库

**What to build:** 运维人员可以用持久化配置初始化 SQLite 文件，并安全地重复执行迁移。

**Blocked by:** None (can start immediately)

**Status:** ready-for-agent

- [x] 迁移命令接受可选的 --config。仅含 persistence 段的 YAML 即可初始化 SQLite，无需模型凭据或 MySQL 连接。
- [x] persistence.path 支持绝对路径；使用相对路径时，从不同启动目录执行命令都打开相对于 YAML 所在目录的同一个文件。
- [x] 重复迁移保留已有记录；未知 driver 或选择 sqlite 时缺少 path 均返回配置错误。
- [x] 显式 mysql、省略 driver 及沿用无 --config 的旧命令均使用 CODEX_MYSQL_URL。
