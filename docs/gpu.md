# GPU 用量

worker 每 15 秒运行 `nvidia-smi -q -x`，从宿主机 `/proc` 读取进程启动时间、UID 和 cgroup。节点需有 NVIDIA 驱动、[nvidia-smi](https://docs.nvidia.com/deploy/nvidia-smi/index.html) 和相应读取权限。MIG 按物理卡汇总。采集失败时页面保留上次成功数据并显示错误。

**进程已运行**表示进程年龄。采样时未发现进程，仍可能有显存占用。短于 15 秒的作业可能漏采。

## 采集与归属

worker 从 cgroup 识别容器，按 `owners` 登记归属。容器名优先取管理记录，缺失时查 `docker ps`。宿主机进程按 `host:用户名` 记录，界面标作「宿主机 · 用户名」，未归属容器按名称或短 ID 区分。归属变化只影响后续采样。

rootless 子容器可手动关联主容器。手动关联优先于[创建来源审计](rootless-docker.md#容器创建来源审计)。子容器跟随主容器当前归属，不占用主容器名额。撤销后恢复按可信来源判断。无法确认来源时，共享引擎显示 `rootless Docker`。个人引擎只有在用户 slice 与 UID 映射一致时才显示宿主机用户。

### 在 worker 登记关联

使用已初始化的 worker 目录，无需停服。先预览。`--all` 包括已停止的容器。只关联部分容器时，在选项后列出完整 ID。每批最多 1000 个容器。

```bash
project-alpha containers rootless-owner --data-dir ./node-data --owner alice --all --dry-run
project-alpha containers rootless-owner --data-dir ./node-data --owner alice --all
project-alpha containers rootless-owner --data-dir ./node-data --list
project-alpha containers rootless-owner --data-dir ./node-data --clear "$container_id"
```

使用者须已有主容器，目标须属于节点配置的 rootless 引擎。任一目标无效则整批失败。容器删除后仍可查询和清除关联。

## 72 小时窗口

同一人在同一卡上的多个进程只计一次，多卡相加。两人共用一张卡一小时，每人各计 1 GPU·小时。时长不按利用率加权。

每个区间沿用前一次成功采样的归属和利用率。间隔超过 30 秒、采集失败、重启或设备消失都会中断计时。worker 在 `gpu_intervals` 中保留最近 72 小时，重启后记录仍在。

时间轴左侧显示当前显存，右侧显示当前利用率。选择 GPU 后，在右侧或窄屏下方查看当前进程。曲线表示各时间段的整卡利用率加权平均，浅灰底表示缺测，深灰线表示多人共享、切换或未观测到用户进程。

手选采样间隔后，切换时间范围会保留选择。若返回的每点时长更长，时间轴会标明合并后的实际间隔。自动模式直接显示实际间隔。刷新失败时沿用上次成功读取的时间范围和间隔。

移动指针或聚焦 GPU 后按左右键，比较同一时间段的采样。图例中的姓名可突出相应色带，颜色深浅表示该时段内的占用时长。缩放或平移不会改变当前进程和全节点最近 72 小时合计。

## 接口与验证

通过节点代理请求 `GET /api/gpu/overview?hours=6&step=60`，返回设备、进程、曲线和总时长。`hours` 为 0.25 至 72，`step` 为 15 至 3600 秒，`end` 为 Unix 秒。每卡最多 864 个时间段。

`python3 tests/test_gpu_browser.py` 用模拟数据验证页面。真机运行 `PROJECT_ALPHA_TEST_GPU=1 go test ./internal/gpu -run TestLiveNVIDIA -v`。可用 `PROJECT_ALPHA_GPU_TEST_DATA_DIR` 指定只读检查目录。测试不启动 GPU 负载。
