# 分配和回收成员资源

先[安装分享节点](share-node.md)，再[发放邀请码](members.md)。总控优先分配关联人数最少的可用分享节点。停用只阻止新分配，不迁移成员。

## 注册与补申请

1. 注册返回 201 后，在**本节点使用者**查看 Tailscale 邀请、跳板公钥和容器状态。单项失败保留其他已完成的资源，重试不重复扣注册名额。
2. 成员用自己的 Tailscale 账号接受单次邀请，连入网络后访问 `status_url`，如 `http://100.64.0.2:9765/status/alice`。用注册密码登录。会话只存当前标签页，12 小时后过期。
3. 在已授权且在线的节点选择新建或领养。每名成员在每台 worker 只有一个主容器名额。注册时选 `skip` 可稍后申请。失败后默认按原选择和完整 ID 重试；仅当原领养目标已消失且 worker 确认无管理与归属冲突时，可在状态页显式确认重选。重复申请返回已有分配。
4. 容器就绪后，复制状态页给出的 SSH 配置，填入注册公钥对应的私钥路径。分享节点的 `alpha-jump` 转发到 worker 内网 IP 和容器端口。

在**我的容器**中，可从节点直接进入**存储用量**或**GPU 用量**。两个页面共用顶部的计算节点选择，切换页面时保留当前节点。**存储用量**展示当前分区容量。成员可以在线浏览本人运行中的容器，切换目录会重新核对归属。**GPU 用量**显示各使用者的进程归属和[最近 72 小时用量](gpu.md)。

### 本人接口

`/api/members/me/` 使用 `Authorization: Bearer <resource_token>`。总控仅存摘要，令牌丢失后请管理员重置。`/api/status/<username>` 除登录外使用 `Bearer <session_token>`，用户名须与会话一致。两种令牌不能混用。

| 请求 | 作用 |
| --- | --- |
| `GET /api/members/me/resources` | 本人 `access`、授权节点和分配 |
| `POST /api/members/me/containers` | 提交 `{node_id,mode,container_id}`，成功返回 200 |
| `POST /api/members/me/retry` | 提交 `{}` 重试失败项，返回 202 |
| `POST /api/status/<username>/login` | 提交 `{password}`，返回 `session_token` |
| `POST /api/status/<username>/logout` | 注销当前会话 |
| `GET /api/status/<username>` | 节点、`allowed`、领养候选项、容器、端口、`internal_ip` 和公钥同步状态 |
| `POST /api/status/<username>/containers` | 请求同本人容器申请 |
| `GET /api/status/<username>/disk?node_id=…` | 加 `container` 查本人来源，加 `path` 和 `offset` 查目录，每页 50 项 |
| `POST /api/status/<username>/keys` | `{ssh_public_key}` 每行一把公钥。返回 202，失败后重新保存 |
| `POST /api/status/<username>/password` | `{current_password,password}` 注销全部状态页会话，保留已初始化容器密码 |

## 公钥池

总控通过 `alpha-worker` 将公钥写到成员所在分享节点的 `alpha-jump` 清单，并将成员公钥写入对应容器的 root `authorized_keys`。`used` 表示有成员引用。多人共用时，撤销最后一个引用才移除该节点上的公钥。

**`free` 公钥仍能认证。** 要撤销访问，点击**清理 free 公钥**。若已有新引用则返回 409。**补齐全部节点公钥**只补缺项，保留 `free` 条目。撤销不终止已建立的 SSH 连接。

同一分享节点的公钥操作依次执行。移除公钥期间，注册或换钥若要在该节点引用这把公钥，会返回 409，稍后可重试。同步期间若成员或公钥变化，旧结果不会标为已完成。同步失败后可再次补齐，未完成的撤销记录会保留。

## Tailscale 分享与核对

已有分享池时可替换过期 API Key，不能切换 Tailnet 或清空凭据。保存需带 `revision`。备份总控时保留 `tailscale-api-token.key`。

明确拒绝的邀请可重试。若断线、5xx 或写入中断导致 `unknown` 或 `creating`，先核对该节点的邀请列表。

- 找到本次新增的单次邀请，提交 `{invite_id}` 关联。不能使用旧邀请或他人已用的邀请。
- 确认没有新增邀请或已手动撤销，提交 `{"confirm_absent":true}`。总控复核后允许重试。

## 资源请求何时完成

注册、重试和换钥在同一事务中保存本地修改与待办。注册返回 201，重试和换钥返回 202，节点执行结果在资源页查看。补申请容器返回 200 时，目标节点已经就绪。重置令牌直接返回新令牌。删除返回 200 时，成员和资源记录已回收。

同一成员同时只能执行一项资源修改，冲突时返回 409，查询仍可用。不同成员的后台任务可以并行。请求中断后，已保存但未确认的分配或回收会按原计划继续。总控重启会恢复未完成的工作。worker 暂时忙碌时，总控保留待办并自动重试。节点已经明确报告业务失败时，处理原因后手动重试。

## 回收与管理接口

删除成员会停止令牌和会话访问，撤销分享和跳板公钥，再移除各容器中带成员标记的公钥，清空归属。容器保持原运行状态，保留手工授权、管理记录、workspace、home 和共享 `/data`。管理员需另行回收容器。

如果已分配的容器在平台外被删除，先退出互联并取消服务挂载，再由管理员删除成员。worker 在原 Docker endpoint 和 daemon 上核对完整清单，确认原 ID 缺失且没有同名替身后，清空归属并保留管理记录。管理员可随后解除接管。

节点离线、容器停止、存在同名替身或核对失败时保留待处理记录。修复后再次 `DELETE`。成功后保留审计和邀请码累计用量。仍有引用的节点不能移除。

以下管理接口需要管理员会话。写入还需 `X-CSRF-Token`。

| 路径 | 操作 |
| --- | --- |
| `/api/bastion/ssh` | GET 查密钥和指纹。PUT `{revision,identity_file}` 切换前验证全部节点 |
| `/api/bastion/ssh/public-key?identity_file=…` | GET 查候选公钥 |
| `/api/bastion/ssh/generate` | POST `{name}` 创建候选身份，不自动启用 |
| `/api/bastion/ssh/identity` | DELETE `{identity_file}` 仅删除未启用的本地身份 |
| `/api/bastion/resources` | GET 查分配，`key_pool` 包含公钥、引用状态和查询错误 |
| `/api/bastion/keys/sync` | POST `{}` 补齐公钥 |
| `/api/bastion/keys/<nodeId>/<entryId>` | DELETE `{}` 移除未引用公钥 |
| `/api/tailscale/settings` | GET 读配置，PUT `{revision,tailnet,api_token}` 保存 |
| `/api/tailscale/test`、`/api/tailscale/devices` | POST `{}` 测试凭据，GET 列出设备 |
| `/api/bastion/tailscale/<nodeId>` | PUT `{enabled,ssh_host,ssh_port}` 保存，DELETE 移除 |
| `/api/bastion/tailscale/<nodeId>/invites` | GET 核对邀请 |
| `/api/bastion/members/<id>/refresh` | POST `{}` 刷新邀请状态 |
| `/api/bastion/members/<id>/resolve-invite` | POST 提交邀请 ID 或确认没有残留邀请 |
| `/api/members/<id>/resources` | GET 查资源 |
| `/api/members/<id>/retry` | POST `{}` 重试失败项 |
| `/api/members/<id>/containers` | POST `{node_id,mode,container_id}` 申请容器 |
| `/api/members/<id>/token` | POST `{}` 重置资源令牌。新令牌只返回一次 |
| `/api/members/<id>` | DELETE `{}` 回收并删除成员 |
