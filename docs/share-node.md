# 安装分享节点

分享节点用 OpenSSH 将成员转发到容器，用 HTTP 代理将成员请求转给总控状态页。总控通过 SSH 登录 `alpha-worker` 管理公钥。日常运行使用普通账号。

**`alpha-jump` 可以转发到分享节点可达的其他 TCP 地址。** 部署前按[访问边界](#公钥与访问边界)限制网络范围。

## 地址与连接关系

按实际环境替换下表示例。检查主机防火墙和 [Tailscale 分享策略](https://tailscale.com/docs/features/sharing)。

| 发起方 | 目标 | 用途 |
| --- | --- | --- |
| 总控 | `100.64.0.2:22` | 管理成员公钥 |
| 成员客户端 | `100.64.0.2:22` | SSH 跳板 |
| 成员浏览器 | `100.64.0.2:9765` | 本人状态页 |
| 分享节点 | `10.0.0.1:8765` | 代理总控 Web |
| 分享节点 | `10.0.0.11:2222` 及其他已分配容器端口 | 转发容器 SSH |

## 1. 准备总控

确认[总控单元](../deploy/project-alpha.service)的 `User` 是管理 SSH 身份的普通账号。让总控监听分享节点可达的内网地址。

```sh
/opt/project-alpha/bin/project-alpha --control \
  --data-dir /var/lib/project-alpha-control \
  --host 10.0.0.1 --port 8765 --allowed-host 10.0.0.1
```

在**分享节点管理**中展开**全局连接设置**，选择**总控 SSH 密钥**。页面只列出总控数据目录 `control-ssh/` 中的密钥。没有可用身份时，可在页面创建候选密钥。下载 `control-service.pub` 并放到分享节点的 `/tmp/control-service.pub`。私钥留在总控。授权完成后再启用。

## 2. 准备分享节点

安装 OpenSSH server、Tailscale 和与总控同版本的 `project-alpha`。将分享节点加入对应 Tailnet，确认设备已授权。

端口 22 必须由 OpenSSH 监听。[Tailscale SSH](https://tailscale.com/docs/features/tailscale-ssh) 会接管该端口。若还依赖它登录，先确认有其他管理通道，或为 OpenSSH 选用其他端口。

```sh
sudo tailscale set --ssh=false
tailscale ip -4
```

在分享节点验证总控可达。

```sh
curl --fail http://10.0.0.1:8765/api/session
```

## 3. 初始化账号和代理

在分享节点本机运行。命令会配置 sshd，创建两个专用账号并启动 `project-alpha-share-node.service`。它不会接管已有的非托管账号。

```sh
sudo ./project-alpha share-node \
  --control-key-file /tmp/control-service.pub \
  --listen-host 100.64.0.2 \
  --control-url http://10.0.0.1:8765 \
  --status-port 9765
```

- `--listen-host` 填本机 Tailscale IP。`--control-url` 填总控 HTTP 或 HTTPS 根地址。IPv6 地址在 URL 中要加方括号。
- `--status-port` 默认 8765，范围为 1024 至 65535，不能与 SSH 端口相同。示例使用 9765。
- 若省略 `--control-key-file`，加入分享池前必须追加授权。每个文件限一行公钥。接受 Ed25519、2048 至 8192 位 RSA 和 ECDSA。管理密钥不能与成员共用。

追加管理公钥时任选一种方式。重复添加会去重。

```sh
# 从文件读取一行公钥并追加
sudo ./project-alpha share-node --add-control-file /tmp/control-service.pub

# 直接传入一行公钥（用实际公钥替换示例内容）
sudo ./project-alpha share-node --add-control-key 'ssh-ed25519 AAAA... control-service'
```

检查服务状态和日志。`log` 默认显示最近 50 行。使用 `-n` 指定行数，`-f` 持续跟踪。

```sh
./project-alpha share-node status
sudo ./project-alpha share-node log
sudo ./project-alpha share-node log -n 100 -f
sudo /usr/sbin/sshd -t
```

自行托管 sshd 时，初始化加 `--no-reload --no-service`，手动重载 sshd，再由进程管理器运行以下命令。

```sh
sudo -u alpha-worker /usr/local/libexec/project-alpha-jump share-node --serve
```

## 4. 启用总控密钥

总控使用 `StrictHostKeyChecking=accept-new`。首次连接自动记录主机公钥，之后密钥变化会拒绝连接。确保总控服务账号能写入 `$HOME/.ssh/known_hosts`。

首次信任前如需核验身份，先通过分享节点可信控制台查看实际主机指纹。

```sh
sudo ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub
```

用总控服务账号读取对端主机公钥，替换示例 IP 和端口。

```sh
mkdir -p ~/.ssh
chmod 700 ~/.ssh
ssh-keyscan -p 22 -t ed25519 100.64.0.2 > /tmp/share-node.hostkeys
ssh-keygen -lf /tmp/share-node.hostkeys
```

只有指纹与可信控制台一致时才保存。

```sh
cat /tmp/share-node.hostkeys >> ~/.ssh/known_hosts
chmod 600 ~/.ssh/known_hosts
```

在总控点击**校验并启用所选密钥**。分享池为空时，首次连接发生在添加节点时。

## 5. 加入分享池

1. 在**全局连接设置**保存 Tailnet 和允许查询设备及管理分享的 Tailscale API Key。不要填机器入网用的 Auth Key。
2. 点击**测试连接**，再点**查询并添加节点**。为自有节点选择**配置并加入分享池**。
3. 选 Tailscale IP，填写 OpenSSH 端口，点击**校验并保存**。总控验证免密登录和管理协议，读取网页端口与上游地址。失败时不会保存。
4. 在已获授权的客户端验证状态页入口。

```sh
curl --fail http://100.64.0.2:9765/status/alice
```

成员入口在 Tailscale 内使用 HTTP。`--control-url` 的 HTTPS 只影响代理到总控这一段。使用已保存的 IP 和端口。代理拒绝别名、其他端口和平台管理请求。

## 6. 验证成员访问

在总控填写分享节点可达的 worker 内网 IP。配置[容器](containers.md)镜像、数据目录、Docker endpoint 和起始端口。镜像须支持 root 公钥登录。

[邀请成员](members.md)注册后，在**本节点使用者**查看分配结果。成员接受 Tailscale 分享，连接网络后用注册密码登录状态页。按页面给出的实际地址、端口和本机私钥路径配置 SSH。

```sshconfig
Host alpha-jump
    HostName 100.64.0.2
    Port 22
    User alpha-jump
    IdentityFile ~/.ssh/id_ed25519
    IdentitiesOnly yes

Host alpha-container
    HostName 10.0.0.11
    Port 2222
    User root
    IdentityFile ~/.ssh/id_ed25519
    IdentitiesOnly yes
    ProxyJump alpha-jump
```

运行 `ssh alpha-container`，首次连接核对分享节点和容器的主机指纹。直接向 `alpha-jump` 请求 shell 会被拒绝。

## 更新配置与卸载

- 只更新程序时，按[分享节点升级](updater.md#更新分享节点)操作。
- 更换总控密钥时，先向所有节点追加候选公钥，包括已停用节点，再在总控启用。删除本地密钥不会撤销远端授权。
- 修改代理配置时重新初始化，完整填写 `--listen-host`、`--control-url` 和 `--status-port`。省略端口会恢复默认值。已有成员引用时不能更换 IP、SSH 端口或网页端口。
- 卸载会删除专用账号、组、程序和公钥数据。先[回收成员资源](bastion.md#回收与管理接口)、移除分享池配置并断开 SSH。手动托管时先停止代理，加 `--no-reload --no-service` 并自行重载 sshd。

```sh
sudo ./project-alpha share-node --uninstall
```

账号仍有活动进程时卸载会中止。原始备份 `/etc/ssh/sshd_config.before-alpha-share-node` 保留。

## 公钥与访问边界

`alpha-worker` 仅执行 `alpha-worker cmd` 管理协议并运行代理。`alpha-jump` 只允许本地 TCP 转发，不提供 shell、SFTP 或反向监听。转发目标不按成员过滤。容器隔离依赖网络策略和容器自身的 SSH 认证。

公钥在 `/var/lib/project-alpha-jump/`。`worker_authorized_keys` 归 root 所有。`keys/` 属于 `alpha-worker:alpha-jump`，权限 `2750`。`keys/keys.json` 权限 `0640`。通过管理协议维护。**`free` 公钥仍可登录跳板。** 撤销公钥不终止已有连接，详见[公钥池](bastion.md#公钥池)。

## 常见问题

| 现象 | 检查 |
| --- | --- |
| `Permission denied (publickey)` | 核对服务账号、启用的密钥、分享节点授权和 sshd 日志 |
| `Host key verification failed` | 检查端口和 `known_hosts` 写权限。密钥变化时先从可信控制台核对指纹 |
| 管理响应无效 | 确认连接到 OpenSSH，核对两端版本、监听 IP 和入口端口 |
| sshd 配置冲突 | 检查已有 `Match` 和 `Include`，修复后重新初始化 |
| 入口返回 502 | 从分享节点直连总控，核对监听、路由、防火墙和 HTTPS 证书 |
| 入口被拒绝 | 核对分享池已保存的 IP 和端口，确认 Tailscale 地址已就绪 |
| 公钥已就绪但 SSH 失败 | 用 `ssh -vv alpha-container` 区分跳板和容器认证失败。检查目标端口、容器状态和私钥 |
| 邀请状态未知 | 先[核对邀请](bastion.md#tailscale-分享与核对)，再重试 |

排查管理协议时，用总控服务账号替换示例中的私钥路径、IP 和端口。正常响应含 `version: 2`、`listen_host`、`status_port`、`control_url` 和 `keys`。

```sh
printf '%s\n' '{"version":2,"operation":"inspect"}' | \
  ssh -F /dev/null -i /var/lib/project-alpha-control/control-ssh/control-share-XXXXXX/id_ed25519 \
    -o IdentitiesOnly=yes -T -p 22 -l alpha-worker \
    -o BatchMode=yes -o StrictHostKeyChecking=accept-new \
    -o PreferredAuthentications=publickey \
    -o ClearAllForwardings=yes -o RemoteCommand=none \
    -o PermitLocalCommand=no -o ForwardAgent=no -o ForwardX11=no \
    -o ControlMaster=no -o ControlPath=none -o ControlPersist=no \
    100.64.0.2 'alpha-worker cmd'
```
