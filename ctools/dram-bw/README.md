# dram-bw

`dram-bwd` 读取 Linux 宿主机的 DRAM 计数器。用 `dram-bw-consume` 导出 CSV，或用 [C API](docs/usage.md) 读取共享内存队列。客户端无需 PMU 权限。读数覆盖宿主机，不能归给某个容器。

已下载 `ctools-dram-bw_<版本>_linux_<架构>.tar.gz` 时，按[发布包说明](docs/release.md)运行。

## 编译与产物

需要 64 位 Linux 5.1 以上、Linux 开发头文件、glibc、GCC 或 Clang 和 make。内核须支持 `F_SEAL_FUTURE_WRITE`，原子操作须原生无锁。测试和脚本需要 Python 3。

```bash
cd ctools/dram-bw
make -j
make help
```

`build/` 下会生成两个程序以及 `libdram_bw.a`、`libdram_bw.so`。用 `BUILD` 改输出目录。`make release` 生成 `build/release/dram-bw-linux-<架构>.tar.gz`，可用 `RELEASE_DIR` 和 `RELEASE_NAME` 改路径和名称。

## 先跑通模拟示例

在两个终端进入 `ctools/dram-bw/`。第一个终端启动模拟服务。

```bash
mkdir -p /tmp/dram-bw-demo
./build/dram-bwd --backend mock \
  --socket /tmp/dram-bw-demo/control.sock \
  --interval-us 1000 --peak-gbps 3
```

第二个终端读取 10 条样本。

```bash
./build/dram-bw-consume /tmp/dram-bw-demo/control.sock 10
```

CSV 中读、写和总带宽应分别为 1、0.5 和 1.5 GB/s，利用率为 0.5，标记含 `MOCK`。回到第一个终端按 Ctrl+C 停止服务。

## 采集真实硬件数据

AMD EPYC Rome 需加载 `amd_uncore` 并有 PMU 访问权限。Ubuntu 缺少模块时检查与内核匹配的 `linux-modules-extra-$(uname -r)`。

```bash
sudo modprobe amd_uncore
cat /sys/bus/event_source/devices/amd_df/cpumask
make -j
sudo make server
```

看到 `READY` 后，在另一终端用原普通账号采样。

```bash
./build/dram-bw-consume /run/dram-bw/control.sock 10
```

`make server` 通过 `scripts/server.py` 启动服务，默认等待 1 秒，按 sudo 调用者的 UID 和 GID 授权。会话信息见 `/run/dram-bw/current.json`，诊断日志保存在 `session-*/`。Ctrl+C 停止服务，保留日志。

直接启动 `dram-bwd` 默认等待 100 毫秒，关闭诊断。Rome 只测总带宽。读写列为 `nan` 时查看[样本标志](docs/reference.md#时间与状态标志)。

## 辅助脚本

**对照测试会产生内存负载。** 默认针对双 NUMA 节点 Rome，约 9 分钟，每节点最多 4 个物理核，总工作集约 4 GiB。准备 perf、taskset 和 Python 3。先核对拓扑，使用尚不存在的输出目录。

```bash
# 终端一
sudo make server SERVER_REFERENCE=1

# 终端二，READY 后以被授权的普通用户运行；输出目录须尚不存在
python3 scripts/compare_perf.py --output results/perf-comparison --solo
python3 scripts/analyze_timing.py results/perf-comparison
```

`--samples`、`--repeats` 和 `--conditions` 控制采样范围。重跑分析会覆盖 `timing/analysis.json`。参见[对照方法](docs/reference.md#perf-对照细节)和[测试记录](docs/validation.md)。

## 安装与容器接入

同一路径只运行一个服务。启用 systemd 或 Compose 前停止前台实例。

### 安装和 systemd

`make install` 默认安装程序、库和头文件到 `/usr/local`。若修改 `PREFIX`，同步修改单元的 `ExecStart`。服务以 `dram-bw` 账号运行，通过 `CAP_PERFMON` 访问 PMU。客户端须有相应组权限。

```bash
sudo make install
sudo ldconfig
sudo groupadd --system dram-bw  # 已有该组时跳过
sudo useradd --system --gid dram-bw --no-create-home --shell /usr/sbin/nologin dram-bw  # 已有账号时跳过
sudo install -m 0644 systemd/dram-bwd.service /etc/systemd/system/
sudo install -m 0644 examples/dram-bw.default /etc/default/dram-bw
# 按硬件和采样需求编辑 /etc/default/dram-bw
sudo systemctl daemon-reload
sudo systemctl enable --now dram-bwd
sudo journalctl -u dram-bwd -f
```

### Compose 部署

在仓库根目录运行。该服务使用 privileged 和宿主机 PID、user 命名空间。将 `DRAM_BW_GID` 设为受信任的宿主机授权组 GID。只验证部署时可设置 `DRAM_BW_BACKEND=mock`。

```bash
sudo modprobe amd_uncore
DRAM_BW_GID="$(id -g)" docker compose -f deploy/services.yaml up -d --build dram-bw
docker compose -f deploy/services.yaml logs --tail 100 dram-bw
```

[节点服务](../../docs/node-services.md#dram-的授权与挂载)默认不授权成员。平台只把采集 socket 挂进业务容器。管理 socket 和配置文件留在宿主机。

### 容器客户端

使用独立采集服务时，在 `ctools/dram-bw/` 下运行以下示例。先确认容器映射后的 UID 和 GID 能访问 socket。无需共享 IPC 命名空间。两端使用兼容的 64 位 ABI 和运行库。服务重启后重新连接。

```bash
docker run --rm \
  --mount type=bind,src=/run/dram-bw,dst=/run/dram-bw,readonly \
  --mount type=bind,src="$(pwd)/build",dst=/opt/dram-bw,readonly \
  ubuntu:22.04 /opt/dram-bw/dram-bw-consume /run/dram-bw/control.sock 100
```

## 常见问题

| 现象 | 原因与处理 |
|---|---|
| `make` 后没有 `test-client` / `bench-ring` | 它们是额外目标，执行对应构建命令或 `make test` / `make bench` |
| `dbw_open: No such file or directory` | 先启动 daemon，核对两端 socket 路径 |
| `Permission denied` | 检查父目录和 socket 权限、运行组，以及宿主机视角的 `--allow-uid` |
| `DRAM backend unavailable` | 检查 CPU、驱动、PMU 权限或自定义事件。只试运行流程时显式选择 mock |
| `Address already in use` / 拒绝替换 socket | 确认是否已有服务。SIGKILL 可能留下路径，确认原进程退出后再清理 |
| 读写带宽或利用率是 `nan` | Rome 仅有总带宽。自定义事件和 mock 需手动设置参考峰值。同时检查 `INVALID` 状态位 |
| `libdram_bw.so: cannot open shared object file` | 设置动态库搜索路径，或安装库后执行 `ldconfig` |
| `dropped` 增长 | 该客户端队列满时丢新样本。提高消费速度或调整自定义客户端的容量 |
