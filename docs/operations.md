# 安装、部署与备份

首次运行见[快速开始](README_cn.md#快速开始)。已有部署请按[升级指南](updater.md)操作。

## 安装发布包

Linux amd64 和 arm64 发布包需要 glibc 2.31 或更高版本。使用 musl 或旧版 glibc 时请从源码构建。

从同一个 [Release](https://github.com/arusuki/alpha/releases) 下载主程序压缩包和 `SHA256SUMS`。将 `pkg` 换成下载的文件名。只校验该文件，核对成功后再解压。

```bash
pkg=project-alpha_v0.8.5_linux_amd64.tar.gz
awk -v file="$pkg" '$2 == file' SHA256SUMS | sha256sum --check - &&
	tar -xzf "$pkg" &&
	cd "${pkg%.tar.gz}" &&
	./bin/project-alpha --version
```

确认输出与 `BUILD_INFO` 一致。运行 `./bin/project-alpha --help` 查子命令，运行 `./bin/project-alpha serve --help` 查服务参数。

## 部署

1. 把程序放在 `/opt/project-alpha/bin/project-alpha`。在[总控单元](../deploy/project-alpha.service)和 [worker 单元](../deploy/project-alpha-worker.service)中填写已有的普通服务账号。worker 的 `Group` 也要修改。`alpha-worker` 专供[分享节点](share-node.md)使用。
2. 总控模板监听所有网卡。按需改成内网地址，限制访问来源。对外提供 HTTPS 时参考 [nginx 配置](../deploy/nginx.conf.example)，设置 `--allowed-host` 和 `--secure-cookie`。
3. 在每台 worker 上准备独立的 `/etc/project-alpha/node-token`，归服务账号所有，权限 `0600`。只向总控开放 8766 端口。令牌要求见[节点连接](cluster.md)。
4. 将对应的单元放入 `/etc/systemd/system/`。运行 `sudo systemctl daemon-reload`，再运行 `sudo systemctl enable --now project-alpha`。在计算节点上将服务名换成 `project-alpha-worker`。

要从网页修复 worker 权限，先检查 [sudo 和 ACL 配置](containers.md#节点权限检查与修复)。

## 公网 registry

总控主动连接 registry。注册人通过 HTTPS 访问 registry，无需访问总控。

1. 在 registry 主机上将 8 位 ASCII 字母或数字写入 `/etc/project-alpha/reg-pass`，权限设为 `0600`。这是链接中的入口密码，不能用作节点令牌。
2. 按 [nginx 示例](../deploy/nginx-registry.conf.example)配置 HTTPS。替换域名，使用 [systemd 单元](../deploy/project-alpha-registry.service)或运行以下命令。

```bash
./bin/project-alpha --registry --data-dir ./registry-data --port 8767 \
	--reg-pass-file /etc/project-alpha/reg-pass \
	--allowed-host register.example.com --secure-cookie
```

3. 在总控添加 **registry**，填入 HTTPS 根地址和启动日志中的连接令牌。自动生成的令牌保存在 `registry-token`。如用 `--registry-token-file` 或 `PROJECT_ALPHA_REGISTRY_TOKEN` 指定令牌，日志不会打印它。
4. 配置[注册表和邀请码](members.md)及[成员资源](bastion.md)。在集群总控点击**创建邀请链接**，选择或新建邀请码。仅将含入口密码和邀请码的完整链接交给受邀人。

## 配置与数据

每个服务独占一个数据目录。依次使用 `--data-dir`、`PROJECT_ALPHA_DATA_DIR` 或默认的 `data/`。目录绑定角色和实例 ID，不能跨角色复用。

备份前停止对应服务，复制整个目录并限制读取权限。总控目录含账号、节点令牌、会话和凭据密钥。worker 目录含任务、容器记录、审计和 `results/`。registry 目录保存绑定信息。另存目录外的令牌、密钥和服务配置。容器卷及业务文件需单独备份。

## 独立扫描

```bash
./bin/project-alpha scan --no-docker --root /srv/models --output snapshots/latest.json
```

`host` 按服务账号权限读取。`docker` 使用只读辅助容器。`auto` 在普通账号启用 Docker 时使用容器，否则直接读取。辅助镜像默认 `alpine:latest`，可用 `PROJECT_ALPHA_SCAN_HELPER_IMAGE` 覆盖。本地缺少时自动拉取，启动失败则扫描失败。`normal` 将扫描进程和只读辅助容器各自的 Go 并发限制为 1，遍历时每 256 项等待一次 10 毫秒节拍。慢盘不会积攒额外额度。`fast` 取消遍历限速，使用全部可见逻辑 CPU，并额外查询 Docker 逻辑大小。详见[空间计算](accounting.md)和[扫描记录](records.md)。

## 进程监控

worker 从 `--tetragon-socket` 订阅事件，默认路径为 `/var/run/tetragon/tetragon.sock`。`GET /api/process/forest?host=1` 返回进程树，未连接时返回 503。

```bash
./bin/project-alpha process --duration 30s --output process-forest.json
./bin/project-alpha process --events-file tests/fixtures/tetragon-events.jsonl --output replay.json
```

第二条命令回放仓库中的样本。worker 每 30 秒核对缓存。连续两次缺失且无法通过宿主机 `/proc` 确认的进程会从页面移除。丢失事件、读取权限和 PID 命名空间差异都可能造成遗漏。
