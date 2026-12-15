# 部署和使用 Agno 运维助理

运维助理查询多台节点的容器、进程、GPU 和最近扫描结果。内置工具只读。模型连接沿用 [Agent 设置](agent.md#模型连接)。要生成磁盘报告或清理文件，见[空间报告](agent.md)。

## 总控容器服务

仅在总控主机部署 Agno。准备 Docker Compose v2 和有 Docker 权限的部署账号。把示例中的 `project-alpha` 换成总控服务账号。

```sh
sudo install -d -m 0700 -o project-alpha -g project-alpha /var/lib/project-alpha-control/agno
cd /opt/project-alpha
AGNO_UID=$(id -u project-alpha) AGNO_GID=$(id -g project-alpha) \
  docker compose -f deploy/control-services.yaml up -d --build
```

[Compose 配置](../deploy/control-services.yaml)让容器用总控账号的 UID 和 GID 运行。容器使用主机网络，模型网关可用 `127.0.0.1`。容器只挂载 socket 目录，不挂载数据库或 Docker socket。任务不继承 HTTP 代理，模型需要代理时填写可达的网关地址。

默认 socket 为 `<data-dir>/agno/agno.sock`，权限 `0600`。自定义目录时同时修改总控的 `ALPHA_AGNO_SOCKET` 绝对路径和 Compose 的 `AGNO_SOCKET_DIR`。开发环境可用当前账号运行。

```sh
mkdir -p -m 0700 data-control/agno
AGNO_UID=$(id -u) AGNO_GID=$(id -g) AGNO_SOCKET_DIR="$PWD/data-control/agno" \
  docker compose -f deploy/control-services.yaml up -d --build
./bin/project-alpha --control --data-dir data-control --port 8765
```

首次部署后，[更新器](updater.md)会同步已部署的 Agno。总控服务账号要能访问本机 Docker 和 Compose v2。

## 健康状态

点击**检查服务健康**，查看 socket、协议、依赖版本和运行任务数。服务就绪只表示 Agno 可用。模型凭据、额度和 MCP 连接需另行验证。服务离线时仍能查看历史和记忆。

反向代理须为 `/api/assistant/` 和 `/api/member-assistant/` 留出至少 16 分钟读取时间，见 [nginx 示例](../deploy/nginx.conf.example)。每轮最长 15 分钟，全局最多并行 4 轮，同一账号逐轮执行。完成后一次返回整段回复。

## 提示词与工具配置

管理员在**运维助理**中展开**助理配置 · 提示词与工具**。保存后从下一轮生效。并发修改冲突时先重新载入。

- 提示词最多 16000 字符。按需启用节点、存储、容器、进程和 GPU 查询。节点列表只表示已登记，查概况才能确认可用性。
- 远程 MCP 工具可能写入外部系统。取消对话无法撤销已执行的操作，重试前先到目标系统核实。成员不能调用管理员配置的 MCP 工具。
- 每个服务填写唯一标识、Agno 可达的 Streamable HTTP 地址、Bearer Token 和允许的原始工具名，名称用逗号分隔。最多 8 个服务，每个最多 32 个工具。运行时名称前缀为 `mcp_<服务标识>_`。
- MCP 请求不跟随重定向，不使用环境代理，单次超时 60 秒。工具缺失或认证失败会报错。Token 留空保留，改地址、移除服务或选清除会删除凭据。备份时保留 `assistant-mcp.key`。

## 使用者 CLI

在分配的容器内运行 `alpha-chat`。首次登录输入本人状态页密码。用 `/new` 新建会话，`/exit` 退出，Ctrl+C 取消并退出。

```bash
alpha-chat --message '查看我的容器状态'
alpha-chat --list
alpha-chat --session "$session_id" --message '继续检查进程'
alpha-chat --logout
```

独立运行时可传 `--server` 和 `--user`。命令行优先于下发配置，其次才用已保存的登录信息。自动化可用 `--password-stdin` 从标准输入第一行读取密码。

登录文件 `alpha-chat/session.json` 位于用户配置目录，权限 `0600`，保存服务器、账号和 12 小时有效的令牌。只在相同服务器和账号下复用。退出登录、修改密码或删除成员会使旧令牌失效。令牌不发给模型、Agno 或 worker。

登录和历史查询最多等待 30 秒，提问最多 16 分钟。登录超时先从容器检查入口的 HTTP 地址、端口和防火墙。发送问题后断线时，用 `--list` 和 `--session` 核对记录再决定是否重发。

### 安装到成员容器

1. 在**使用者 CLI · 自动下发**填写命令路径，默认 `/usr/local/bin/alpha-chat`。地址留空会使用成员的分享入口。自定义地址要让所有目标容器可达，不含 `/status/...`。
2. 点击**保存并下发**，查看每个节点的结果。配置只含 `server` 和 `username`。worker 使用本机安装目录中同版本的 `alpha-chat`，源码构建见下方。
3. 容器须兼容该架构，提供 `/bin/sh`、`tar`、`sha256sum`、`cut`、`mktemp`、`readlink` 和支持 `mv -T` 的工具。路径不能落在挂载或符号链接目录中。不会覆盖无关文件。
4. worker 重启和平台启动容器时会补装。若容器在平台外启动，点击**重新下发**。

```sh
go generate ./internal/platform
CGO_ENABLED=0 go build -o bin/alpha-chat ./cmd/alpha-chat
```

成员只能查自己的容器和进程。节点列表只返回 worker 的 ID 和名称。磁盘和 GPU 概览与[状态页](bastion.md)共享同一可见范围，含跨成员统计，不开放宿主机目录树。

## 会话与记忆

**不要在对话中输入密码或密钥。** 总控保存问题、回复和模型选择记住的内容。每轮带最近 10 轮上下文。同一账号的会话共享长期记忆。提取记忆可能额外调用模型。

会话、记忆和审计在同一事务提交。失败时保留此前数据。清空记忆不删除历史。如需排除旧对话，再新建会话。管理员与成员按各自身份隔离。删除成员会删除该成员的会话和记忆。

## HTTP 接口

管理员使用 `/api/assistant` 和平台会话，写入带 `X-CSRF-Token`。成员使用 `/api/member-assistant` 和状态页 Bearer 令牌。下面路径相对各自前缀。

| 请求 | 用途 |
| --- | --- |
| `GET /sessions` | 本人最近 100 个会话 |
| `POST /sessions` | `{"message":"问题"}` 新建并执行 |
| `GET /sessions/:id` | 会话和已完成消息 |
| `POST /sessions/:id/messages` | `{"message":"追问"}` 继续对话 |
| `GET /memories`、`DELETE /memories` | 读取或清空本人记忆。运行中清空返回 409 |
| `GET /me`、`POST /logout` | 仅成员。查看身份或注销令牌 |
| `GET /health` | 仅管理员。查看 `status`，异常也可返回 200 |
| `GET /settings`、`PUT /settings` | 仅管理员。保存完整配置和版本。`tokens` 只写，`clear_tokens` 指定清除项 |
| `GET /cli`、`PUT /cli` | 仅管理员。读取下发结果或提交 `{revision,server,command_path}` |
| `POST /cli/sync` | 仅管理员。提交 `{}` 重新下发，返回 202 |

## 验证

开发环境用 Python 3.12 或更高版本。测试通过本地模拟响应验证工具调用和记忆，最后两条命令需要 Docker。

```sh
python3.12 -m venv agno-venv
agno-venv/bin/python -m pip install -r runtime/agno/mcp-requirements.txt
go generate ./internal/platform
ALPHA_AGNO_TEST_PYTHON="$PWD/agno-venv/bin/python" go test ./internal/assistant ./internal/cluster ./internal/updater ./cmd/alpha-updater
PYTHONDONTWRITEBYTECODE=1 agno-venv/bin/python -m unittest discover -s tests -p test_agno_runtime.py

docker build -t project-alpha-agno:test -f deploy/agno.Dockerfile .
ALPHA_AGNO_TEST_IMAGE=project-alpha-agno:test python3 tests/test_agno_container.py
```
