# DRAM 带宽与采样协议

## 测量口径

Rome 后端读取 `amd_df/cpumask` 的全部代表 CPU。每个 CPU 打开 8 个通道事件，事件号为 `0x07 + 0x40 * channel`，umask 为 `0x38`，每次计数代表 64 字节。编码见 [Zen 2 事件表](https://github.com/torvalds/linux/blob/v6.12/tools/perf/pmu-events/arch/x86/amdzen2/data-fabric.json)和 [AMD uncore 驱动](https://github.com/torvalds/linux/blob/v5.15/arch/x86/events/amd/uncore.c)。

各事件按自身的 [perf 运行时间](https://man7.org/linux/man-pages/man2/perf_event_open.2.html)缩放。短窗口和突发流量会放大复用误差。

```text
estimated_bytes = delta_count * bytes_per_count * delta_enabled / delta_running
bytes_per_sec = estimated_bytes / (delta_enabled / 1e9)
              = delta_count * bytes_per_count * 1e9 / delta_running
total_bytes_per_sec = sum(bytes_per_sec)
utilization = total_bytes_per_sec / peak_bytes_per_sec
```

任一通道读取失败、运行时间为零或时间异常时，整条样本标为 `INVALID`，带宽为 NaN。恢复后的第一次读取只重建基线。有效窗口中的零计数表示 0 B/s。

### 参考峰值自动估算

`--peak-gbps` 为正数时直接作为分母，覆盖范围应与 PMU 一致。利用率可超过 1。默认值 0 让 Rome 在启动时估算一次。自定义事件和模拟后端此时标记 `PEAK_UNKNOWN`。

理论峰值按通道累加 `MT/s × 10⁶ × 数据位宽 ÷ 8`，单位 B/s。位宽不含 ECC，DDR 速率已含双沿传输。[Rome 每路 8 通道 DDR4-3200](https://www.amd.com/content/dam/amd/en/documents/products/epyc/amd-epyc-7002-series-datasheet.pdf) 的上限为 204.8 GB/s。

服务从 `/sys/firmware/dmi/tables/DMI` 读取 SMBIOS Type 17，忽略空槽。速率依次取配置值、额定值和 3200 MT/s。位宽未知时按 64 位计算。

| `peak_source` | 估算方式 |
| --- | --- |
| `smbios-channels` | Type 37 映射完整。每个已用通道取最低 DIMM 速率 |
| `smbios-rome` | 映射不全。按 DIMM 数和通道上限的较小值计算，全部取最低速率 |
| `rome-spec` | 固件不可用。假设全部通道满配 DDR4-3200，双路为 409.6 GB/s。未满配时可能高估 |

`session` 记录 `peak_bytes_per_sec`、`peak_source` 和 `peak_detail`。客户端可用 `dbw_get_stats` 查看峰值。估算只影响利用率分母。

## 时间与状态标志

每轮采集、诊断和分发后才开始等待。`timestamp_ns` 取宿主机 `CLOCK_MONOTONIC` 的扫描结束时间，不能直接与其他时间命名空间相减。`interval_ns` 是两次扫描结束的时间差。

`missed_ticks = max(floor(interval_ns / target_delay_ns) - 1, 0)`，上限为 uint32 最大值。按位读取 `flags`，C 常量前缀为 `DBW_SAMPLE_`。

| 标志 | 数值 | 含义 |
|---|---:|---|
| MOCK | 1 | 显式模拟数据 |
| INVALID | 2 | 带宽无效。同时包含原因位 |
| MULTIPLEXED | 4 | 至少一个事件发生复用 |
| LATE | 8 | 跨过额外的完整目标间隔 |
| TOTAL_ONLY | 16 | 仅提供总带宽 |
| WINDOW_SKEW | 32 | 当前或上次扫描耗时超过目标间隔 10% |
| PEAK_UNKNOWN | 64 | 无可用的利用率参考峰值 |
| PEAK_ESTIMATED | 128 | 利用率分母使用自动估算的理论峰值 |
| READ_ERROR | 256 | perf 读取失败或长度异常 |
| NO_BASELINE | 512 | 仅重建读取基线 |
| TIME_BACKWARDS | 1024 | enabled/running 累计时间回退 |
| NOT_ENABLED | 2048 | enabled 增量为零 |
| NOT_RUNNING | 4096 | running 增量为零 |
| RUNNING_GT_ENABLED | 8192 | running 增量超过 enabled 增量 |
| ZERO_INTERVAL | 16384 | 两轮扫描结束时间相同 |

原因位合并全部通道。峰值、延迟和窗口偏移标志本身不使带宽失效。

## 数据通路与开销

协议 v1 使用本机字节序和 64 位 ABI。控制帧长 24 字节，保留位为零。非法帧、版本和额外 FD 会被拒绝。

```text
客户端 -- Unix SOCK_SEQPACKET: OPEN / START / STOP --> 守护进程
       <-- SCM_RIGHTS: 只读 data memfd、可写 cursor memfd、通知 socket
       <-- mmap ring: 64 字节记录
```

所有订阅共享一次 PMU 扫描。每个客户端独占一个单生产者、单消费者环形队列。满时只丢该客户端的新样本，递增 `dropped`。服务端用私有容量和写游标验证读游标，异常时断开连接。

`peek`、`consume`、`read_batch` 和 `get_stats` 不调用系统、不加锁、不分配内存。批量读取最多复制两段。消费者先设置等待标志再复查队列。只有存在等待者时生产者才发送非阻塞通知。

控制收发各超时 5 秒。通道关闭后需重建句柄。服务退出后仍可读完已入队样本，随后 `dbw_wait` 返回 `EPIPE`。

## 诊断与自定义事件

`--diagnostics FILE` 追加 JSONL，只接受普通文件，不跟随符号链接。新文件权限 `0640`。启动时写 `session`，每轮写逐事件 `counter` 和汇总 `sample`。计数、启用时间和运行时间均记录前值、现值及差值。不可计算的差值为 `null`。写入和刷新会延长间隔。写入失败后关闭日志。

`--events FILE` 每行七列，见[事件示例](../examples/events.conf)。

```text
PMU CPU KIND CONFIG CONFIG1 CONFIG2 BYTES_PER_COUNT
```

CPU 为非负十进制整数。三个 CONFIG 字段为无符号 64 位十六进制数，字节数为有限正数。KIND 取 read、write 或 total。不能混用 total 和分项，也不能重复同一 PMU、CPU 和配置组合。每行含注释和换行须少于 1023 字节。`#` 开始注释。

自行核对事件含义和通道覆盖。拓扑变化后重启服务重新枚举。

## perf 对照细节

按[对照步骤](../README.md#辅助脚本)启动 `perf stat`。它分别读取各代表 CPU 的 `dram_channel_data_controller_0` 至 `7`，每秒写入 `perf.csv`，错误写入 `perf.stderr`。`perf-control.fifo` 控制启停。只允许一个程序读取 `perf-ack.fifo`。

先单独运行服务，再同时运行 perf。后者会加剧计数器复用。去除启停边界，比较至少 20 秒的稳定窗口，记录相对差异、无效比例、通道运行比例和扫描耗时。

perf CSV 已缩放。每通道按 `count × 64 / interval_seconds` 换算 B/s 后求和。不要二次缩放。`current.json` 只记录进程启动边界，不能据此对齐每秒样本。两种工具共用同一 PMU，结果相近也无法证明绝对精度。参见 [perf stat](https://github.com/torvalds/linux/blob/v5.15/tools/perf/Documentation/perf-stat.txt) 和 [STREAM 计数方法](https://www.cs.virginia.edu/stream/ref.html#counting)。
