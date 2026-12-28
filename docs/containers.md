# 创建与导入容器

在节点的**容器管理**中配置镜像、数据根目录和 SSH 起始端口。worker 需要本机 Docker CLI、daemon 访问权限和相同的宿主机路径。默认连接 `unix:///var/run/docker.sock`，忽略 `DOCKER_HOST` 和 `DOCKER_CONTEXT`。

容器按 SSH 端口排列。实心圆表示运行中，空心圆表示已停止，菱形表示其他状态。端口来自已保存的配置，连线不代表 SSH 探测结果。可按状态筛选，或搜索使用者、容器名、ID、镜像和端口。

选择容器后，宽屏在右侧显示详情，窄屏在原位展开。可复制完整 ID，配置可用时还可查看 SSH 命令。管理员可启停容器或解除接管，停止后才能删除。

如果管理员手动指定了归属，且容器已在 Docker 中消失，删除成员时可能缺少可核对的分配记录。请先在原节点核对完整 ID 和容器名，确认容器已不存在后解除接管，再重试删除成员。解除接管会保留业务文件。

## 节点权限检查与修复

打开**节点权限**，核对 worker 的系统账号、当前进程组、Docker 连接和数据目录。写入测试会创建并删除临时目录。

网页修复要求节点安装 sudo、acl、groupadd 和 usermod。服务须允许提权，sudo 策略不能要求终端。使用 [worker 单元](../deploy/project-alpha-worker.service)时检查 `NoNewPrivileges=false`。修改单元后运行 `sudo systemctl daemon-reload`。

- **使用 sudo 加入 docker 组**保留其他组。成功后重启 worker。手动启动时先重新登录。
- **使用 sudo 设置目录 ACL** 只给已保存的数据根目录添加运行账号的 `rwx` 权限。缺失时只创建最后一级。父目录须可遍历，路径不能含符号链接。

输入 worker 系统账号的 sudo 密码，免密时留空。密码只用于本次操作。修复不会修改 sudoers。完成后点击**检查权限**。仍失败时检查父目录、只读挂载和 POSIX ACL 支持。

## 命令行导入

在容器所在的 worker 上操作，使用原数据目录。建议先停 worker。省略容器名会检查全部容器。`--dry-run` 不登记容器，但会在新目录初始化数据库。

```bash
./bin/project-alpha containers import --data-dir ./node-data --dry-run
./bin/project-alpha containers import --data-dir ./node-data alice bob
```

选项放在名称或完整 ID 前。`--endpoint` 和 `--base-dir` 默认读节点配置，新目录默认使用本机 Docker socket 和 `/docker`。成功导入时保存显式配置。

网页和命令行只能保存与已有接管记录及未完成成员创建计划一致的 Docker endpoint。若节点配置已偏离原端点，先恢复原端点再重试。要切换到另一端点，请先处理待创建的成员资源并解除原端点的容器接管。

**新导入的容器未归属。** 名称和 Docker 标签不会自动指定使用者。重复导入跳过已登记项，保留原归属。部分失败时命令返回非零，已成功的记录保留。用原目录重启 worker，停止用原 Compose 文件操作已导入的容器。

### 导入条件

- 容器须运行。检查只读路径、`docker inspect` 和 `sshd -T`，不重置密码或验证外部登录。
- bridge 模式须将 `22/tcp` 发布到一个宿主机端口。host 模式须只有一个 SSH 端口，不能配置 Docker 端口发布。
- 仅接受三个可写 bind 挂载。将 `<根>/<名称>/workspace`、`<根>/<名称>/home` 和 `<根>/data` 分别挂到 `/workspace`、`/home` 和 `/data`。路径不能含符号链接。
- NVIDIA 请求可选全部或 1 至 7 张卡，不能按设备 ID 选择。

## 创建和领养

每名使用者在每台 worker 最多拥有一个主容器。注册或补申请时选择新建或领养。领养只开放已接管、未绑定且未预留的容器，不另设密码或审批。两种方式都会写入成员 SSH 公钥。领养保留原数据、配置、密码和公钥，不会启动已停止的容器。

失败重试沿用原选择和完整 ID。删除使用者只清空归属并[回收访问权限](bastion.md)，容器、管理记录和数据保留。跨节点访问见[容器互联](interconnect.md)。

## API

路径经 `/api/cluster/nodes/<id>` 代理。读取需登录，设置、权限和写操作限管理员。写入需 CSRF，无参数时提交 `{}`。

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| GET | `/api/containers` | 管理记录和实时状态。连接故障在 `error` 中显示 |
| GET / PUT | `/api/containers/settings` | 管理员读取/保存 endpoint、image、base_dir、start_port、ssh_host、proxy_jump |
| POST | `/api/containers` | 创建并初始化。返回 ID、名称、SSH 端口及一次性展示的密码 |
| POST | `/api/containers/<完整ID>/start` | 启动 |
| POST | `/api/containers/<完整ID>/stop` | 停止，10 秒宽限期 |
| POST | `/api/containers/<完整ID>/restart` | 重启，10 秒宽限期 |
| POST | `/api/containers/<完整ID>/initialize` | 重试未完成初始化的容器。可指定 password，否则随机生成 |
| POST | `/api/containers/<完整ID>/delete` | `{confirm: 完整容器名}`。删除已停止的容器，保留挂载数据 |
| POST | `/api/containers/<完整ID>/release` | `{confirm: 完整容器名}`。解除平台管理，不调用 Docker |
| GET、POST | `/api/containers/permissions` | 检查或修复权限。提交 `action`、`base_dir`、`endpoint`、`sudo_password`。动作选 `docker_group` 或 `directory` |

创建请求中的 `owner` 必须是已登记的 `username`。名称 `data` 保留给共享目录。端口填 0 时，从配置的 SSH 起始端口向上查找首个可用端口，跳过容器预留和宿主机已占用的端口。密码留空时随机生成，只显示一次。自选密码不能含换行、冒号或 NUL。

```json
{
  "name": "alice",
  "owner": "alice",
  "image": "training:latest",
  "network": "bridge",
  "port": 0,
  "gpus": "all",
  "local_proxy": false,
  "password": ""
}
```

## 失败恢复

操作前 worker 按 daemon 身份、完整 ID 和配置摘要核验。外部 Docker 客户端仍可并发修改容器。

| 现象 | 处理 |
| --- | --- |
| 创建或登记失败 | 先按完整 ID 核对 Docker。平台只尝试撤销本次未登记的容器，保留已建目录和卷 |
| 等待密码初始化 | 修复镜像或 Docker 后重试初始化。首次成功前 SSH 不可用 |
| 断线或超时 | 先刷新，Docker 可能已经执行 |
| 配置变更、同名替换或 daemon 改变 | 先核对原 daemon 和完整 ID，排除同名冲突。已分配的容器须先回收成员资源 |
| 容器在 Docker 中已删除，管理记录仍在 | 已分配时由管理员先[回收成员资源](bastion.md#回收与管理接口)，再解除原记录的接管 |

删除前先停止容器。平台执行 `docker rm`，不强制删除，不删卷。解除管理只删除平台关联。
