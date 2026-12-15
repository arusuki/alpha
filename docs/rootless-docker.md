# 部署 rootless Docker

管理服务在宿主机上用专用账号 `docker-rootless` 启动独立的 dockerd。**持有业务 socket 的容器能管理该引擎中的全部资源。管理 socket 则授予宿主机管理权限。** 只给可信账号开放管理接口。

## 部署

宿主机需要 systemd、rootful Docker Engine、用户 D-Bus 和 [Docker rootless 依赖](https://docs.docker.com/engine/security/rootless/)。热挂载要求 x86_64 或 aarch64、Linux 5.6 以上。专用家目录不能放在 NFS 上。

[Compose 服务](../deploy/services.yaml)使用 privileged 和宿主机 PID、user、cgroup 命名空间。`ROOTLESS_DOCKER_GID` 填宿主机授权组的数字 GID，默认 0。以下 Ubuntu 示例假设已配置 Docker 软件源且当前主组有管理权限。

```bash
sudo apt-get install uidmap dbus-user-session slirp4netns iptables docker-ce-rootless-extras

go build -o bin/rootless-docker ./cmd/rootless-docker
./bin/rootless-docker --help

# 只启动这个服务，不启动同一文件中的 Tetragon / DRAM 服务。
ROOTLESS_DOCKER_GID=$(id -g) docker compose -f deploy/services.yaml up -d --build rootless-docker
./bin/rootless-docker status
```

也可以只在宿主机前台运行管理服务。每台机器只能运行一个实例。

```bash
sudo ./bin/rootless-docker daemon --socket-gid "$(id -g)"
# Ctrl-C / SIGTERM 停止管理服务和 dockerd。
```

首次启动创建无登录 shell 的专用用户，检查家目录、组和 65536 个 subordinate UID/GID，生成用户服务并启用 linger。已有账号和数据保留。管理 socket 为 `0660 root:<GID>`。

## client

将业务 socket 挂到本机容器。目标无需 privileged 或重启。不能启用 userns-remap。只读根目录须预先准备目标文件或改用可写路径。

```bash
./bin/rootless-docker add my-container --socket-path /run/rootless-docker.sock
./bin/rootless-docker list
```

在目标容器中验证。非 root 进程需匹配 socket 的 GID。

```bash
DOCKER_HOST=unix:///run/rootless-docker.sock docker info
```

在宿主机上查询服务，按需撤销挂载。

```bash
./bin/rootless-docker status
./bin/rootless-docker logs
./bin/rootless-docker docker ps -a
./bin/rootless-docker remove my-container --socket-path /run/rootless-docker.sock
```

`add` 和 `remove` 默认路径为 `/var/run/docker.sock`。`--host` 可选本机其他 rootful Docker Unix socket。管理客户端若在可信管理容器中运行，挂载管理 socket 所在目录并设置 `ROOTLESS_CONTROL_SOCKET`。不要把该目录暴露给业务容器。

## 生命周期与挂载恢复

关联键为 Docker endpoint、完整容器 ID 和目标路径。热挂载不出现在 `docker inspect` 的 `Mounts` 中。用 `list` 查看错误，修复后重新 `add`。同名重建须重新关联。

- 停止或暂停的容器等启动或恢复事件后挂载。Docker 事件重连、管理服务重启和代理变更时重新核对。
- `remove` 校验容器、命名空间、socket 和挂载身份，只卸载记录的挂载。已有连接仍可用，停止 dockerd 才会断开。
- 正常停止管理服务时先卸载，再停 dockerd，保留数据和关联。异常退出时 supervisor 因控制连接断开而停止 dockerd。重启管理服务会清理残留 socket 并恢复关联。

Compose 给正常退出留 120 秒。手动停止后用户服务不会自行启动。

```bash
docker compose -f deploy/services.yaml stop rootless-docker
docker compose -f deploy/services.yaml start rootless-docker
```

## 容器创建来源审计

业务代理 `/run/rootless-docker/docker.sock` 和管理接口记录成功的 `POST /containers/create`。代理用 `SO_PEERCRED` 和宿主机 `/proc` 核对 PID、UID、启动时间与来源容器。记录位于 `/var/lib/rootless-docker/origins/<完整容器ID>.json`，仅 root 可读写。

仅管理 socket 提供 `GET /_rootless/origins?container_id=<完整ID>`。参数可重复，每批最多 128 个 ID。缺少记录或绕过代理时来源未知。**若容器已创建但审计写入失败，先核对返回的容器 ID 和审计目录，不要直接重试创建。**

[GPU](gpu.md)和[磁盘](accounting.md)按来源容器的登记归属识别成员，手动关联优先。磁盘读取使用当前归属，GPU 历史保留采样时归属。两个引擎按 inode 去重。rootless 资源不可读时扫描失败。`--include-docker-root` 包含两个数据根，不能把它们当作普通 Host 目录清理。

## registry 代理

Docker Engine 23.0 以上可配置镜像拉取和推送代理。保存前运行 `dockerd --validate`，失败保留原配置。未指定字段不变。`--clear` 清除代理。

```bash
./bin/rootless-docker proxy --http-proxy http://192.168.1.10:7890 \
  --https-proxy http://192.168.1.10:7890 --no-proxy localhost,127.0.0.1,.internal
./bin/rootless-docker proxy                    # 隐藏 URL 认证信息
./bin/rootless-docker proxy --http-proxy ''    # 只清除 HTTP 代理
./bin/rootless-docker proxy --clear
```

**`--allow-host-loopback` 开放全部宿主机 IPv4 回环服务。** slirp4netns 用 `10.0.2.2` 访问宿主机，`127.0.0.1` 指向引擎自身。仅监听 `::1` 的服务不适用。下例第二条命令撤销设置。

```bash
./bin/rootless-docker proxy --allow-host-loopback \
  --http-proxy http://10.0.2.2:13099 --https-proxy http://10.0.2.2:13099
./bin/rootless-docker proxy --clear --disable-host-loopback
```

## 数据与权限

专用用户家目录默认 `/home/docker-rootless`，已有用户以 passwd 为准。

| 位置 | 用途 |
| --- | --- |
| `~/.docker-rootless/data/` | 镜像、容器、卷及独立 containerd 数据 |
| `~/.docker-rootless/config/daemon.json` | Docker 配置及代理 |
| `~/.docker-rootless/config/rootlesskit.json` | 回环访问设置 |
| `~/.docker-rootless/run/` | 业务 socket、PID、RootlessKit 和 exec-root |
| `~/.docker-rootless/log/dockerd.log` | dockerd 标准输出和错误 |
| `~/.docker-rootless/client/`、`cache/`、`tmp/` | 专用 CLI 配置、缓存和临时文件 |
| `~/.docker-rootless/launch.sh` | 降权后的启动脚本 |
| `~/.config/systemd/user/docker-rootless.service` | 受管理 daemon 生命周期约束的用户服务 |
| `/run/rootless-docker/` | root 所有的控制 socket 和锁。lease socket 仅专用用户可连接 |
| `/usr/local/libexec/rootless-docker/supervisor` | root 所有的生命周期监督程序。启动前校验专用用户可执行 |
| `/var/lib/rootless-docker/bindings.json` | root 所有、权限 0600 的关联及挂载身份记录 |

保持 `data-root`、`exec-root`、`pidfile`、`hosts`、`rootless` 和 `group` 的隔离配置，不指定外部 containerd。记录损坏时保留原件，按错误恢复。修改 `daemon.json` 后运行 `rootless-docker restart`。

## 验证

在 Linux 上执行。挂载测试使用独立的用户和挂载命名空间。

```bash
go test -race ./internal/rootless ./cmd/rootless-docker
ROOTLESS_INTEGRATION=1 go test ./internal/rootless -run '^TestInstalledConfigValidators$' -v

go test -c -o /tmp/project-alpha-rootless.test ./internal/rootless
ROOTLESS_MOUNT_INTEGRATION=1 unshare --user --map-root-user --mount --fork \
  /tmp/project-alpha-rootless.test -test.run '^TestRealSocketMounts$' -test.v
```

隔离容器测试要求已有 `alpine:latest`。

```bash
CGO_ENABLED=0 go test -c -o /tmp/project-alpha-rootless-static.test ./internal/rootless
ROOTLESS_TEST_BINARY=/tmp/project-alpha-rootless-static.test python3 tests/test_rootless_isolated.py
```

`tests/test_rootless_compose.py` 会实际启停服务并发送 SIGKILL。只在空闲测试机上运行。准备镜像和已有 rootless 服务，设置 `ROOTLESS_ORIGINAL_BINARY`、`ROOTLESS_CLIENT_BINARY` 和 `ROOTLESS_HOST_INTEGRATION=1`。

运行中的管理服务也可用 `docker:28-cli` 验证。`cleanup` 只删除带测试标签的容器及其匿名卷。

```bash
./bin/rootless-docker test up
./bin/rootless-docker test check
./bin/rootless-docker test exec
./bin/rootless-docker test cleanup
```
