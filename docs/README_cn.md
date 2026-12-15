# project alpha

[English](../README.md)

在一个网页上管理多台 Linux 服务器的容器和存储。总控提供网页，每台服务器上的 worker 执行扫描、管理容器并上报进程。多人共用服务器时，管理员可以邀请成员，分配容器和 SSH 访问权限。

![总控中的两台计算节点](images/cluster.png)

## 快速开始

先接入一台 worker，完成一次磁盘扫描。请使用可信网络，worker 端口只向总控开放。

### 启动总控

在 Linux 主机上安装 Go 1.26 或更高版本和 GCC，进入含完整 Git 历史和标签的仓库目录。使用[发布包](operations.md#安装发布包)时跳过前两条命令。

```bash
go generate ./internal/platform
go build -o bin/project-alpha ./cmd/project-alpha
./bin/project-alpha --control --data-dir ./control-data
```

打开 <http://127.0.0.1:8765>，创建管理员账号。总控在远程服务器上时，先在本机运行 `ssh -N -L 8765:127.0.0.1:8765 user@your-server`。

### 接入计算节点

将 `bin/project-alpha` 复制到计算节点的同一路径。总控和 worker 也可以在同一台机器上运行，端口和数据目录要分开。

```bash
./bin/project-alpha --worker --data-dir ./node-data --host 0.0.0.0 --port 8766
```

1. 从启动日志复制令牌。worker 会把令牌保存在 `node-data/worker-token`，重启后继续使用。
2. 在总控点击**添加节点**，选择 **worker**。填写名称、总控能访问的地址和令牌。地址示例为 `http://10.0.0.11:8766`。
3. 填写 SSH 跳转用的**节点内网 IP**，如 `10.0.0.11`。点击**验证并保存**。

### 扫描磁盘

1. 进入节点，打开**存储**，选择**扫描配置**。
2. 在**附加宿主机目录**中填入 worker 可读的目录，如 `/usr/share`。只扫描宿主机时，取消勾选**自动发现 Docker 容器与挂载**。点击**保存扫描配置**。
3. 回到**空间用量**，点击**开始扫描**。扫描完成后，点开目录查看用量。

要管理容器，先在计算节点安装 Docker CLI，并授予 worker 账号访问 Docker daemon 的权限。

## 文档

| 任务 | 指南 |
| --- | --- |
| 部署和维护 | [安装与备份](operations.md)、[节点连接与权限](cluster.md)、[升级与恢复](updater.md) |
| 开放注册 | [成员与邀请码](members.md)、[安装分享节点](share-node.md)、[分配与回收资源](bastion.md) |
| 管理容器 | [创建与导入](containers.md)、[容器互联](interconnect.md)、[rootless Docker](rootless-docker.md) |
| 管理节点服务 | [部署与授权](node-services.md)、[Mihomo 代理](mihomo.md)、[GPU 用量](gpu.md)、[DRAM 采集](../ctools/dram-bw/README.md) |
| 排查磁盘占用 | [空间计算](accounting.md)、[扫描与目录查询](records.md)、[Agent 报告与清理](agent.md) |
| 使用运维助理 | [部署与配置](assistant.md)、[成员命令行](assistant.md#使用者-cli) |
| 开发与发布 | [构建与测试](development.md)、[代码关系检查](architecture-check.md) |

1.0 前格式可能变化。升级前先备份各服务的数据目录。数据库原地升级范围见 `alpha-updater --help`。其他格式不兼容时使用新目录，保留原数据。
