# 管理节点服务

先用 [services.yaml](../deploy/services.yaml) 部署服务。管理员在节点卡片点击**管理服务**，或在 worker 打开**节点服务**。可分别启停 Tetragon、DRAM 和 rootless Docker，设置重启策略和停止等待时间。

页面显示 Docker 容器状态。采集是否可用还要检查 socket 和样本。每种服务只能有一个带对应 `project-alpha.service` 标签的容器。缺少、重复、暂停或 ID 不符时，先核对 Compose 部署。镜像、Tetragon 参数和宿主机挂载在 Compose 中修改。

## DRAM 采集参数

| 参数 | 取值 |
| --- | --- |
| 采样间隔 | 每轮结束后等待 100 至 10000000 微秒。默认 100000 微秒。AMD Rome 建议至少 100 毫秒 |
| 后端 | 默认 `amd-rome`。`auto` 检测硬件，`mock` 模拟数据。硬件失败不会切到模拟数据 |
| 参考峰值 | 0 至 1000000 GB/s。默认 0 时 Rome 自动估算，mock 不计算利用率 |

网页保存到 `/run/dram-bw/service-settings`，优先于 Compose 参数。运行中的服务会重启，停止的服务下次启动时应用。循环重启时可直接修正并保存。旧镜像不支持配置时先[重建镜像](#更新与数据库)。

## 授权与挂载

**管理 socket 权限等同宿主机管理员。** 只给可信的 worker 服务账号授权。业务容器只挂载右列的 socket。两种服务独立授权，默认都不选使用者。

| 服务 | 宿主机管理 socket | 容器默认路径 |
| --- | --- | --- |
| DRAM | `/run/dram-bw-manager/control.sock` | `/run/dram-bw/control.sock` |
| rootless Docker | `/run/rootless-docker/control.sock` | `/var/run/docker.sock` |

热挂载要求 x86_64 或 aarch64、Linux 5.6 以上、本机 rootful Docker，目标不能启用 userns-remap。管理和记录目录须归 root 所有，组和其他用户不可写。

1. 为每项服务选择成员并保存。同一容器的两个目标路径不能相同。已接管且初始化的容器按归属挂载，停止或暂停的容器等下次启动或恢复。
2. 修改路径、转交、回收、删除或解除容器管理前，先撤销旧挂载。失败记录也要处理。
3. 若请求中断，先刷新核对已完成的操作，再点**重试应用挂载**。创建成功但挂载失败时，先保存只显示一次的密码。

### DRAM 的授权与挂载

DRAM 独立于 rootless 引擎。采集 socket 权限为 `0660`，非 root 客户端须匹配 `DRAM_BW_GID`。读数是整机带宽。撤销挂载不会收回现有连接或已取得的共享内存。

命令行设置 `ROOTLESS_CONTROL_SOCKET=/run/dram-bw-manager/control.sock` 后，可用 `rootless-docker bindings` 查询。`add` 和 `remove` 要带 `--socket-path /run/dram-bw/control.sock`。挂载记录在 `/var/lib/dram-bw-manager`。

### Rootless Docker 的挂载范围

**获授权的成员共用一个引擎，能管理其中所有容器、镜像和卷。** 网页接管 endpoint、完整容器 ID 和目标路径都匹配的关联。其他命令行关联用 [rootless-docker remove](rootless-docker.md#client) 撤销。

## 启停与恢复

- 停止前先撤销网页挂载。撤销失败时中止。rootless 默认等 120 秒。保留成员选择和引擎数据。命令行挂载正常退出时卸载，关联保留。
- 启动或重启后，服务就绪时恢复挂载。worker 重启只恢复正在运行的服务。容器同名重建后不能复用旧 ID。
- Tetragon 重建 socket 后，进程监控通过原事件连接重连。自设反向代理要为停止和恢复留足等待时间。

## 更新与数据库

[更新器](updater.md#只同步服务容器)可同步已部署的服务。遇到 `未知命令：bindings` 时，核对运行中的管理镜像版本。只替换客户端无效。保留 `bindings.json` 和 worker 数据库。

手工重建会中断服务。沿用原授权组 GID、`--env-file` 和所有 `-f` 参数。确认 override 指向正确源码。仅执行需要的一行。

```bash
DRAM_BW_GID="$dram_gid" docker compose -f deploy/services.yaml up -d --build --no-deps dram-bw
ROOTLESS_DOCKER_GID="$rootless_gid" docker compose -f deploy/services.yaml up -d --build --no-deps rootless-docker
```

## 授权挂载验证

运行 `go test ./internal/containers ./internal/rootless ./internal/updater` 和 `python3 tests/test_node_services_browser.py`。真实挂载测试需 Docker 权限和本地 `alpine:latest` 镜像。

```bash
mkdir -p /tmp/alpha-dram-access
CGO_ENABLED=0 go build -o /tmp/alpha-dram-access/rootless-docker ./cmd/rootless-docker
make -C ctools/dram-bw BUILD=/tmp/alpha-dram-access LDFLAGS=-static \
  /tmp/alpha-dram-access/dram-bwd /tmp/alpha-dram-access/dram-bw-consume
DRAM_TEST_BIN_DIR=/tmp/alpha-dram-access python3 tests/test_dram_mounts_compose.py
ALPHA_UPDATER_DOCKER_TEST=1 go test ./internal/updater -run '^TestDockerContainerUpdate$' -v
```
