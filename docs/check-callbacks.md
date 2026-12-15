# Go 回调解析判据

调用点由调用者、源码位置和被调用的变量或字段（slot）确定。检查器使用 Go 符号身份区分同名字段，按声明合并同一字段的不同实例。赋值、带字段名的结构体字面量、局部别名、类型断言、函数实参、具名函数返回值和返回闭包建立绑定关系。调用经接口或函数字段转交参数时，迭代传播到没有新增绑定为止。

令 T 为沿这些绑定到达的、在扫描范围内具有函数体的不同目标集合。令 G 为解析缺口集合。每个调用点按下列顺序判定，前两行不允许通过。

| 条件 | 结果 | 规则 |
| --- | --- | --- |
| G 非空或 T 为空 | unknown，失败 | CALLBACK_UNKNOWN |
| G 为空且 T 的大小大于 1 | ambiguous，失败 | CALLBACK_AMBIGUOUS |
| G 为空且 T 恰有一个元素 | resolved，通过 | 生成指向唯一目标的调用边 |

缺口的定义包括没有赋值来源、显式 nil、来源表达式无法还原、目标没有扫描范围内的函数体、无法按变量绑定的间接调用表达式，以及沿别名最终没有任何具体实现。即使某个分支找到了目标，其他分支存在缺口仍然失败。多个位置绑定同一实现只计一个目标。同一槽位的同类错误聚合为一条违规，完整调用点见 `report.json` 的 `callbacks`，其中 `gaps` 给出缺口原因，`targets` 和 `bindings` 给出已知目标和来源行号。

例如 `members.Store.registerWithToken.reserve` 经过函数参数传递，最终连接到 `initProvision` 内的 `h.Members.Reserve`。检查器还可以从 `app.Modules.Containers.Dispatch` 定位 worker 在 `app.Run` 中装配的实现。

`bind` 和 `register` 关联定义与装配位置，不产生调用。单目标生成 `callback`，其他已知目标生成 `candidate`。可达性检查遍历所有已知同步目标。显式 go 启动的目标单独处理。项目内 `platform.Database.Transaction(func ...)` 的匿名事务体归入当前函数，具名事务回调按调用点分别连接。

分析合并不同实例与分支，不按运行时路径消除显式 nil。外部库函数体、反射调用、缺少 Go 类型信息的表达式可能超出提取范围。`functions[].unresolved` 包含未映射到项目内方法的选择器调用（含标准库），与已识别的动态回调槽位计数分开。新增模式用 [回调测试](../scripts/archcheck/test_callbacks.py) 定义正反例。
