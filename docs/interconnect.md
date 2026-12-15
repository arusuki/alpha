# 连接两台容器

总控管理员可以连接已接管的 bridge 容器，包括不同使用者的容器。跨 worker 时，两台宿主机的 `internal_ip` 须是同一二层网络上彼此可达的本机 IPv4 地址。

## 准备 worker

- 使用 systemd 管理的 rootful Docker Engine 28 或更高版本，启用 iptables 后端。Docker CLI 须支持 `--gw-priority`。
- 安装 iproute2、iptables、ip6tables、对应的 restore 命令、nsenter、ping、sudo 和 visudo。TCP 诊断还需 OpenBSD netcat。
- 确认本机 Docker Unix socket 归 root 所有，实际目录仅 root 可管理。初始化会绑定该 socket 和 daemon 身份。

在已初始化的 worker 上，用可信发布包和实际服务账号执行以下命令。

```sh
sudo ./bin/project-alpha interconnect init --user project-alpha --data-dir /var/lib/project-alpha-worker
```

命令安装同包的 `alpha-interconnect-helper`，只授权该账号无参数执行安装副本，并在 Docker 启动前应用默认拒绝规则。升级 helper 时重新运行命令，再在总控点击**重试应用**。

## 配置与状态

1. 打开**容器互联**下的**节点与接入**，检查内网地址、接口、helper 和防火墙。接入首个端点前可改地址池，默认 `10.240.0.0/16`。每台 worker 占一个 `/24`，每个端点占一个 `/30`，每台最多 64 个端点。
2. 在**连接编排**选择两个容器。设置方向、协议和目的端口。TCP 和 UDP 范围包含两端，留空会放行全部目的端口。多条规则取并集。单向授权允许回包。
3. 点击**接入并保存连接**。只分配地址时选**接入容器**。互联使用独立网络，原默认网关和 SSH 入口不变。
4. 在**已有连接**核对两端版本。让目标服务监听互联 IP 或全部接口，再点击**诊断**测试指定源端到目标端口的 TCP 连接。NCCL 的地址和端口需由应用配置。
5. 部分失败时保留已分配地址，修复后点**重试应用**。版本冲突时点**重载最新规则**，核对后再保存。节点离线时总控自动重试。

停止容器会保留地址。再次启动时 worker 按最新规则恢复互联。撤销授权会阻断失去权限的已有连接。两端确认后才算撤销完成。

## 清理

更换内网地址、转交容器、解除管理或删除前，先删除关联连接，等待两端确认，再退出端点。该 worker 全部端点退出后才能卸载 helper。

```sh
sudo ./bin/project-alpha interconnect init --uninstall
```

卸载移除互联规则、带归属标记的跳转、sudoers 配置、Docker drop-in、helper 和本机归属记录。

## 开发验证

网络测试会启动两个 privileged 容器和独立 Docker daemon。仅在有 Docker 权限的隔离 Linux 主机运行。可用 `ENGINE_IMAGE` 指定构建基础镜像，或用 `PROJECT_ALPHA_INTERCONNECT_IMAGE` 指定现有测试镜像。

```sh
python3 tests/test_interconnect_browser.py
docker build -f tests/interconnect.Dockerfile -t alpha-interconnect-test:local tests/
python3 tests/test_interconnect_network.py
```

测试会降低链路和 bridge 的 MTU，验证单向授权下的双向传输，以及撤销后对原连接的限制。

### 隔离环境的性能测量

在 A6000 的同一台 Linux 宿主上运行两个 Docker 28.0.1 daemon，两个 worker 通过专用 veth 模拟同一二层链路。同机 host 基线使用回环，跨 worker host 基线使用上述 veth。每条路径交错测量三轮，每轮运行 3 秒单流 iperf3，并另发 30 个 ICMP 回显请求。表中是三轮的中位数。CPU 为 iperf3 报告的发送端和接收端进程占用，100% 对应一个逻辑核。

| 路径 | 接收吞吐（Gbit/s） | 平均 RTT（ms） | 发送端 CPU | 接收端 CPU |
| --- | ---: | ---: | ---: | ---: |
| 同机 host | 15.06 | 0.026 | 98.5% | 12.1% |
| 同机容器互联 | 15.16 | 0.046 | 98.5% | 14.4% |
| 跨 worker host | 15.94 | 0.031 | 98.6% | 13.1% |
| 跨 worker 容器互联 | 12.74 | 0.060 | 98.5% | 14.6% |

这组测量覆盖内核转发、bridge 和访问控制开销。物理网卡、交换机、RDMA 和 NCCL 训练作业需要在实际集群另行测量。
