# SQLite 读写关系

`make check` 在空内存库加载表、索引、视图和触发器。检查器逐条执行 `EXPLAIN`，通过 SQLite 授权回调记录表和字段。它不打开开发数据库，也不执行迁移或业务写入。

## 排查 `SQL_UNRESOLVED`

1. 查 `Exec`、`Prepare` 及其 Context 变体的 SQL 来源。优先使用 Go 常量。
2. 若 `dynamic: true`，检查拼接中的常量、具名字段、直接传参、局部赋值和字面量循环。检查器最多回溯 3 层、展开 32 种组合。同名变量在同一语句中取值一致。批量占位符只用一组参数预编译。
3. 若预编译失败，核对 schema 和 Python 使用的 SQLite 版本。它可能与应用内置版本不同。

来源不明、展开不全或预编译失败都会阻止全量检查通过。增加动态来源时补 [SQL 测试](../scripts/archcheck/test_sql.py)，运行 `make check-test`。

## 阅读关系图

搜索 `db:owners` 查看归属读写。`managed_containers` 是关联 `owners` 和 `container_records` 的只读视图。展开 `trigger:service_mount_release` 可查看解除接管前对 `node_service_mounts` 的读取。触发器写入单独计数，是否执行取决于操作、列和 `WHEN` 条件。

`report.json` 的 `read` 和 `write` 边在 SQLite 提供字段时带 `columns`。筛选、子查询和读取旧值也会产生读边。插入和删除通常只记录表名。边表示可能访问的对象，无法推断实际行数、提交结果或执行顺序。

[状态检查](check-states.md)读取插入、更新、冲突更新和列默认值。`expression` 保存表达式，`parameter` 和 `param` 记录占位符和 Go 实参。前态不明时记为 `*`。重复 SQL 和表结构的阈值见[重复与复杂度](architecture-check.md#重复与复杂度)。
