# Go 回调检查

每个调用点必须能追溯到唯一实现。检查器按 Go 符号区分同名字段，合并同一字段的不同实例和分支。多处绑定同一实现只算一个目标。

| 判定顺序 | 结果 |
| --- | --- |
| 任一来源不明，或没有目标 | `CALLBACK_UNKNOWN` |
| 来源完整，有多个目标 | `CALLBACK_AMBIGUOUS` |
| 来源完整，只有一个目标 | 生成 `callback` 调用边 |

## 定位来源

在 `report.json` 的 `callbacks` 中查找变量或字段，如 `members.Store.registerWithToken.reserve`。`bindings` 列出赋值位置，`targets` 列出实现，`gaps` 说明缺口。同一变量或字段的同类错误只报一次。

检查器追踪赋值、具名字段初始化、别名、类型断言、实参、具名函数返回值和闭包，直到没有新增绑定。缺少赋值、显式 `nil`、别名无具体实现、表达式无法解析或函数体在扫描范围外都会留下缺口。某个分支找到实现也不能消除其他分支的缺口。

## 调用图

`bind` 和 `register` 只记录装配位置。可达性检查遍历 `callback` 及全部已知的同步 `candidate`。`go` 启动单独处理。只有一个回调形参、回调接收 `*database/sql.Tx` 且仅直接同步调用它时，匿名事务体归入外围函数，具名回调按调用点连接。判断不依赖包、接收者、函数或形参的名称。

`functions[].unresolved` 还包含标准库等未映射的选择器调用，与回调违规分开计数。新增绑定方式时补[回调测试](../scripts/archcheck/test_callbacks.py)。
