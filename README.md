# project alpha

[简体中文](docs/README_cn.md)

Manage Docker containers and disk space across Linux servers. The control service hosts the web UI. A worker on each server scans files, manages containers, and reports processes. You can invite users and assign them containers and SSH access.

![Control panel with two compute nodes](docs/images/cluster.png)

## Quick start

Connect one worker and run a disk scan. Use a trusted network. Only the control service needs access to the worker port.

### Start the control service

For a source build, use Linux, Go 1.26 or later, GCC, and a checkout with full Git history and tags. If you [downloaded a release](docs/operations.md#安装发布包), skip the first two commands.

```bash
go generate ./internal/platform
go build -o bin/project-alpha ./cmd/project-alpha
./bin/project-alpha --control --data-dir ./control-data
```

Open <http://127.0.0.1:8765> and create the administrator account. For a remote server, first run `ssh -N -L 8765:127.0.0.1:8765 user@your-server` on your computer.

### Connect a worker

Copy `bin/project-alpha` to the same path on the compute node. You can run both services on one host with separate ports and data directories.

```bash
./bin/project-alpha --worker --data-dir ./node-data --host 0.0.0.0 --port 8766
```

1. Copy the token from the worker log. The worker keeps it in `node-data/worker-token`.
2. In **添加节点**, select **worker**. Enter a name, the URL the control service can reach, and the token. For example, use `http://10.0.0.11:8766`.
3. Enter the worker's internal IP, such as `10.0.0.11`, for SSH access. Select **验证并保存**.

### Run a scan

1. Open the node, select **存储**, and open **扫描配置**.
2. Enter a directory the worker can read, such as `/usr/share`, under **附加宿主机目录**. For a host-only scan, clear **自动发现 Docker 容器与挂载**. Save the settings.
3. Return to **空间用量** and click **开始扫描**. When the scan finishes, open a directory to see its disk usage.

For Docker features, install the Docker CLI and grant the worker account access to the daemon.

## Documentation

The guides are in Chinese. Start with the [full index](docs/README_cn.md#文档) or pick a task.

| Task | Guides |
| --- | --- |
| Operate a cluster | [Deployment and backup](docs/operations.md), [node connections](docs/cluster.md), [upgrades](docs/updater.md) |
| Share servers | [Invitations](docs/members.md), [SSH access](docs/share-node.md), [resource recovery](docs/bastion.md) |
| Manage workloads | [Containers](docs/containers.md), [GPU usage](docs/gpu.md), [node services](docs/node-services.md) |
| Investigate disk use | [Space accounting](docs/accounting.md), [scan records](docs/records.md), [reports and cleanup](docs/agent.md) |
| Develop and release | [Builds and tests](docs/development.md), [code checks](docs/architecture-check.md) |

Before 1.0, formats can change. Back up each data directory before upgrading. Check `alpha-updater --help` for supported database upgrades. Use a new directory for incompatible non-database formats.
