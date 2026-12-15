# 运行 dram-bw 发布包

在解压目录运行以下命令。选择与主机架构和系统库匹配的 64 位 Linux 5.1 以上版本。`scripts/server.py` 需要 Python 3。预编译程序在 `bin/`，无需编译器。

## 验证安装

在第一个终端启动模拟服务。`--build bin` 指向包内程序。

```bash
python3 scripts/server.py --build bin --backend mock --directory /tmp/dram-bw-demo
```

第二个终端应读到 10 条 CSV 样本。模拟模式无需 PMU 权限。

```bash
./bin/dram-bw-consume /tmp/dram-bw-demo/control.sock 10
```

按 Ctrl+C 停止服务，保留会话日志。

## 采集 AMD EPYC Rome 带宽

确认 `amd_uncore` 已加载。以下命令授权原用户读取样本。

```bash
sudo python3 scripts/server.py --build bin --backend amd-rome \
  --uid "$(id -u)" --gid "$(id -g)" --directory /run/dram-bw
```

另开终端运行 `./bin/dram-bw-consume /run/dram-bw/control.sock 10`。结果表示整机总带宽，单位为十进制 GB/s。

Rome 默认根据 SMBIOS 估算理论峰值。无法读取时按满通道 DDR4-3200 估算，可能偏高。用 `--peak-gbps` 指定正数可覆盖估算。模拟和自定义事件需要手动指定峰值才能计算利用率。

## 链接客户端库

在 `client.c` 中包含 `<dram_bw.h>`。静态和动态库返回的带宽单位均为 B/s。连接前先启动服务。

```bash
cc client.c -Iinclude lib/libdram_bw.a -lm -o client-static
cc client.c -Iinclude -Llib -ldram_bw -lm -o client-shared
LD_LIBRARY_PATH="$PWD/lib${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}" ./client-shared
```

## 安装到 /usr/local

```bash
sudo install -d /usr/local/bin /usr/local/lib /usr/local/include
sudo install -m 0755 bin/dram-bwd bin/dram-bw-consume /usr/local/bin/
sudo install -m 0755 lib/libdram_bw.so /usr/local/lib/
sudo install -m 0644 lib/libdram_bw.a /usr/local/lib/
sudo install -m 0644 include/dram_bw.h /usr/local/include/
sudo ldconfig
```

常驻运行前停止同路径上的前台实例。创建 `dram-bw` 系统组和账号，复制 `systemd/dram-bwd.service` 到 `/etc/systemd/system/`，复制 `examples/dram-bw.default` 到 `/etc/default/dram-bw`。按硬件调整配置，执行 `sudo systemctl daemon-reload` 和 `sudo systemctl enable --now dram-bwd`。服务用 `CAP_PERFMON` 访问 PMU。
