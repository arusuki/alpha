# 状态转换检查

`make check` 按[状态契约](../scripts/archcheck/state_contracts.json)逐列核对 SQLite 写入。`jobs.status` 管扫描，`jobs.analysis_status` 管扫描后的分析，二者独立校验。

## 读报告

在 `report.json` 的 `machines` 中查字段汇总，在 `states` 中查写入者 `writer`、位置 `loc`、前态条件 `guard`、表达式 `expression`、目标 `targets` 和结果 `check`。`edges` 中的 `transition` 连接前后状态。一次 UPSERT 可产生插入和更新两条记录。

| 规则 | 检查项 |
| --- | --- |
| `STATE_WRITER` | 字段缺少契约，或 `writers` 未授权该函数 |
| `STATE_INVALID` | 初始值、前态、目标、转换、写入权限或保护条件越界 |
| `STATE_UNKNOWN` | 前态、参数或表达式不明，或字段没有可证明的写入且未规定路径 |
| `STATE_MISSING` | 至少一条 `required` 转换缺少证据 |

插入的前态记为 `INSERT`。更新只认同一语句中独立的等值合取项、常量 `IN` 列表和直接决定赋值的 `CASE` 分支。保留原值不算转换。`NOT`、顶层 `OR`、计算结果、子查询和 Go 中的前置检查都不能证明外层前态。

每个绑定值都要能在赋值点列全。其他函数中同一字段的常量可以揭示越界，但不能证明取值完整。所有可能的转换都须合法。

## 添加状态字段

1. 核对 [state_fields](../scripts/archcheck/rules.json)。默认识别 `status`、`state`、`phase`、`pending` 及以下划线加这些词结尾的列。同步完成[数据库升级](updater.md)。
2. 用 `表名.列名` 登记 `initial` 和 `transitions`。所有值都写成字符串，终态也要列出空后继。未定义和不可达的状态会被拒绝。
3. 在 `writers` 中按完整函数名授权。独立回调单列，事务闭包沿用所属函数。用 `required` 的 `[函数, 目标, 前态列表]` 要求每个前态都有直接证据。
4. 在 `preserve` 中列出各函数不得覆盖的状态。补正常、拒绝、取消或恢复测试，运行 `make check-test`。

例如，等待概览时用户可能取消分析。`agent.Manager.run` 只能从 `queued` 或 `running` 写入 `running`，否则会覆盖 `stop` 写入的 `cancelling`。见[取消回归测试](../internal/agent/cancel_state_test.go)。

## 运行期交叉验证

Linux 上的 `make check-state` 只在测试二进制中为 `platform.OpenDatabase` 挂接 SQLite 临时触发器。它检查业务插入和实际改变状态的更新，排除测试直接写入的样本。测试失败、零观测或非法转换都会返回非零。

`bin/check/observed.json` 记录前态、目标、调用位置、次数和合法性。触发器也可能记录后来回滚的事务。结果只覆盖测试走过的路径，不能豁免静态错误。
