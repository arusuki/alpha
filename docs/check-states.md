# 状态转换检查

`make check` 逐列分析 SQLite 状态写入。对已声明的字段，再按[生命周期规范](../scripts/archcheck/state_contracts.json)验证合法性和必需转换。

## 读报告

在 `report.json` 的 `machines` 中查字段汇总，在 `states` 中查写入者 `writer`、位置 `loc`、前态条件 `guard`、表达式 `expression`、目标 `targets` 和结果 `check`。`edges` 中的 `transition` 连接前后状态。一次 UPSERT 可产生插入和更新两条记录。

| 规则 | 检查项 |
| --- | --- |
| `STATE_WRITER` | 相同字段的同一前态和目标由多个函数写入，包括独立回调 |
| `STATE_INVALID` | 初始值、前态、目标或转换不符合声明 |
| `STATE_UNKNOWN` | 前态、参数或表达式不明，或字段没有可证明的写入且未规定路径 |
| `STATE_MISSING` | 至少一条 `required` 转换缺少证据 |

插入的前态记为 `INSERT`。更新只认同一语句中独立的等值合取项、常量 `IN` 列表和直接决定赋值的 `CASE` 分支。保留原值不算转换。`NOT`、顶层 `OR`、计算结果、子查询和 Go 中的前置检查都不能证明外层前态。

每个绑定值都要能在赋值点列全。其他函数中同一字段的常量可以揭示越界，但不能证明取值完整。所有可能的转换都须合法。

## 添加状态字段

1. 核对 [state_fields](../scripts/archcheck/rules.json)。默认识别 `status`、`state`、`phase`、`pending` 及以下划线加这些词结尾的列。同步完成[数据库升级](updater.md)。
2. 无需登记写入函数。对所有识别的状态字段检查 SQL 前态条件、可解析赋值、写入分散与相同转换的重复写入者。报告中 `modeled=false` 表示只验证结构，未验证业务合法性。
3. 只有必须禁止或确保某些转换时，才为字段声明 `initial` 和 `transitions`。所有值使用字符串，终态列出空后继。用 `required` 的“目标 → 前态列表”要求每条边均有直接证据。写入者移动后仍需保持这些边。
4. 用回归测试验证操作、取消、失败恢复和并发场景。禁止把实现函数名写进许可。

## 运行期交叉验证

Linux 上的 `make check-state` 运行 internal 下的包测试，只在测试二进制中为 `platform.OpenDatabase` 和 `platform.OpenExistingDatabase` 挂接 SQLite 临时触发器。它检查业务插入和实际改变状态的更新，排除测试直接写入的样本。测试失败、零观测或非法转换都会返回非零。

`bin/check/observed.json` 记录前态、目标、调用位置、次数和合法性。触发器也可能记录后来回滚的事务。结果只覆盖测试走过的路径，不能豁免静态错误。
