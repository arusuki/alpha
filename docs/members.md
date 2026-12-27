# 邀请成员注册

成员用自己的密码访问状态页。注册不会创建平台账号或宿主机账号。总控用不可修改的 `username` 关联容器。

## 发放邀请码

1. 在**集群使用者**中配置[注册字段](#注册-schema)。字段和选项对注册人可见。
2. 在**注册邀请码**中选择授权节点，填写名额和备注。名额为 1 至 100000，备注最多 100 字。生成后复制邀请码。
3. 公网注册时，在集群总控点击**创建邀请链接**，确认[注册入口](operations.md#公网-registry)，选择有效邀请码。也可以在弹窗内直接**新建邀请码**，提交后自动生成链接。链接包含入口密码和邀请码，只发给受邀人。
4. 注册人在每个授权节点选择新建、领养或暂不创建。登记成功后按[资源分配说明](bastion.md)查看邀请、公钥和容器进度。

邀请码不按时间过期。名额用尽或手动作废后不能再注册。删除会移除记录和密文。作废和删除都不影响已注册成员。邀请码仅通过管理员页面管理。

## 节点权限

**全部节点**包含以后新增的 worker。指定节点时只授权所选项，空列表表示不授权。邀请表单的 `node_permissions` 是 JSON 字符串。`node_ids` 必须是数组，`all_nodes=true` 时必须为空。

注册时复制邀请权限。之后在成员列表点击**节点权限**调整。撤销权限会阻止新建、领养、分配归属和失败重试，保留已有容器、归属和数据。

## 管理员重置密码

成员自行改密只影响登录和以后初始化的容器。**管理员重置还会修改所有节点上该成员已接管容器的 root 密码**，包括领养和管理员分配的容器。

1. 在**集群使用者**中点击**重置密码**，或在**使用者容器**中选择对应使用者，在明细中点击**重置密码**，输入并确认新密码。总控先改账号密码并注销全部状态页会话，再逐节点更新容器。
2. 即使返回 HTTP 200，也要检查 `account_reset`、`ok`、`updated` 和 `nodes`。只有 `ok=true` 才表示全部完成。
3. 跨节点操作无法整体回滚。若节点离线、容器停止或请求中断，修复后用相同密码重试。总控不会自动启动容器。

## 管理接口

管理员登录后才能访问。写入还需 `X-CSRF-Token`。

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| PUT | `/api/members/registration-schema` | 保存 schema，带当前 `revision` 和完整 `fields` 数组 |
| GET / PUT | `/api/members/<id>/node-permissions` | 读取或保存节点权限 `{ "all_nodes": false, "node_ids": ["worker ID"] }` |
| POST | `/api/members/<id>/password` | 管理员重置登录及容器密码，提交 `{ "password": "新密码" }` |
| GET | `/api/members` | 列出使用者、登记信息、注册时的 schema、来源邀请码 ID 和注册时间 |

## 注册 schema

公开接口 `GET /api/members/registration-schema` 初始返回 `{"revision":1,"fields":[]}`。管理员保存完整表单后版本加一。冲突时重新读取。已有成员保留注册时的表单。

```json
{
  "revision": 1,
  "fields": [
    {"key":"full_name","label":"姓名","type":"text","required":true},
    {"key":"degree","label":"学历","type":"select","required":true,"options":["博士","硕士"]},
    {"key":"group","label":"组别","type":"select","required":true,"options":["A组","B组"]}
  ]
}
```

- 最多 32 项。`key` 唯一，以小写字母开头，限 1 至 48 位小写字母、数字和下划线。保留 `constructor` 和 `prototype`。`label` 去空白后为 1 至 80 字。
- `type` 可选 `text` 或 `select`。`required` 默认关闭。单选须提供 1 至 64 个不同的非空选项，每项最多 80 字且不能换行。文本项不设选项。
- `profile` 必须是对象，未设置附加字段时传 `{}`。值必须是字符串。文本去首尾空白后最多 512 字。单选值须在选项内。可选项可省略或传空串。不接受未知字段、数组和 `null`。

## 注册 API

1. 读取最新表单。向 `POST /api/members/registration-options` 提交 `{invitation_code,username}`，获取授权节点、候选容器和错误。`claimed` 项不能领养。
2. 对每台授权 worker 提交且只提交一项。`create` 和 `skip` 的 `container_id` 为空，`adopt` 用已接管容器的完整 ID。无授权节点时传 `[]`。跳过不占容器名额，日后可申请。注册成功仍会消耗一个邀请码名额。
3. 将下面的示例值替换为实际信息。`POST /api/members/register` 不要求平台登录或 CSRF，仍检查 Host 和 Origin。不能提交 `role`。

```bash
curl -X POST http://127.0.0.1:8765/api/members/register \
  -H 'Content-Type: application/json' \
  -d '{
    "username": "alice",
    "password": "由使用者设置的密码",
    "invitation_code": "替换为管理员发放的邀请码",
    "ssh_public_key": "ssh-ed25519 AAAA…",
    "schema_revision": 2,
    "profile": {"full_name":"张三","degree":"博士","group":"A组"},
    "containers": [
      {"node_id":"11111111111111111111111111111111","mode":"create","container_id":""},
      {"node_id":"22222222222222222222222222222222","mode":"adopt","container_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
    ]
  }'
```

| 字段 | 限制 |
| --- | --- |
| `username` | 3 至 32 位，以小写字母开头，只含小写字母、数字、下划线和短横线。不能用 `data` |
| `password` | 12 至 256 字节，保留首尾空格。禁用换行、冒号和 NUL。新建容器以此作为初始 root 密码 |
| `ssh_public_key` | 每行一个，最多 64 个，总长不超过 32768 字节。接受 Ed25519、至少 2048 位 RSA 或 ECDSA。忽略空行和重复项，拒绝私钥、证书和 authorized_keys 选项 |

返回 201 表示登记完成，资源仍在分配。保存仅返回一次的 `resource_token`，用于[本人资源接口](bastion.md#注册与补申请)。公网注册页由 registry 代管令牌。

```json
{
  "id": "a7e1b46c28d149d0835f621b091a65c0",
  "username": "alice",
  "profile": {"full_name":"张三","degree":"博士","group":"A组"},
  "schema_revision": 2,
  "created_at": 1790730000,
  "resource_status": "pending",
  "resource_token": "一次性返回的本人资源令牌"
}
```

登记、扣减名额、资源任务和审计在同一事务提交。失败不扣名额。超时后先让管理员核对用户名。

| 状态码 | 含义 |
| --- | --- |
| 400 | 字段、类型、选项无效，或邀请码不存在、用尽、作废 |
| 401 / 403 | 管理接口未登录、权限不足、CSRF 或 Host/Origin 校验失败 |
| 409 | 使用者标识已存在，或 schema 版本已变化，需重新获取表单 |
| 413 / 415 | 请求超过 32768 字节，或未使用 `application/json` |
| 429 | 同一来源 IP 在 5 分钟内超过 20 次注册尝试。成功和失败均计数 |

限流按直连 IP 计算。反向代理后的请求共用额度。

备份时保留总控的 `member-password.key` 和 `invitation-code.key`，以及 registry 的 `registry-registration.key`。密钥丢失时恢复原文件。
