# 代码关系检查

| 命令 | 通过条件 |
| --- | --- |
| `make check-changed` | 工作区相对 HEAD 无新增或恶化的违规，总数不增加。含未跟踪源码 |
| `make check-staged` | 暂存区相对 HEAD 满足同一条件。失败不得提交 |
| `make check` | 全仓零违规，无豁免 |
| `make check-test` | 检查器正反例通过 |
| `make check-state` | Linux 测试数据库的[实际状态转换](check-states.md#运行期交叉验证)合法 |

需要 Go、Python 3.8 以上、支持 JSON 的 SQLite、Node 和 curl。首次运行在 `bin/arch-tools/` 安装[固定版本](../scripts/archcheck/tools.json)的 jscpd 和 Acorn，按 SHA-512 校验。支持 Linux 和 macOS 的 x64、arm64。

## 评分与提交

全仓得分为 `max(0, 100 − 0.25 × 违规项数)`。零分起点固定为 `dcda33a` 的 400 项违规。超限值降低但仍超限时，报告列为改善，得分不变。

增量检查比较全仓。比较键由规则和对象组成，`READ_WRITE` 和 `RESPONSE_WRITE` 还区分写入目标。同键数值相加。其他修复不能抵消新增违规。重命名、闭包顺序或片段变化都可能改变键。

开发时按**本次涉及**定位与改动行相交的违规和函数，修复相关旧问题并补测试。提交前运行[暂存区检查](development.md#提交检查)。清零后每次提交都必须保持零违规。

指定 `BASE_REF=<提交>` 可用同一检查器扫描该提交。也可用 `CHECK_OUT=bin/before` 保存报告，再指定 `BASELINE=bin/before/report.json`。配置必须相同。比较基线不影响得分和全量通过条件。

## 读取报告

默认目录为 `bin/check/`，暂存区报告在 `bin/check-staged/`。

- `index.html` 可离线搜索函数、回调、`pkg:internal/updater`、`db:owners`、`state:jobs.status=queued` 和 `/api/owners`。点击查看相邻节点。
- `report.md` 列出违规位置和路径。行号从 1 起算。
- `report.json` 的 `passed` 表示全仓零违规。`incremental_passed` 是增量结果。顶层 `score` 是总分，单项 `score` 是该规则的测量值。

`scripts/archcheck/check.py` 退出码 0 表示通过，1 表示违规，2 表示输入或工具错误。失败时 Make 返回非零。工具出错时不要沿用旧报告。

## 包边界

[imports.json](../scripts/archcheck/imports.json) 定义包角色、依赖方向、允许的符号和独立命令的隔离范围。

| 规则 | 失败条件 |
| --- | --- |
| IMPORT_UNKNOWN | 包没有归类，或新增命令没有直接依赖清单 |
| IMPORT_DIRECTION | 目标角色不在源角色的 allow 集合，且这个包对没有列入 contracts。按有向包对汇总 |
| IMPORT_API | 受 surface 限制的包对引用名单以外的包级符号，或不能提取任何符号。按符号汇总 |
| IMPORT_REACH | 从 isolated 中的命令出发，经任意长度的 import 路径可达禁止角色。每个目标保留一条最短路径 |

## 重复与复杂度

[阈值配置](../scripts/archcheck/rules.json) 区分上限和触发值。结构相似不代表行为相同。

| 规则 | 失败条件 |
| --- | --- |
| CLONE | jscpd 给出 kind=exact 且 tokens ≥ 60 且 lines ≥ 5 |
| SIMILAR | jscpd 给出 kind=similar、method=ast，两函数较小的 nodes ≥ 75 且 similarity ≥ 0.82。阈值用机器输出值，显示百分数不参与计算 |
| SQL | 去掉注释、统一引号外词元大小写及间距后，长度 ≥ 60 字符且出现在至少两个不同的函数与位置组合 |
| FIELDS / TABLE | 两个 Go JSON 结构体或两张 SQLite 表的同名同类型字段交集 ≥ 4 且交集大小除以并集大小 ≥ 0.70。表外键差异独立展示，不改变判定 |
| COMPLEXITY | 单个函数的圈复杂度 > 25 |
| NESTING | 单个函数控制流嵌套层数 > 4 |

圈复杂度从 1 起算。分支、循环、非默认 case 和逻辑运算各加 1。JS 还计 catch 和三元表达式。switch 和 select 本身只增加嵌套，else if 保持同层。闭包和 JS 顶层独立计数。

## 调用与状态

详见[回调](check-callbacks.md)、[SQL](check-sql.md)和[状态转换](check-states.md)。检查器沿所有已知同步目标广度优先搜索，每个写入目标保留一条最短路径。绑定、具名异步启动和导入不算同步调用。

| 规则 | 失败条件 |
| --- | --- |
| RESPONSE_WRITE | ModifyResponse 字段回调可达 SQL 写入或 POST、PUT、PATCH、DELETE 调用 |
| READ_WRITE | 函数名末段匹配 read_names 且可达上述写入，按起点汇总 |
| LOCK_IO | Lock 或 RLock 后，同一词法块内显式解锁前存在可达远程入口的调用。defer 解锁保留至块末。按函数和锁汇总 |
| ENTRY | 同一状态字段的同一写入者同时可从含 *http.Request 参数的函数和 go 启动的具名函数到达 |
| ROUTE / SHARED | 同一 /api/ 开头的 Go 字符串字面量被 ≥ 3 个函数引用，或同一张表被 ≥ 2 个包直接写入 |
| STATE | 同一状态字段由 ≥ 3 个不同函数或回调写入 |
| HUB / FANOUT | 同一接收者有 ≥ 25 个方法且跨 ≥ 5 个文件，或一个函数有 ≥ 18 个不同的项目内直接目标 |
| ASSERT / ZERO | 同一函数有 ≥ 3 处单值类型断言，或出现返回三元组 0, nil, nil |
| UI / LONG_JS | 一个 JS 函数对 ≥ 5 个不同的 window.*UI 模块调用 open、leave、close 或 reset，或一行超过 500 个字符 |

扫描范围为 `cmd`、`internal`、`dist` 中的 Go、JS 和 SQL，排除 `testdata`、Go 测试、生成的 Go 和 `.test.js`。各平台文件合并分析。检查器不执行应用，也不推断实例、反射或调度顺序。仍需独立运行构建、竞态测试和 lint。
