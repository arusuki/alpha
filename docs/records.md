# 扫描计划与记录

## 自动扫盘与记录保留

管理员在**节点目录**点击**批量设置扫盘计划**，选择 worker。默认全选。批量保存只改计划、保留数量和自动分析开关。失败节点可单独重试，离线节点和新节点需重新设置。单台配置见节点的**扫描配置**。

| 模式 | 触发时间 |
| --- | --- |
| `off` | 仅手动启动 |
| `interval` | 上次全盘任务结束后 5 至 10080 分钟。没有记录时立即开始 |
| `calendar` | 按星期、IANA 时区和最多 24 个 `HH:MM` 时刻执行。离线或整分钟都忙时跳过，不补跑。夏令时缺失的分钟跳过，重复的分钟各执行一次 |

每台 worker 同时只运行一个扫描。总控断开后计划继续执行。

**保留数量在关闭自动扫描后仍生效。** 设为 0 才停止清理。设为 N 时，节点空闲后按创建时间保留最近 N 条已结束的全盘记录，包括手动、失败和取消的任务。过期记录连同目录任务和结果文件一起删除，源文件保留。

自动分析默认关闭。先配置 [Agent](agent.md)。启用后，成功的自动全盘扫描进入 worker 队列。待分析和分析中的记录暂不清理。总控恢复连接后继续处理。分析失败可手动重试，删除磁盘文件仍须管理员确认。

## 计划 API

写入需要管理员权限和 CSRF。通过 `GET /api/cluster/nodes/:id/api/settings` 读取配置，`PUT` 时带上当前 `revision`。`GET /api/cluster/nodes/:id/api/state` 返回计划摘要和历史边界。

批量请求 `POST /api/cluster/scan-schedule` 接收 `node_ids` 和 `schedule`。计划含 `schedule_mode`、`interval_minutes`、`schedule_times`、`schedule_weekdays`、`schedule_timezone`、`retain_records` 和 `auto_agent_analyze`。星期日为 0。

总控先校验全部目标，再逐台合并当前配置。`results` 包含 `id`、`name`、`ok` 和失败时的 `error`。版本冲突只使该节点失败，其他节点的成功结果保留。

## Web 接口

以下路径经[节点代理](cluster.md#访问权限)访问。读取需登录。写入需管理员、JSON 请求体和 `X-CSRF-Token`。分页默认 `offset=0`、`limit=30`，最多 50 条。

| 接口 | 参数及结果 |
|---|---|
| `GET /api/jobs/:id/view?path=/srv/data` | 服务端计算的全局用量、来源摘要和当前目录一层明细。省略 path 时打开扫描根 |
| `GET /api/jobs/:id/snapshot` | 当前已提交的完整记录，含 `revision` |
| `GET /api/jobs/:id/changes?revision=N` | N 之后的目录替换、祖先统计与元数据 |
| `GET /api/jobs/:id/events?revision=N` | 同一差量结果的 SSE 推送。`view=1` 时仅通知最新版本 |
| `GET /api/jobs/:id/overview` | 全盘摘要、设备和容器用量、完整性 |
| `GET /api/jobs/:id/containers` | `query`、`sort_by`、`offset`、`limit`。默认按 exclusive 排序 |
| `GET /api/jobs/:id/owners` | `offset`、`limit`。用户去重用量与跨用户共享 |
| `GET /api/jobs/:id/container?container=ID_OR_NAME` | 容器详情与物理目录来源 |
| `GET /api/jobs/:id/directory?path=/srv/data` | `path`、`offset`、`limit`。目录明细和已保存的文件统计 |
| `POST /api/jobs/:id/expand` | `{ "path": "/srv/data", "revision": 0, "depth": 8 }`。返回 202 和目录任务 |

## 目录探索

查询只读已提交的版本。网页用 `view` 取当前层，收到 SSE 通知后重读。**继续分析**在原记录中更新已有物理目录。版本冲突返回 409，先重读记录再决定是否重试。

`depth` 限制保存的明细层数，范围 1 至 32，接口默认 1，网页默认 3。扫描仍遍历整个目标子树。`directory_analyses` 保存后缀、最大文件、mtime 和观察时间。新探索会使相交的旧统计失效。

变更目录、祖先汇总和版本在同一事务提交。中断时保留已提交的结果。未扫描路径沿用原观察值。`updated_at` 和 `scan.last_incremental` 标明更新时间和范围。

## Agent 接入

网页和 Agent 共用 `storage.Service` 的 `Query` 和 `Explore`。`scan_directory` 产生的结果双方可见。`host_roots`、`host_directory` 和 `host_nodes` 只处理显式配置的 Host 根，按[空间归属](accounting.md#空间归属)判断路径。

`host_coverage` 按 `roots` 和已列路径 `paths` 的并集只读对账。`host_allocated = covered_allocated + docker_allocated + remaining_allocated`。剩余项分为可列路径 `unlisted`、目录自身与折叠项 `folded` 和其他差额 `residual`。分页不改变合计。
