# 配置 Mihomo 代理

管理员在总控的**代理管理**中配置总控、worker 和 registry。每台主机都须安装对应架构的 `mihomo`，并允许服务账号执行。

## 准备核心与启动

1. 在**总控默认配置**填写核心绝对路径，或填 `mihomo` 使用目标服务的 `PATH`。不能附加参数。更换路径前先停止该节点代理。
2. 添加订阅、过滤规则和模板。点击**预览生成配置**，核对节点数、策略组和 YAML。
3. 点击**保存并下发配置**。各节点执行 `mihomo -t`，校验通过后应用。
4. 在节点列表点击**管理**，确认配置已应用，再点**启动代理**。首次保存不会启动核心。
5. 在 `select` 策略组选择出口。其他组显示核心的实际选择。

核心以平台服务账号运行，默认只在回环地址提供 HTTP 和 SOCKS 混合端口。低端口、TUN 和透明代理受系统权限限制。

## 继承与单独设置

新节点默认继承总控的订阅、刷新间隔、过滤规则、模板、核心路径和端口。取消**继承总控配置**并保存即可独立设置。重新勾选并保存可恢复继承。

每台节点独立保存启停状态和策略组选择。重启平台后恢复。更新时若候选已移除，改用新组的默认值。

## 订阅与过滤

每个订阅用唯一名称，提供 HTTP(S) URL 或内联内容。YAML 只读取 `proxies` 列表。也可提交 SS、VMess、VLESS、Trojan、Hysteria2 或 Hy2 的 URI 列表及其 base64 编码。复杂参数请用原生 YAML。

每次下载最多 8 MiB，合计最多 10000 个节点。重名时设置订阅名前缀。默认每 720 分钟刷新，可设 5 至 10080 分钟，0 表示仅手动刷新。

| 字段 | 含义 |
| --- | --- |
| 名称 | 模板通过 `names "规则名称"` 引用，`all` 为保留名称 |
| 名称包含 | RE2 正则，留空表示不限制 |
| 名称排除 | RE2 正则，匹配时排除，留空表示不排除 |
| 协议类型 | 逗号分隔，如 `ss, vmess, vless`。留空不限 |
| 订阅来源名称 | 逗号分隔。留空不限 |

同一规则的条件须同时满足。先执行全局过滤，再按模板引用的规则筛选。例如创建 `美国` 规则，名称包含 `(?i)美国|US`，排除 `0\.0?1`。

## 模板

模板使用 Go `text/template`。输出须为单份 YAML，包含 `proxies` 和非空 `proxy-groups`。候选须显式列出，不能用 `proxy-providers`、`use` 或 `include-all*`。

| 变量 / 函数 | 用途 |
| --- | --- |
| `.Proxies` | 经全局过滤的完整代理对象列表 |
| `.Names` | 上述代理名称列表 |
| `.MixedPort` | 面板设置的代理端口 |
| `.Node.ID` / `.Node.Name` / `.Node.Role` | 当前节点 ID、名称与角色。本机 ID 为 `control` |
| `names "规则名称"` | 取得指定规则筛选后的名称列表。`all` 表示全部 |
| `yaml 值` | YAML 编码，适用于对象或列表 |
| `quote 值` | 编码标量，避免名称中的引号或冒号破坏 YAML |
| `indent 数字 字符串` | 每行添加指定空格，支持 0–32 |

以下模板使用上面的 `美国` 规则。

```yaml
mixed-port: {{ .MixedPort }}
allow-lan: false
mode: rule
log-level: warning
proxies:
{{ yaml .Proxies | indent 2 }}
proxy-groups:
  - name: 美国自动
    type: url-test
    proxies:
{{ names "美国" | yaml | indent 6 }}
    url: https://www.gstatic.com/generate_204
    interval: 300
    lazy: true
  - name: 出口
    type: select
    proxies:
      - 美国自动
      - DIRECT
{{ range (names "美国") }}      - {{ quote . }}
{{ end }}rules:
  - MATCH,出口
```

同机运行多个角色时，可按角色选择不同端口。

```yaml
mixed-port: {{ if eq .Node.Role "registry" }}7891{{ else if eq .Node.Role "worker" }}7892{{ else }}{{ .MixedPort }}{{ end }}
```

## 状态、持久化与恢复

节点连接、核心进程和配置下发分别显示状态。订阅失败时继续使用旧配置。离线节点恢复后会重试。修复网络或核心路径后可点**刷新此节点订阅**。核心意外退出时在面板重启。

订阅、模板和配置加密存入 SQLite。备份时保留 `mihomo.key`。管理员可回读凭据。生成文件 `mihomo/config.yaml` 权限为 `0600`，目录为 `0700`。平台接管 `external-*` 和 `secret`，只开放目录内的 Unix socket。[控制接口](https://wiki.metacubex.one/en/config/general/)依赖目录权限限制访问。

## 验证

```bash
go test -race ./internal/mihomo ./cmd/alpha-updater
python3 tests/test_mihomo_browser.py
# 使用已安装的真实核心，所有流量与数据仍限定在本机临时测试环境。
PROJECT_ALPHA_TEST_MIHOMO=/absolute/path/to/mihomo python3 tests/test_mihomo_integration.py
```
