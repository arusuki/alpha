package app

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"

	"project-alpha/internal/containers"
	"project-alpha/internal/platform"
)

func newContainerHandler(db *platform.Database) *containers.Handler {
	h := containers.NewHandler(db)
	h.CheckOwner = platform.CheckContainerOwner
	h.ReadOwner = func(id, fallback string) (string, error) {
		var owner string
		err := db.SQL.QueryRow("SELECT owner FROM owners WHERE container_id=?", id).Scan(&owner)
		if err == sql.ErrNoRows {
			return fallback, nil
		}
		return owner, err
	}
	h.Owner = func(tx *sql.Tx, id, owner string) error {
		if err := platform.CheckContainerOwner(tx, id, owner); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO owners(container_id,owner) VALUES(?,?) ON CONFLICT(container_id) DO UPDATE SET owner=excluded.owner", id, owner)
		return err
	}
	h.UnassignOwner = func(tx *sql.Tx, username string) error {
		if _, err := tx.Exec(`UPDATE managed_containers SET owner=(SELECT owner FROM owners WHERE container_id=managed_containers.id)
 WHERE owner=? AND EXISTS(SELECT 1 FROM owners WHERE container_id=managed_containers.id AND owner<>?)`, username, username); err != nil {
			return err
		}
		// Empty overrides must survive future scans of immutable Docker labels,
		// including containers present only in historical snapshots.
		rows, err := platform.Rows(tx, `WITH candidates AS (
 SELECT json_extract(c.value,'$.id') AS id,json_extract(c.value,'$.owner') AS owner
 FROM snapshot_records r,json_each(r.metadata,'$.containers') c
 WHERE COALESCE(json_extract(c.value,'$.rootless'),0)=0
 UNION ALL SELECT id,owner FROM managed_containers
 UNION ALL SELECT container_id,owner FROM owners
 ) SELECT DISTINCT c.id FROM candidates c
 LEFT JOIN managed_containers m ON m.id=c.id LEFT JOIN owners o ON o.container_id=c.id
 WHERE COALESCE(o.owner,m.owner,c.owner)=?`, username)
		if err != nil {
			return err
		}
		for _, row := range rows {
			id := row["id"].(string)
			if err = h.Owner(tx, id, ""); err != nil {
				return err
			}
			if _, err = tx.Exec("UPDATE managed_containers SET owner='' WHERE id=?", id); err != nil {
				return err
			}
		}
		return nil
	}
	return h
}

func containersCLI(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "rootless-owner" {
		return rootlessOwnersCLI(ctx, args[1:])
	}
	if len(args) == 0 || len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(os.Stdout, `用法：
  project-alpha containers import [选项] [容器名或完整 ID ...]
  project-alpha containers rootless-owner [选项] [完整容器 ID ...]

子命令：
  import          在 worker 上导入已有 Docker 容器
  rootless-owner  设置 rootless 子容器归属

运行 project-alpha containers <子命令> --help 查看选项。
`)
		return nil
	}
	if len(args) == 0 || args[0] != "import" {
		return fmt.Errorf("usage: project-alpha containers import [--data-dir DIR] [--endpoint unix:///path] [--base-dir /docker] [--dry-run] [CONTAINER ...]")
	}
	p := flag.NewFlagSet("project-alpha containers import", flag.ContinueOnError)
	p.SetOutput(os.Stdout)
	p.Usage = func() {
		fmt.Fprint(p.Output(), `用法：
  project-alpha containers import [选项] [容器名或完整 ID ...]

在容器所在的 worker 上运行，--data-dir 指向该节点的数据目录。
省略名称或完整 ID 时检查全部容器。只导入符合配置的容器。
新导入的容器默认为未归属。重复导入跳过已登记项，保留原归属。
先用 --dry-run 预览。新目录即使只预览也会初始化数据库。

示例：
  project-alpha containers import --data-dir ./node-data --dry-run
  project-alpha containers import --data-dir ./node-data
  project-alpha containers import --data-dir ./node-data --base-dir /docker alice bob

选项：
`)
		p.PrintDefaults()
	}
	directory := os.Getenv("PROJECT_ALPHA_DATA_DIR")
	if directory == "" {
		directory = "data"
	}
	p.StringVar(&directory, "data-dir", directory, "worker 数据目录，可用 PROJECT_ALPHA_DATA_DIR 设置默认值")
	var opts containers.ImportOptions
	p.StringVar(&opts.Endpoint, "endpoint", "", "Docker Unix socket；默认读取配置，新目录为 unix:///var/run/docker.sock")
	p.StringVar(&opts.BaseDir, "base-dir", "", "容器 bind 挂载根目录；默认读取配置，新目录为 /docker")
	p.BoolVar(&opts.DryRun, "dry-run", false, "仅检查，不写入容器记录、归属或配置")
	if err := p.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	opts.Containers = p.Args()
	db, err := platform.OpenDatabase(directory, Initialize)
	if err != nil {
		return err
	}
	defer db.SQL.Close()
	if _, err = db.CheckMode("worker"); err != nil {
		return err
	}
	return newContainerHandler(db).Import(ctx, opts, os.Stdout)
}
