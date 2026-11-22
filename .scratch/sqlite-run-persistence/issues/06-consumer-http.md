# 06: 通过 consumer 执行并通过 HTTP 查询会话

**What to build:** consumer 将任务写入所选数据库，用户可通过服务端读取同一会话及其代理运行。

**Blocked by:** 02

**Status:** ready-for-agent

- [x] 服务端的可选 --config 支持仅含 persistence 设置的 YAML；省略参数时沿用 CODEX_MYSQL_URL。
- [x] 使用同一 SQLite 文件运行 consumer 和服务端；通过现有查询入口核对任务运行状态、会话历史及代理参与实例。
- [x] 对 MySQL 和 SQLite 使用相同的任务及 HTTP 查询断言，验证两端从所选数据库读回一致的业务结果。
