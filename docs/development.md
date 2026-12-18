# 构建、测试与发布

## 构建版本

使用完整 Git 历史和 tags。先生成[数据库升级窗口](updater.md#按-tag-保留最近-3-次数据库更新)，再构建。修改 `dist/` 后重新编译主程序即可更新网页。

```bash
go generate ./internal/platform
go build -o bin/project-alpha ./cmd/project-alpha
go build -o bin/alpha-updater ./cmd/alpha-updater
./bin/project-alpha --version
```

源码构建默认显示 `dev`。发布工作流写入 tag 和完整提交 ID。分支包使用 `dev-<提交>`。可用 `-ldflags '-X project-alpha/internal/buildinfo.Version=v0.3.1'` 指定版本。

## 验证

在 Linux 上运行全套检查。前端需要 Node.js 20 或更高版本，无需 npm 依赖。C 测试需要 C11 编译器、Linux 头文件、make 和 Python 3。默认使用模拟后端，无需 PMU 权限。

```bash
make check-changed
make lint
go test -race ./...
go vet ./...
for test in tests/test_*.js; do node "$test" || exit; done
make -C ctools/dram-bw -j test
```

运行 `make check` 查看全仓结果和 `bin/check/index.html`。`make check-test` 测试检查器，`make check-state` 在 Linux 上核对数据库写入。详见[代码关系检查](architecture-check.md)。

### 提交检查

1. 新检出安装 [pre-commit](https://pre-commit.com/)，执行一次 `pre-commit install`。
2. 暂存前运行 `make check-changed`。它先格式化新增或改动的 Go 文件，包括未被忽略的未跟踪文件。`make check` 会先运行全仓 `make fmt`。两者即使检查失败也保留格式修正。只检查格式用 `make fmt-check`。
3. 提交钩子自动格式化本次暂存的 Go 文件，先拆分同一行的多个语句，再运行 gofumpt 和 goimports。若产生改写，pre-commit 会中止本次提交。核对差异，重新暂存需要提交的部分后再提交。钩子不会执行 git add。部分暂存时，若格式修正与未暂存编辑冲突，pre-commit 会撤回修正以保留原编辑。
4. 提交前运行 `make check-staged`。失败时先修复报告中的问题。

### 集成测试

| 场景 | 命令和条件 |
| --- | --- |
| 浏览器 | 安装 Playwright 和 Chromium，运行 `python3 tests/test_cluster_browser.py`。其他页面见 `tests/test_*_browser.py` |
| 扫描 | 有 Docker 权限和辅助镜像时运行 `PROJECT_ALPHA_TEST_DOCKER_MODES=1 go test -run '^TestDockerHelper(ScanModes\|SlowResult)Integration$' -v ./internal/storage` |
| 在线文件 | 本机 Docker 已有 `alpine:latest` 和[运维镜像](records.md#浏览在线文件)时运行 `PROJECT_ALPHA_TEST_WORKSPACE=1 go test -count=1 -run Workspace ./internal/storage` 和 `PROJECT_ALPHA_TEST_WORKSPACE=1 python3 tests/test_storage_workspace_browser.py`。合并视图测试需要 overlay2。测试只发现带有本次测试标签的临时容器，需要节点运维容器名空闲 |
| 节点服务 | 先运行 `docker compose -f deploy/services.yaml build dram-bw` 和 `make -C ctools/dram-bw -j`，再运行 `python3 tests/test_services_compose.py` |
| 容器互联 | 在独立测试机上按[互联验证步骤](interconnect.md#开发验证)运行 |
| SSH | `python3 tests/test_bastion_ssh.py` 使用本地 `sc2025:1.0` 或 `PROJECT_ALPHA_BASTION_IMAGE`，镜像需含 OpenSSH、Python 3 和用户管理工具 |

SSH 集成测试只用已有专用密钥。`PROJECT_ALPHA_BASTION_KEY_DIR` 需包含无口令的 `control_ed25519`、`member_ed25519`、`free_ed25519`、`host_ed25519` 和各自的 `.pub` 文件。Go 的 sshd 测试读取 `PROJECT_ALPHA_SSH_HOST_KEY`。未指定时跳过对应测试。

### 存储基准

保持 CPU 和迭代数一致。第一条命令会重写测试样本。硬件测试另见 [DRAM 验证](../ctools/dram-bw/docs/validation.md)。

```bash
go run ./examples --output tests/fixtures/snapshot.json
go test ./internal/storage -run '^$' -bench '^(BenchmarkIncrementalScan|BenchmarkDirectoryMerge|BenchmarkSnapshotPrepare)$' -benchmem
```

## 发布 Linux 包

推送到 `master`、向 `master` 提 PR 或手动运行[工作流](../.github/workflows/release.yml)可生成 Actions 构建产物。发布时在目标提交创建并推送新的 `v*` 标签。标签含连字符时标为预发布。

测试和双架构构建通过后，工作流上传 amd64 和 arm64 的主程序包、独立 C 工具包和 `SHA256SUMS`。构建容器使用 Ubuntu 20.04，检查 glibc 符号上限 2.31。安装见[发布包校验](operations.md#安装发布包)。

新增 C 工具时在 `ctools/<工具>/Makefile` 提供 `release` 目标，接受 `BUILD`、`RELEASE_DIR` 和 `RELEASE_NAME`，生成 `$(RELEASE_DIR)/$(RELEASE_NAME).tar.gz`。顶层目录与 `RELEASE_NAME` 同名。

重跑发布会覆盖同名附件。清理任务只保留最新 10 个已发布版本，含预发布。保留 Git tags 供数据库升级使用。
