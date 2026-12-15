# 代码关系检查

**通过条件是所有规则的违规数之和为零。** `make check` 检查当前源码，任何一条违规都返回非零。没有警告等级、人工豁免或存量豁免。证明失败、识别到多个回调实现、超过相似度阈值都计错。规则只断言各自定义的性质，例如结构相似度违规不等于两个函数行为等价。

```bash
go generate ./internal/platform
make check
make check BASE_REF=HEAD
make check-changed
make check-staged
make check-test
make check-state
```

- `make check` 首次在 `bin/arch-tools/` 安装 [固定版本](../scripts/archcheck/tools.json) 的 jscpd 和 Acorn。通过 HTTPS 从 npm 仓库取本机平台所需的两个包，按 SHA-512 校验后只提取可执行文件和解析器，不执行安装脚本。支持 Linux 与 macOS 的 x64、arm64，需要 Go、Python 3.8+（含 SQLite JSON 函数）、Node 和 curl。普通静态扫描不执行应用代码。
- `BASE_REF` 让同一套检查器和规则扫描指定 Git 提交的源码归档。也可以用 `CHECK_OUT=bin/before` 保存报告，再指定 `BASELINE=bin/before/report.json`。配置不同的报告拒绝比较。两种比较都不改变 `make check` 的全量通过条件。
- `make check-test` 运行检查器的正反例，包括等于阈值、相差一个单位、单独一次未解析调用、缺少前态、伪守卫，以及基线无法掩盖违规。
- `make check-state` 在 Linux 上给测试二进制挂接 SQLite 观测器，验证真实行变更。检查器测试和运行期测试已加入 Linux CI。两者均不替代全量静态检查。
- Python 入口 `scripts/archcheck/check.py` 退出码 0 表示通过，1 表示违规，2 表示输入或工具出错。Make 对失败返回自身的非零退出码。检查器异常时不能使用旧报告判定本次结果。

## 评分与提交

首次用这套规则扫描 `dcda33a` 得到 400 项违规，固定为零分起点。全仓得分为 `max(0, 100 − 0.25 × 违规项数)`。每消除一项加 0.25 分，零违规得 100 分。切换比较基线、增加无违规代码都不会改变同一份源码的得分。降低某个函数的复杂度但仍然超限时，增量报告显示改善，消除该项后才加分。

| 命令 | 检查范围 | 通过条件 |
| --- | --- | --- |
| `make check` | 当前工作区 | 全仓零违规 |
| `make check-changed` | 工作区与 HEAD，包含未跟踪源码，可指定比较基线 | 违规总数不增加，且没有新增或恶化的比较键 |
| `make check-staged` | Git 暂存区与 HEAD | 同上，固定与 HEAD 比较 |

每次开发顺手修复相关旧问题。与 Git 提交比较时，“本次涉及”标出新增或替换的行与违规位置、相关函数范围的交集，帮助定位仍需处理的旧问题。跨模块问题可以分步处理。增量检查比较全仓，即使回归出现在未编辑的文件，或其他修复让总分提高，仍会拦截。已有问题全部清零后，任何违规都会让提交失败。

本地 [pre-commit 钩子](development.md#提交检查) 运行 `make check-staged`，报告放在 `bin/check-staged/`。CI 在 PR 上与目标分支的基准提交比较，在 master 推送时与推送前的提交比较。

## 输出与计数

`bin/check/index.html` 是独立离线关系图。选择“全部回调绑定”可按槽位搜索，例如 `members.Store.registerWithToken.reserve`。选择“浏览全部关系节点”可搜索函数、`pkg:internal/updater`、`db:owners`、`state:jobs.status=queued` 或 `/api/owners`。点击节点展开一跳上下游。

`report.md` 逐项列出触发位置和路径。`report.json` 顶层 `score` 是全仓得分，`passed` 等于 `findings` 是否为空。指定比较时另有 `baseline_score` 和 `changes`，增量检查单独记录 `incremental_passed`。

每条违规都有 `rule`、`subject`、`score`、`locations`、`detail`。单条违规的 `score` 是对应规则的测量值，不能跨规则比较。位置相对仓库根目录，从 1 开始。关系边含 `from`、`to`、`kind`、`loc`。完整数据另含 `functions`、`callbacks`、`packages`、`budgets`、`tables`、`machines`、`states`、`duplication` 和生效配置。

比较键由规则和对象组成，READ_WRITE、RESPONSE_WRITE 进一步区分写入目标。相同键按数值累加。移动行号一般不改变键。重命名、改变闭包顺序或片段内容会改变键，数值相等也不能证明调用图不变。

## 包边界

[imports.json](../scripts/archcheck/imports.json) 定义每个 Go 包的角色、允许方向、显式提供者、受限符号和独立命令的隔离集合。项目内 import 构成有向图，每个包是节点，每个导入位置是一条边。依赖边界由角色与接口决定，装配包可依赖多个实现。

| 规则 | 失败条件 |
| --- | --- |
| IMPORT_UNKNOWN | 包没有归类，或新增命令没有直接依赖清单 |
| IMPORT_DIRECTION | 目标角色不在源角色的 allow 集合，且这个包对没有列入 contracts。按有向包对汇总 |
| IMPORT_API | 受 surface 限制的包对引用名单以外的包级符号，或不能提取任何符号。按符号汇总 |
| IMPORT_REACH | 从 isolated 中的命令出发，经任意长度的 import 路径可达禁止角色。每个目标保留一条最短路径 |

例如 `cluster` 可以引用 `containers.ServiceStatus`，直接构造 `containers.NewHandler` 会触发 IMPORT_API。把调用移到中间包也不一定能通过，例如 `alpha-updater → updater → assistant → members` 触发独立命令隔离规则。

## 重复与复杂度

[阈值配置](../scripts/archcheck/rules.json) 中语义为上限的字段用严格大于，语义为触发阈值的字段用大于等于。jscpd 5.4.3 执行源码级 token 和归一化语法树两种匹配，检查器对 JSON 中的每一对结果再做数值判定。

| 规则 | 失败条件 |
| --- | --- |
| CLONE | jscpd 给出 kind=exact 且 tokens ≥ 60 且 lines ≥ 5 |
| SIMILAR | jscpd 给出 kind=similar、method=ast，两函数较小的 nodes ≥ 75 且 similarity ≥ 0.82。阈值用机器输出值，显示百分数不参与计算 |
| SQL | 去掉注释、统一引号外词元大小写及间距后，长度 ≥ 60 字符且出现在至少两个不同的函数与位置组合 |
| FIELDS / TABLE | 两个 Go JSON 结构体或两张 SQLite 表的同名同类型字段交集 ≥ 4 且交集大小除以并集大小 ≥ 0.70。表外键差异独立展示，不改变判定 |
| COMPLEXITY | 单个函数的圈复杂度 > 25 |
| NESTING | 单个函数控制流嵌套层数 > 4 |

SIMILAR 采用固定版本的 AST 模式。局部名称、字段名、字面量在归一化时被替换，保留调用名称与运算符，比较共享子树。相同 token 片段与结构相似函数是两种独立的违规。没有调用语义模型。规则不依赖对业务意图的猜测。

圈复杂度从 1 开始。Go 每个 if、for、range、非默认 case、非默认 select 分支、逻辑与、逻辑或各加 1。JS 每个 if、循环、catch、三元表达式、非默认 case、逻辑表达式各加 1。switch 和 select 本身增加嵌套层级，不另加复杂度。else if 链保持同一层级。嵌套函数和闭包独立计数，JS 脚本顶层也有单独的计数。Go 使用标准 AST，JS 使用 Acorn。阈值是仓库维护成本的上界，不用当前最大值反推上界。

## 调用与状态

- [动态回调规则](check-callbacks.md) 规定单目标且来源完整才能通过。CALLBACK_UNKNOWN 和 CALLBACK_AMBIGUOUS 都失败。
- [SQL 提取规则](check-sql.md) 规定已识别语句必须完整展开且通过空库预编译，违反时报告 SQL_UNRESOLVED。
- [状态转换规则](check-states.md) 定义状态集合、初始值、允许后继、写入者、保护状态和必备转换。STATE_INVALID、STATE_UNKNOWN、STATE_WRITER、STATE_MISSING 都失败。

调用路径沿直接调用、单目标回调和非异步调用的所有已知备选目标做广度优先搜索。遍历到闭包，不设置最大跳数。绑定、具名异步启动和包导入不当作同步调用。每个写入目标保留一条最短证据。网络入口由 remote_calls 指定函数名与方法、路径参数下标，下标从 0 开始。null 表示透明代理。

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

## 边界与重构验收

扫描 cmd、internal、dist 中的 Go、JS 和 SQL，排除 testdata、Go 测试、生成的 Go 和 .test.js。Go 按工作区源码合并分析各平台文件，外部依赖仅提供包名。声明级调用图不推断对象实例、执行顺序、反射、互斥分支或运行时调度。识别到的未证明情形计错，完全没有进入提取器的外部代码不在证明范围内。正常构建、竞态测试和 lint 仍需独立执行。

重构时以一条规则、一个对象和可重现的反例为单位。先固定业务测试，改动后查看原始路径和违规是否消失。比如概览返回前发生取消，旧代码的写入没有前态限制，会同时触发 STATE_UNKNOWN 和 STATE_MISSING。修复后这两条消失。存量违规仍让整仓失败，不能靠更新基线获得通过。
