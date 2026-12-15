# 生成空间报告与清理文件

管理员在总控的 **Agent 设置** 中配置模型。模型服务会收到问题、路径和统计结果。分析工具只读文件元数据，可在原扫描记录中补充目录明细。**模型不能删除文件。**

## 生成报告

1. 在节点的**空间用量**中选择已完成的扫描，可以用历史记录。选 Host 或容器报告。版本冲突时刷新，核对记录后重试。
2. 设置最大并行 Agent 数，范围 1 至 16，默认 3。点击生成。关闭窗口后任务继续，点击停止才会取消。
3. 在**完整报告**查看结果或导出 Markdown。分组失败时点击**重试失败 Agent**。每组只恢复最近一次失败的请求，已完成的组保留。追问使用同一记录的最新已提交版本。

每个节点同时只能运行一个分析会话或清理任务。分析最长 2 小时，单次目录细查最多 10 分钟。只有创建者能查看会话。源扫描删除后仍可读报告，继续分析或清理需重新扫描并生成报告。

[自动扫盘](records.md#自动扫盘与记录保留)成功后可依次生成 Host 和容器报告，每份最多并行 4 组。报告归最后保存计划的管理员所有。自动分析会提取条目，删除仍需人工确认。

## 解读报告

| 范围 | 分组和核对方式 |
| --- | --- |
| 容器 | 按独占实际占用降序，每 4 个容器一组。发布前核对物理路径、容器路径和字节数。共享路径只列一次，分类冲突归入**存在争议** |
| Host | 按显式配置的扫描根分组。只列整棵子树都能确认属于 Host 的路径。Docker 管理目录单列。混合目录继续下钻，无法核实的原因见 `host_only_blocker` |

Host 报告按路径并集对账。每组对至少 256 MiB 的漏项复核一次，最多反馈 12 项。总量、已覆盖、Docker 管理空间和剩余量按[扫描记录](records.md#agent-接入)计算。

四类建议为**可立即删除**、**存在争议**、**必须保留**、**放错位置**。最后一类建议迁移。报告无法判断进程是否仍依赖文件，也不能凭修改时间证明文件可以删除。硬链接的[实际占用](accounting.md)不等于删除后释放的容量。

## 诊断清理

**删除无法撤销。停止任务或执行失败时，部分文件可能已经删除。** 先核对备份和正在使用这些文件的任务。

1. 在**存储**的**诊断清理**中选择自己的完整报告，点击**读取条目**。同一报告复用清理记录。
2. 核对物理路径、分类和处理条件。每批勾选 1 至 100 项，不能同时选择父子目录。
3. 点击**删除所选**，输入目标 worker 系统服务账号的 sudo 密码并确认。服务端只接受已保存的条目 ID。每批单独验证，密码不进入日志、审计、模型或持久存储。
4. 逐项核对结果。离开页面不会停止删除。断线或重启后未确认的项标为待核对，不会自动重试。重新扫描才能看到最新用量。

删除清理记录只清除处理状态，保留报告和磁盘文件。任务运行时不能删除记录。

### 清理被拒绝时

- **权限**。worker 普通账号需要通过 sudo 运行 `cleanup-helper`。检查 [worker 单元](../deploy/project-alpha-worker.service)的 `NoNewPrivileges=false`。总控可以保留 `NoNewPrivileges=true`。
- **路径**。系统目录、平台数据及其祖先、排除项、挂载点及其祖先、Docker 数据根和可写层根受保护。`openat2` 阻止符号链接跳转和跨挂载递归。
- **Host**。worker 在存储锁内复核整棵子树、Docker socket、daemon 身份、物理数据根、所有容器的可写层和挂载，包括已停止容器。只有历史和当前都认定为分区入口的绑定才按访问引用处理。入口本身仍受保护。
- **容器可写层**。容器须运行、可写且未暂停。检查本机 `/var/run/docker.sock`、完整 ID、UpperDir、挂载、Python 3、ctypes 和内核 `openat2` 支持。程序通过 `docker exec` 在容器内清理，不直接改宿主机的 merged 或 diff。映射不唯一或预检失败时整批拒绝。

清理保留所选目录及其权限，移除其中的普通文件、符号链接和 FIFO。socket、字符设备及其祖先会保留。遇到块设备或未知类型时中止。**已清理**仍可能有跳过项，查看结果说明。

## HTTP 接口

所有接口要求管理员会话。写入时使用 JSON。把 `GET /api/session` 返回的 `csrf` 值放入 `X-CSRF-Token` 请求头。`settings` 直接访问总控，其余路径加前缀 `/api/cluster/nodes/<id>`。

| 接口 | 请求与结果 |
|---|---|
| `GET /api/agent/settings` | 配置及版本，Key 仅返回 `has_api_key` |
| `PUT /api/agent/settings` | `{revision, value}`。value 包含 `provider`（`openai` 或 `opencode`）、`protocol`、`endpoint`、`model`、`api_key`、`clear_api_key`、`timeout_seconds`、`reasoning_summary` |
| `GET /api/agent/sessions` | 当前账号的 Host、容器、自定义分析各最近 50 个，包含 `report_scope` 供历史分区 |
| `GET /api/agent/cleanup-reports` | 自己的全部完整报告、`report_scope` 及对应清理记录 |
| `POST /api/agent/cleanups` | `{report_id}`。读取已验证条目并返回 `{cleanup, entries}`，状态码 201。已有记录复用 |
| `GET /api/agent/cleanups/:id` | `{cleanup, entries}`。清理状态、源扫描及逐项结果 |
| `DELETE /api/agent/cleanups/:id` | 删除本人已结束的清理记录及条目处理状态。保留原始报告与磁盘内容，运行中返回 409 |
| `POST /api/agent/cleanups/:id/delete` | `{entry_ids:[...], sudo_password:"本次 sudo 密码"}`。用户确认后提交 1–100 个条目 ID，返回 202，后台删除。不接受客户端提供的路径 |
| `POST /api/agent/cleanups/:id/cancel` | `{}`。停止本人正在执行的删除 |
| `POST /api/agent/reports` | `{snapshot_id, revision, concurrency, scope}`。`scope` 为必填的 `host` 或 `container`，concurrency 为 1–16 的整数。从所选已完成扫描生成对应报告，返回 202。版本不匹配返回 409 |
| `POST /api/agent/sessions` | `{message}`。新建分析，返回 202 |
| `GET /api/agent/sessions/:id?after=0` | 状态、扫描进度及消息。最多 200 条，返回 `next_after`、`has_more` |
| `GET /api/agent/sessions/:id/events?after=0` | SSE 实时事件。`session` 事件携带与查询接口相同的结构，支持 `Last-Event-ID` 续传 |
| `POST /api/agent/sessions/:id/messages` | `{message}`。继续提问 |
| `POST /api/agent/sessions/:id/retry` | `{requests:[{group_id, request_id}, ...]}`。按原并行上限重试各组最近失败的请求。整批有效返回 202，过期、已完成或有分析运行返回 409 |
| `POST /api/agent/sessions/:id/cancel` | `{}`。停止模型请求及本轮扫描 |

`reports` 复用所选记录。`POST /api/agent/sessions` 会新扫宿主机 `/`，启用 Docker 自动发现时还会扫描容器资源。

### 模型连接

`provider` 可选 `openai` 或 `opencode`。只有后者发送 `x-opencode-session`。`protocol` 可选 `completions` 或 `responses`，均要求 SSE。`endpoint` 可填基础地址或完整接口地址。`reasoning_summary` 默认关闭，只用于 Responses。缺少结束事件、输出截断或工具调用无效时不会发布完整报告。

API Key 留空保留，`clear_api_key:true` 清除。备份总控数据库时保留 `agent-api-key.key`。[运维助理](assistant.md)共用模型连接。

### 会话事件

`report_plan` 保存范围、并发上限和分组。用 `group_id` 关联 `group_state`、`group_status`、模型、工具和 `group_report` 事件。追问带最近 24 条对话消息。各组独立保存工具上下文。

SSE 连接最长 25 秒，断开后按游标续传。查询最多返回 200 条，按 `has_more` 和 `next_after` 翻页。停止后已收到的内容会标为未完成。

## 模型工具

| 工具 | 参数 | 用途 |
|---|---|---|
| `get_overview` | `{}` | 摘要、主机名、已扫描根目录、Docker 发现状态、设备对账及完整性 |
| `list_containers` | `query, sort_by, offset, limit` | 容器排行。支持 `exclusive`、`writable`、`docker_logical` 排序 |
| `list_owners` | `offset, limit` | 用户去重用量与跨用户共享 |
| `get_container` | `container` | 按完整 ID 或精确名称查询存储来源 |
| `get_directory` | `path, offset, limit` | 查询已保存的目录明细 |
| `get_host_directory` | `path, offset, limit` | 查询未关联容器的 Host 目录明细及整棵子树是否仅属 Host |
| `scan_directory` | `path, depth` | 在原记录上增量探索。执行端读取最新版本，depth 为 1–32 层 |

分页最多 50 项。探索只接受记录中已有的物理绝对路径，排除平台数据、虚拟文件系统和 Docker merged 视图。细查返回最大的 40 个文件、扩展名和 90 天、180 天的修改时间分布。`analysis_observed_at` 记录观察时间。
