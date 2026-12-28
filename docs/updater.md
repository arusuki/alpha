# 升级测试环境

`alpha-updater` 只更新运行命令的本机，支持 Linux amd64 和 arm64。完整更新会安装程序、同步 worker 上已部署的服务容器并原地升级数据库。无需另跑 `--database-only`。

**安装目录已有 `.alpha-update-pending` 时，请保持停服，先[核对恢复记录](#原地升级与故障恢复)。**

## 获取与使用

从[发布包](operations.md#安装发布包)取 `bin/alpha-updater`，或按[构建说明](development.md#构建版本)编译。用能写入数据目录、程序目录和外置 updater 目录的账号运行。更新器不会调用 sudo。

| 角色 | 更新的程序，均含 `alpha-updater` | 数据目录示例 |
| --- | --- | --- |
| control | `project-alpha` | `/var/lib/project-alpha-control` |
| worker | `project-alpha`、`rootless-docker`、`alpha-interconnect-helper` | `/var/lib/project-alpha-worker` |
| registry | `project-alpha` | `/var/lib/project-alpha-registry` |
| share-node | `project-alpha-jump` | 无数据库，须指定 `--role share-node` |

### 在命令行更新

1. 先查计划。`--check` 可在主程序运行时执行。

```bash
./bin/alpha-updater --data-dir /var/lib/project-alpha-worker \
	--bin-dir /opt/project-alpha/bin --check
```

2. 核对角色、目标版本和可用空间。服务启动和目标 updater 在升级数据库前核对服务角色、更新配置、重试及投递记录。格式不支持时会报错并保留原库，请按提示使用新数据目录。留出下载包、解压文件和完整数据库备份所需的空间。`--data-dir` 默认读取 `PROJECT_ALPHA_DATA_DIR`，否则用 `data`。`--bin-dir` 默认指向更新器所在目录。从临时目录运行时须指定实际安装目录。目标文件不能是符号链接。
3. 停止主程序、共用安装目录的其他服务和占用数据目录的任务。确认它们释放 `service.lock`。由更新器处理服务容器。
4. 去掉 `--check` 执行安装。成功后按原配置启动主程序，核对 `project-alpha --version` 和节点状态。worker 还需在**更新设置**中确认运维容器就绪和更新完成。

```bash
./bin/alpha-updater --data-dir /var/lib/project-alpha-worker \
	--bin-dir /opt/project-alpha/bin
```

### 更新分享节点

不要设置 `--data-dir` 或 `PROJECT_ALPHA_DATA_DIR`。默认安装路径为 `/usr/local/libexec`。安装保留账号、公钥、sshd 和代理配置。

```bash
./bin/alpha-updater --role share-node --check
# 停止 project-alpha-share-node.service 后运行
./bin/alpha-updater --role share-node
```

### 只同步服务容器

仅适用于 worker。停主程序后指定已安装的 tag。预发布版本加 `--prerelease`。

```bash
./bin/alpha-updater --data-dir /var/lib/project-alpha-worker \
	--bin-dir /opt/project-alpha/bin --services-only --tag "$tag"
```

`--services-only` 保留程序和数据库。完整更新遇到同版本也会核对容器。服务未部署或镜像 ID 与配置都相同时跳过。运行中的服务重建后恢复运行，原先停止的保持停止。更新器不动业务容器、卷和挂载记录。

worker 需要 Docker CLI、Compose v2、本机 socket 和原 Compose 配置及环境文件的读取权限。重复标签、非 Compose 部署、权限不足或准备期间配置变化都会中止更新。

完整更新和仅同步服务容器都会通过 worker 容器设置中的 Docker Unix socket 检查只读运维镜像，默认使用 `python:3.12-slim-bookworm`。命令行更新时，确保 `PROJECT_ALPHA_WORKSPACE_IMAGE` 与 worker 服务的设置一致。本机已有镜像会直接复用，缺失时由 Docker daemon 拉取。离线节点可提前导入镜像。网页更新在停服前准备镜像，停服安装前复核 Docker 端点、镜像引用和 ID。准备完成后更改端点需要重新准备。切换端点后，worker 关闭旧采集会话、清空目录与用量缓存并在新端点重建运维容器。

安装后，worker 确认 `project-alpha-ops` 正在运行、归属和挂载匹配且索引连接已经建立，才报告更新完成。CLI 安装后需先按原配置启动 worker。验收进度和结果以 `update-result.json` 为准，`update-services.json` 只记录服务安装进度，防止重复安装。启动检查失败时，查看**更新设置**和 `update.log`。worker 保持在线并重试运维容器，已提交的数据库升级会保留。

更新器使用节点配置的 Docker socket，按 `deploy/updater-services.json` 拉取 Tetragon，用包内程序构建 DRAM 和 rootless Docker 镜像。拉取使用 Docker daemon 的代理。验收检查管理 socket 的 `status` 和 `bindings`。参见[节点服务](node-services.md#更新与数据库)。

## Release 选择与校验

默认取 `arusuki/alpha` 最新正式版。`--repo owner/repo` 切换仓库，`--prerelease` 纳入预发布，`--tag` 指定版本。更新器拒绝降级、早于 `v0.3.1` 或达到 1.0 的版本，以及没有发布版本号的本机主程序。

本机 updater 用 `SHA256SUMS` 校验压缩包，再核对包内 updater 的版本和引导协议。目标 updater 从同一份包读取服务清单，检查架构、程序版本和所需文件。旧 updater 不支持引导时，先停主程序，将已校验包中的 `bin/alpha-updater` 安装到配置路径，再由它发起更新。

## 按 tag 保留最近 3 次数据库更新

运行 `alpha-updater --help` 查看目标数据库版本。对照构建生成的 [upgrade_history.json](../internal/platform/upgrade_history.json) 检查范围。最早可升级的版本是窗口内第一次更新的**输入版本**。

按 Git tag 对应提交的 `DatabaseVersion` 计数。同一 tag 下的多步迁移算一次。数据库没变的 tag 和未打 tag 的提交不占名额。未发布迁移也保留已有数据。超出窗口时，更新器报错退出，保留程序和数据库。先用仍支持该库的中间发布版逐段升级。

改库时同步修改初始化 schema、`DatabaseVersion` 和 `internal/platform/upgrade_history.go`。用完整 Git 历史和 tags 运行 `go generate ./internal/platform`。窗口前移后移除低于 `base_schema` 的旧迁移、升级测试和专用样本，保留越界拒绝测试。两个升级入口共用迁移链。

总控和 worker 需一并更新以匹配在线存储协议。升级时原地保留旧数据，历史设置、任务、快照和目录节点分别归档到 `archived_scan_settings`、`archived_scan_jobs`、`archived_snapshot_records` 和 `archived_snapshot_nodes`。旧目录变更和文件分析保存在 `migration_archive` 中。`results/` 下的历史文件保持原样。在线页面不使用这些数据。

已手动安装匹配的程序且只需升级数据库时，停服后运行以下命令。它使用本地 updater，校验角色并取得服务锁。需要迁移时先备份。此模式不联网，不检查容器，也不替换程序。

```bash
./bin/alpha-updater --database-only --data-dir /var/lib/project-alpha-worker
```

## 原地升级与故障恢复

安装时，更新器取得安装锁和服务锁，复核暂存文件及本机版本。SQLite `VACUUM INTO` 将已提交的 WAL 数据一并写入 `platform.sqlite3.backup-<时间>`。旧程序保存在 `.alpha-backup-*`。外置 updater 在所在文件系统单独备份和替换。

总控升级前的数据库备份可能仍含明文节点令牌，须限制读取权限。SQLite 备份不含密钥。备份已加密的节点数据时，另存同一数据目录的 `cluster-nodes.key`。恢复时将配套的原密钥放回，权限设为 `0600`。迁移失败后保留已生成的密钥，重试会复用它。密钥缺失或损坏时，请从备份恢复原密钥。

安装器逐个替换文件并重建已部署的服务。目标 updater 的 `_migrate` 在同一事务内迁移、检查完整性和外键，提交前核对容器部署。失败时回滚事务。提交状态明确时，安装器尝试恢复程序和容器。它不会自动覆盖数据库。

**若安装中断或回滚失败，保留 `.alpha-update-pending` 和所有备份。** 该标记会阻止启动和再次更新。

1. 保持停服。查 `update.log`、数据库版本、恢复记录中的备份位置、`configured_updater_backup` 和 `container_plan`。
2. 若迁移已提交，保留目标程序，按 `*-after.json` 核对服务。若要整体恢复，配套恢复旧程序、外置 updater、数据库和 `*-before.json` 对应的服务。确保 WAL、SHM 与数据库一致。仅换回旧程序可能损坏新版数据。
3. 确认程序、数据库和容器版本匹配后，移走恢复记录，再启动。不要删除 Compose 标签仍引用的 `.alpha-service-deploy-*` 目录。手动运行旧 Compose 文件可能装回旧镜像。

## Web 更新设置与 GitHub webhook

### 手动更新

从节点卡片打开**更新设置**时，链接会保留目标节点。刷新、在新标签页打开或返回时请核对目标。若节点已移除，需重新选择目标才能保存或更新。

1. 管理员打开**更新设置**，选择总控、worker 或 registry。填写 updater 可执行文件的绝对路径，不附加参数。主程序须名为 `project-alpha`。
2. 保存仓库、代理和频道。各目标用同一发布仓库，可分别启用预发布和自动更新。代理只用于该机下载，留空沿用服务环境。
3. 点击**立即更新到最新版本**。页面使用已保存的值。准备期间服务继续运行。校验和镜像准备成功后才停服安装。成功后按原参数、环境和工作目录重启。

### 配置凭据

私有仓库可用有 `Contents: read` 权限的 [GitHub Token](https://docs.github.com/en/rest/releases/releases#get-the-latest-release)。总控把统一 Token 发给所有已登记的 worker 和 registry。留空保留，清除后仍会读取总控进程环境中的 `GH_TOKEN` 或 `GITHUB_TOKEN`。CLI 使用自身环境。同步失败会阻止该节点更新。

备份时一并保留 `update-settings.json` 和 `update-credentials.key`，权限均为 `0600`。GitHub Token、Webhook Secret 和下载代理的密文分别绑定角色、实例 ID 和字段。带认证信息的代理在设置页隐藏用户名和密码，原样保存可保留凭据，清空则改用环境变量。旧版更新配置无法直接载入，请使用新数据目录。能读取两个文件的账号也能解密。密钥丢失时恢复原密钥，不要覆盖密文。

### 接收发布通知

1. 为公网 registry 保存至少 32 字节的独立 Webhook Secret。让反向代理转发 `/api/webhooks/github`，用 `--allowed-host` 允许公网域名。
2. 在 GitHub 仓库的 **Settings** 中打开 **Webhooks**，点击 **Add webhook**。复制页面给出的 Payload URL，选择 `application/json`，填写相同的 Secret，订阅 **Releases** 并启用。
3. 在需要自动安装的目标上开启自动更新。默认关闭。清除 registry 的 Secret 可停用 webhook。

registry 验证[请求签名](https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries)，接受 `ping`，仅转发指定仓库的 `release/published`。总控持久保存通知后即确认接收。每台 worker 单独接收并按频道去重。确认接收不代表已安装。

### 更新失败

| 现象 | 处理 |
| --- | --- |
| registry 不可达或队列满返回 503 | 恢复后在 GitHub 的 **Recent deliveries** 重投。队列最多 128 条，按最近 256 个 delivery ID 去重 |
| GitHub 返回 403 | 先读错误和 `Retry-After`、`X-RateLimit-*`，再查仓库权限或[限流](https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api)。仅在交互终端设置 Token 不会改变服务环境 |
| 自动准备失败 | 最多尝试 3 次，间隔 1 分钟和 5 分钟。重启和同 tag 重投不重置次数。交接安装后不自动重装 |
| 版本相同但容器不同步 | 查 `update-services.json`。已尝试过的版本修复后手动重试 |
| 安装失败 | 先查恢复标记。若无标记，查看目标机器的 `update-result.json` 和 `update.log`。停主程序，用原服务账号执行页面的重试命令。另行设置令牌和代理凭据 |

总控在 `update-deliveries.json` 记录各节点投递状态。`update-retry.json` 记录重试次数和时间。节点离线时页面只保留上次读到的报告。完整更新成功后清除失败提示，历史日志保留。

## 跨版本的健康与更新约定

- 引导协议 v1 保留 `--bootstrap-protocol`、`_release`、`_release-service` 和交接信封。只有目标 updater 解析部署计划及外置 updater 数据，按目标升级窗口检查数据库。网页容器更新要求主程序和 updater 都支持交接协议 v4。下载代理只通过准备进程的环境传递，停服后的安装阶段只使用已校验的本地文件。
- 管理接口 `/api/management/v1/{health,settings,update,release}` 和 `alpha-management-v1` WebSocket 信封独立于业务协议。总控管理员通过 `/api/updates/` 操作。统一凭据入口为 `/api/updates/github-token`，下发使用 `PUT /api/management/v1/github-token`。
- `/api/worker/info` 和 `/api/registry/info` 保留身份、`protocol`、`management_protocol` 和 `version`。业务协议不匹配时节点仍可在线和更新，详情返回 409，统计标为不完整。
