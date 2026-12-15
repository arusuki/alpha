# 验证 dram-bw

## 自动验证

在 `ctools/dram-bw/` 运行。测试使用临时文件和模拟后端，需允许本地 Unix socket 通信，无需 PMU 权限。

```bash
make -j
make test
make bench
make BUILD=/tmp/dbw-clang CC=clang -j4 test
make BUILD=/tmp/dbw-ubsan \
  CFLAGS='-O1 -g -std=c11 -Wall -Wextra -Wpedantic -Werror -fPIC -fsanitize=undefined -fno-sanitize-recover=all' \
  LDFLAGS='-fsanitize=undefined' -j4 test
# 可选：静态分析
for f in src/*.c; do
  clang --analyze -std=c11 -Iinclude -Isrc -Xanalyzer -analyzer-output=text "$f"
done
```

| 目标 | 检查内容 |
| --- | --- |
| `test-core` | 环形队列满、回绕、游标溢出、只读映射、事件换算、异常时间、基线恢复、配置、诊断和 FD 传递 |
| `test-peak` | 临时 SMBIOS 样本中的速率、ECC 位宽、空槽、通道映射及缺失数据 |
| `test-client` | 订阅启停、零拷贝、批量读取和慢消费者隔离。只接受指定模拟数据 |
| `tests/integration.py` | 并发、重复实例、暂停与恢复、退出后排空队列、socket 清理和日志追加 |
| `bench-ring` | 两个进程按 1、64、256 条的批量测试复制和零拷贝。每组核对 200 万条记录 |

`make test` 自动准备模拟服务。单独调试客户端时先运行 `make all build/test-client`，再用两个终端执行以下命令。

```bash
# 终端一：这些 mock 参数是测试前提
mkdir -p /tmp/dram-bw-test
./build/dram-bwd --backend mock --interval-us 1000 --peak-gbps 3 \
  --socket /tmp/dram-bw-test/control.sock

# 终端二
./build/test-client /tmp/dram-bw-test/control.sock
```

`make bench` 输出 `mode,batch,records,ns_per_record,million_records_per_sec`。测试衡量忙轮询下的共享内存吞吐。调度和 NUMA 放置会影响结果。PMU 精度和通知延迟需另测。

## 硬件对照记录

以下为 2026-10-09 在双路 EPYC 7532、Linux 5.15.0-139-generic 上的历史结果。原始数据未随源码迁入。按 [perf 对照步骤](../README.md#辅助脚本)复测，另行归档 `results/`。

### 与 perf 同时采样

16 个 DF 事件，每秒采样。每段取 30 个样本，去除边界后比较 25 至 26 秒的加权均值。无新增负载时仍有其他任务。

| 新增测试负载 | 三轮汇总相对差异 | 单轮最大绝对差异 |
|---|---:|---:|
| 无（背景流量） | +0.383% | 1.687% |
| node0 | -0.050% | 0.178% |
| node1 | -0.115% | 0.302% |
| 双节点 | -0.128% | 0.260% |

480 条样本均有效，无丢样、窗口偏移或延迟标志。最长扫描 60.021 毫秒。事件运行比例中位数从单独采样的约 50% 降至与 perf 同测的约 25%。

按共同时间段估算后，稳定负载最大绝对差异约 0.321%。背景流量中原先 +1.687% 的一轮变为约 −0.064%。按秒均分无法还原秒内突发，详见[窗口限制](reference.md#perf-对照细节)。

### 容器访问真实 PMU

独立 privileged 容器用 `--backend amd-rome --interval-us 100000` 运行。宿主机客户端经 `0660` socket 读取。代表 CPU 为 0 和 32，各 8 个通道。负载使用绑定物理核的 `perf bench mem memcpy`。每阶段读取 120 条，首尾各去掉 10 条，按实际间隔加权。

| 阶段 | 负载 CPU | 总带宽（GB/s） | socket 0 / socket 1（GB/s） |
|---|---|---:|---:|
| 背景流量 | 无新增负载 | 0.399 | 0.264 / 0.135 |
| node0 | 1、17 | 58.735 | 58.143 / 0.592 |
| node1 | 33、49 | 60.203 | 2.277 / 57.926 |
| 双节点 | 1、17、33、49 | 117.293 | 59.338 / 57.955 |
| 撤销负载 | 无新增负载 | 2.933 | 2.733 / 0.200 |
| 容器重启后 | 无新增负载 | 3.512 | 2.930 / 0.582 |

720 条样本均有效，无丢样或读取错误。计数器运行比例中位数约 50.01%，最长扫描 0.415 毫秒。当时版本未设峰值，`flags=84`，利用率为 NaN。当前 Rome 默认自动估算峰值。

正常重启后客户端可以重新连接。该测试没有同时运行独立 perf，也未验证强制终止后的恢复。
