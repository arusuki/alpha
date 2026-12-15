# 状态转换检查

`make check` 将 SQLite 状态赋值和 [状态契约](../scripts/archcheck/state_contracts.json) 对照。契约按实际字段区分生命周期，例如 `jobs.status` 是扫描任务的状态，`jobs.analysis_status` 是完成扫描后自动分析的状态。两个字段即使用同一个字符串，也分别校验。

## 读报告

`report.json` 中的 `machines` 按字段统计写入点和规则命中数，`states` 逐项列出证据。一个 UPSERT 可能同时给出插入和冲突更新两条记录，数量不代表执行次数。每条记录包含函数或回调名 `writer`、位置 `loc`、SQL 前态条件 `guard`、赋值表达式 `expression`、候选目标 `targets` 和判定 `check`。直接从 SQL 推得的前后状态关系写入 `edges`，边类型为 `transition`，节点形如 `state:jobs.status=queued`。

### 证明条件

对每次写入构造可能的前态与目标对。INSERT 的前态为专用标记 INSERT。UPDATE 的前态由同一语句的独立等值合取项、常量 IN 列表或直接决定赋值的 CASE 分支限定。保留原值的分支不引入新的状态。NOT、顶层 OR、运算后的比较和子查询内部谓词都不能证明外层前态。绑定变量需要在赋值点还原出完整的有限取值集合。结构体其他生产位置的已知常量可以用于发现越界，单凭它们不能证明绑定完整。

通过要求字段和写入者都已声明、转换对非空、没有未确定的来源、每个可能的目标都在写入者许可集合内，并且所有转换对都属于允许关系。失败分类如下。

| 规则 | 失败条件 |
| --- | --- |
| STATE_INVALID | 明确发现初始值、前态、目标、转换、写入者的目标范围或状态保护约束越界 |
| STATE_MISSING | 契约标记为 required 的任一前态到目标关系缺少已证明的写入证据 |
| STATE_WRITER | 字段没有定义契约，或实际写入者不在 writers 中 |
| STATE_UNKNOWN | 前态、绑定值或表达式无法完整证明，或字段没有任何可证明的写入且无规定路径。事件记作 unproven |

以上四类全部失败。运行时锁、调用者约定、历史基线、测试通过都不会使静态证明失败的写入通过。

## 如何约束新增逻辑

1. 对于新增字段，检查 [rules.json](../scripts/archcheck/rules.json) 中 `state_fields` 是否能识别列名。默认覆盖以 status、state、phase、pending 为名或以下划线加这些词结尾的列。同步配置契约和项目规定的数据库升级。
2. 在契约中以 `表名.列名` 为键列出 `initial` 初始值和 `transitions` 后继表，后继为空的状态也要列出。状态统一使用字符串，包括 `"0"`、`"1"` 和空字符串。验证器拒绝未定义和不可达状态。
3. 通过 `writers` 指定每个函数可以写入的状态。具名回调和被识别为独立入口的匿名回调按完整名称单独授权，避免新注册的回调从外围函数继承写入权限。事务闭包沿用所属函数。可在 `required` 增加 `[函数, 目标, 前态列表]`，要求每个前态都有直接证据。使用 `INSERT` 指定创建路径。规则按当前 schema 中存在的字段生效，即使全部写入点被意外删除也能检查缺失。
4. 在 `preserve` 为特定函数声明不能覆盖的状态。若检测到明确的禁止转换，检查器报告越界。若更新缺乏可识别的前态条件，则提示覆盖风险。修改状态契约时同时补真实路径的正常、拒绝、取消或恢复测试。运行 `make check-test` 检查规则本身。

例如，`agent.Manager.stop` 在取消时写入 `cancelling`，`agent.Manager.run` 返回概览后只能从 `queued` 或 `running` 发布运行状态。取消请求可能发生在等待概览期间。对此，状态契约要求 `queued → running` 的证据，并保护 `cancelling`。测试 [TestStopDuringOverviewPreservesCancelling](../internal/agent/cancel_state_test.go) 固定这个交错顺序，在完成回调提交最终状态前读取数据库。

## 识别范围

检查器读取 SQL 的显式相等条件、简单 IN 列表和当前使用的单条件 CASE，保留原值的分支不产生转换。占位参数通过 Go AST 定位同一变量在绑定前的常量赋值。结构体跨函数传递时，按字段声明位置匹配具名初始化器，作为候选并保留未知标记。条件分支可能产生多条互斥路径，结果是保守集合。复杂表达式、别名、返回值、远端回调和只在 Go 中完成的前态校验不能提供本检查所要求的静态证据。状态检查不改动运行中的数据库。

## 运行期交叉验证

`make check-state` 通过 Go 测试 overlay 在 `platform.OpenDatabase` 返回前注册 SQLite 连接函数和 TEMP 触发器。只在测试二进制中生效。测试目标为 agent、bastion、cluster、members、storage。记录业务调用产生的 INSERT 和实际改变值的 UPDATE，排除由测试文件直接写入的夹具。对每一条观测，插入目标必须属于 initial，更新必须属于相应的 transitions。测试失败、完全没有观测或任一观测非法均返回非零。

`bin/check/observed.json` 记录前态、目标、业务位置、发生次数和合法性。观测发生在 SQL 触发器执行时，其中可能包含后来回滚的事务。只覆盖测试实际走到的路径、挂载的连接和契约已定义的字段，不推断所有时序，也不会豁免静态错误。
