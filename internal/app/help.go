package app

import (
	"fmt"
	"io"
)

func printHelp(out io.Writer) {
	fmt.Fprint(out, `用法：
  project-alpha [子命令] [选项]

子命令：
  serve                      启动总控、worker 或 registry（默认命令）
  interconnect               安装或卸载容器互联 helper
  share-node                 管理分享节点，查看状态和日志
  containers import          导入已有 Docker 容器
  containers rootless-owner  设置 rootless 子容器归属
  scan                       扫描磁盘并导出 JSON 快照
  process                    采集或回放进程事件，导出 JSON 进程树

常用参数：
  --control / --worker / --registry  选择服务角色，默认总控
  --data-dir DIR                     数据目录，默认读取 PROJECT_ALPHA_DATA_DIR 或使用 data
  --host ADDR --port PORT            监听地址与端口，默认 127.0.0.1:8765
  --version                          显示版本
  -h, --help                         显示帮助

运行 project-alpha <子命令> --help 查看参数，例如 project-alpha serve --help。
`)
}

const serveHelp = `用法：
  project-alpha serve [选项]
  project-alpha [选项]

每个进程只选一个角色，默认启动总控。每个服务使用独立的数据目录。
worker 端口只向总控开放。registry 入口密码须由 8 位 ASCII 字母或数字组成。

示例：
  project-alpha serve --control --data-dir ./control-data
  project-alpha serve --worker --data-dir ./node-data --host 0.0.0.0 --port 8766
  project-alpha serve --registry --data-dir ./registry-data --port 8767 --reg-pass-file /etc/project-alpha/reg-pass

选项：
`

func internalHelp(args []string, out io.Writer, command, synopsis, description string) bool {
	if len(args) != 1 || args[0] != "-h" && args[0] != "--help" {
		return false
	}
	fmt.Fprintf(out, "用法：\n  project-alpha %s%s\n\n%s\n\n此命令供程序内部调用。\n", command, synopsis, description)
	return true
}
