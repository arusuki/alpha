# dram-bw 命令与 C API

在 [工具目录](../README.md)执行。两个程序都支持 `--help`。正常退出返回 0，运行失败返回 1，参数错误返回 2。

## `dram-bwd`

服务在前台等待连接，日志写入 stderr。第一个订阅开始时采样，最后一个订阅结束后暂停。

| 选项 | 默认值 | 含义 |
|---|---|---|
| `--socket PATH` | `/run/dram-bw/control.sock` | Unix socket。父目录须存在，路径不能被占用 |
| `--backend auto\|amd-rome\|mock` | `auto` | 自动识别 Rome、指定 Rome，或显式模拟 |
| `--events FILE` | 无 | 自定义 PMU 事件文件，配合 `--backend auto` 使用 |
| `--settings FILE` | 不读取文件 | 读取网页保存的后端、间隔和参考峰值，优先于命令参数。文件不存在时使用命令参数，格式无效则报错并保留文件 |
| `--interval-us N` | `100000` | 每轮处理结束后的等待微秒数，范围 100–10000000 |
| `--peak-gbps N` | `0`（自动） | 参考峰值，范围 0–1000000，单位十进制 GB/s。正数覆盖估算 |
| `--socket-mode OCTAL` | `0660` | socket 文件权限，八进制 |
| `--allow-uid HOST_UID` | 无额外 UID 限制 | 限制可连接的宿主机视角 UID。文件权限仍生效 |
| `--diagnostics FILE` | 关闭 | 追加逐事件和聚合样本 JSONL，增加文件 I/O |
| `-h` / `--help` | — | 显示帮助并退出 |

内置硬件后端适用 AMD EPYC Rome，Family 17h、Model 31h。其他 CPU 需[自定义事件](reference.md#诊断与自定义事件)。硬件初始化失败时退出。Rome 建议等待至少 100 毫秒。实际间隔还包括处理和调度耗时。

镜像读取 `--settings /run/dram-bw/service-settings`。格式为单行 `BACKEND INTERVAL_US PEAK_GBPS`，例如 `amd-rome 100000 0`。修改后重启生效。文件中的后端会取代命令行自定义事件。使用 `--events` 时不要从网页保存采集参数。

## `dram-bw-consume`

`dram-bw-consume [选项] SOCKET [NUMBER_OF_SAMPLES]` 默认读取 100 条，范围 1 至 10000000，含无效样本。stdout 只输出 CSV，诊断和统计写入 stderr。

```bash
./build/dram-bw-consume /run/dram-bw/control.sock 100 > samples.csv
```

| CSV 列 | 含义 |
|---|---|
| `sequence` | 服务端样本序号 |
| `host_monotonic_ns` | 宿主机单调时钟下的扫描结束时间，不是日历时间 |
| `interval_ns` | 相邻扫描结束的时间差，单位 ns |
| `read_GBps` / `write_GBps` / `total_GBps` | 读、写、总带宽。1 GB/s = 10⁹ B/s |
| `utilization` | 总带宽 / 参考峰值。0.5 表示 50%，可能大于 1 |
| `flags` | 十进制状态位集合，按位判断，详见 [完整标志表](reference.md#时间与状态标志) |
| `missed_ticks` | 额外跨过的完整目标间隔数 |

Rome 仅有总带宽，读写列为 `nan`。未指定正数峰值时 Rome 使用[估算值](reference.md#参考峰值自动估算)，其他后端利用率为 `nan`。`nan` 表示未知或无效，不能当作零。

## C 客户端

启动[模拟服务](../README.md#先跑通模拟示例)后编译 [consume.c](../examples/consume.c)。两种链接方式共用 [dram_bw.h](../include/dram_bw.h)，带宽单位为 B/s。

```bash
# 静态链接客户端库：运行时不需要 libdram_bw.so
cc examples/consume.c -Iinclude build/libdram_bw.a -lm -o build/client-static
./build/client-static /tmp/dram-bw-demo/control.sock 10

# 动态链接客户端库：运行时须让 loader 找到 .so
cc examples/consume.c -Iinclude -Lbuild -ldram_bw -lm -o build/client-shared
LD_LIBRARY_PATH="$PWD/build${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}" \
  ./build/client-shared /tmp/dram-bw-demo/control.sock 10
```

| 调用 | 用途 |
|---|---|
| `dbw_open` | 连接并创建句柄，初始 STOPPED。容量 0 表示默认 4096 |
| `dbw_start` | 开始订阅。加入已有采样时跳过已开始的区间 |
| `dbw_wait` | 1 有数据，0 超时或停止，-1 错误。忙轮询可不调用 |
| `dbw_read_batch` | 批量复制到应用自己的缓冲区 |
| `dbw_peek` + `dbw_consume` | 零拷贝查看最多两段连续记录，再提交消费游标 |
| `dbw_get_stats` | 查询 produced、available、dropped、state 等独立统计值 |
| `dbw_stop` / `dbw_close` | 同步停止订阅 / 释放句柄。停止后仍可读已入队样本 |

每个线程单独打开句柄。容量为 2 至 65536 之间的 2 的幂，服务端最多 64 个连接。启动和停止可重复调用。各项统计独立读取。`peek` 借出的内存在 `consume` 或 `close` 前有效，提交前不能混用 `read_batch`。
