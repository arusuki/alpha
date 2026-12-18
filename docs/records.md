# 扫描计划与记录

## 浏览在线文件

每个节点只启动一个只读运维容器 `project-alpha-ops`，节点上的管理员共用它。打开**存储 → 空间用量 → 浏览在线文件**，首次点击**启动节点运维容器**。启动时一次挂入当前可用的业务容器。后续打开或切换业务容器只改变浏览目录，无需先扫盘。从扫描记录的容器详情进入时按完整 ID 定位，避免误入同名替代容器。

worker 使用本机 `unix:///var/run/docker.sock`。节点需预先准备 `python:3.12-slim-bookworm`，可用 worker 环境变量 `PROJECT_ALPHA_WORKSPACE_IMAGE` 指定其他可信的本地 glibc 镜像，需含 `/bin/sh`、`/bin/sleep` 并能运行项目二进制。启动时不拉取镜像。

- `/mnt/<容器名>/rootfs` 展示 Docker 的 `MergedDir`，含镜像层。各业务容器的 `/workspace`、`/home`、`/data` 按实际存在的 bind 或 volume 分别映射到同名子目录。各来源独立查看，不叠加统计。只发现上述本机 Docker 引擎中的运行中容器，排除运维和扫描辅助容器。没有可用挂载的容器不可选。
- 点击**复制进入 /mnt 的命令**后在节点终端执行，可直接查看所有别名；也可以复制当前目录的进入命令。业务目录只读，容器内的 `/tmp` 由所有使用者共享。运维容器禁用网络，限制为 0.25 CPU、128 MiB 内存。收起窗口不会关闭容器，启动 15 分钟后自动移除。
- 页面打开时核对挂载，浏览期间约每分钟复核，也可点击**检查挂载**。容器增删、重启、改名或来源改变后，点击**更新节点挂载**并确认重建。重建和**结束节点会话**都会断开共用终端并清空临时文件，不影响业务容器。仅变更文件内容不需要重建。
- 文件列表每页 100 项，页面可见时约每 20 秒刷新，也可手动刷新。占比按当前目录的已分配空间计算，后台遍历子树，每 256 项等待一次 50 毫秒节拍。只保留一层、最多 4095 个子项，未列项合并显示。单次统计限时 2 分钟，超时可进入较小目录重试。
- **低频同步占比**默认开启。在同一目录停留时首次自动计算，之后约每 5 分钟重算。每个节点同时只执行一次在线目录统计。收起窗口或切到后台不会安排新统计。已开始的统计可随运维容器结束。结果仅供当前会话使用，整机归属和独占、共享统计仍见[空间计算](accounting.md)。

## 自动扫盘与记录保留

管理员在**节点目录**点击**批量设置扫盘计划**，选择 worker。默认全选。批量保存只改计划和保留数量。失败节点可单独重试，离线节点和新节点需重新设置。单台配置见节点的**扫描配置**。

| 模式 | 触发时间 |
| --- | --- |
| `off` | 仅手动启动 |
| `interval` | 上次全盘任务结束后 5 至 10080 分钟。没有记录时立即开始 |
| `calendar` | 按星期、IANA 时区和最多 24 个 `HH:MM` 时刻执行。离线或整分钟都忙时跳过，不补跑。夏令时缺失的分钟跳过，重复的分钟各执行一次 |

每台 worker 同时只运行一个扫描。总控断开后计划继续执行。

**保留数量在关闭自动扫描后仍生效。** 设为 0 才停止清理。设为 N 时，节点空闲后按创建时间保留最近 N 条已结束的全盘记录，包括手动、失败和取消的任务。过期记录连同目录任务和结果文件一起删除，源文件保留。

## 计划 API

写入需要管理员权限和 CSRF。通过 `GET /api/cluster/nodes/:id/api/settings` 读取配置，`PUT` 时带上当前 `revision`。`GET /api/cluster/nodes/:id/api/state` 返回计划摘要和历史边界。

批量请求 `POST /api/cluster/scan-schedule` 接收 `node_ids` 和 `schedule`。计划含 `schedule_mode`、`interval_minutes`、`schedule_times`、`schedule_weekdays`、`schedule_timezone` 和 `retain_records`。星期日为 0。

总控先校验全部目标，再逐台合并当前配置。`results` 包含 `id`、`name`、`ok` 和失败时的 `error`。版本冲突只使该节点失败，其他节点的成功结果保留。

## Web 接口

以下路径经[节点代理](cluster.md#访问权限)访问。读取需登录。写入需管理员、JSON 请求体和 `X-CSRF-Token`。分页默认 `offset=0`、`limit=30`，最多 50 条。

| 接口 | 参数及结果 |
|---|---|
| `GET /api/jobs/workspace` | 仅管理员。当前业务容器和节点共享会话 |
| `POST /api/jobs/workspace` | 仅管理员。`action=open` 启动或复用节点容器。`list` 和 `measure` 传 `session`、业务容器完整 ID `container`、`source` 序号、相对路径 `path` 与 `offset`。`sync` 和 `close` 传当前 `session`。挂载无变化时 `sync` 复用原容器 |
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

查询只读已提交的版本。网页通过已有的任务状态轮询检查版本，版本变化后用 `view` 重读当前层。管理员点击灰块或**刷新此目录**，可在原记录中更新已有物理目录。版本冲突返回 409，先重读记录再决定是否重试。

`depth` 限制保存的明细层数，范围 1 至 32，接口默认 1，网页默认 3。扫描仍遍历整个目标子树。`directory_analyses` 保存后缀、最大文件、mtime 和观察时间。新探索会使相交的旧统计失效。

扫描中仅更新任务进度，容量图保持上次结果。完成后在同一事务提交变更目录、祖先汇总、版本和任务状态。中断或失败不会留下半次扫描的结果。未扫描路径沿用原观察值。`updated_at` 和 `scan.last_incremental` 标明更新时间和范围。

常规模式下，管理员跟随最新扫描结果时可以勾选**每 5 分钟同步此目录**。默认关闭。页面可见、目录仍打开且节点没有扫描任务时才会发起刷新。离开目录或关闭详情会停止后续同步，已开始的扫描可手动停止。无人浏览时的定期更新由节点扫描计划负责。
