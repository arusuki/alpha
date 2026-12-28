package containers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"project-alpha/internal/platform"
)

type ImportOptions struct {
	Endpoint, BaseDir string
	DryRun            bool
	Containers        []string
}

// Import scans Docker and registers matching containers without changing them.
// Each record, ownership overlay, settings and audit entry commit together.
func (h *Handler) Import(ctx context.Context, opts ImportOptions, out io.Writer) error {
	return h.lifecycle.importContainers(ctx, opts, out)
}

func (h *containerLifecycle) importContainers(ctx context.Context, opts ImportOptions, out io.Writer) error {
	op := &operation{node: true, settings: true}
	if err := h.ops.wait(ctx, op); err != nil {
		return err
	}
	defer h.ops.done(op)
	original, err := loadConfig(h.db)
	if err != nil {
		return err
	}
	records, err := platform.ManagedContainers(h.db.SQL)
	if err != nil {
		return err
	}
	cfg, err := opts.config(original, h.db)
	if err != nil {
		return err
	}
	daemon, err := h.docker.daemon(ctx, cfg.Endpoint)
	if err != nil {
		return err
	}
	refs, err := h.docker.importRefs(ctx, cfg.Endpoint, opts.Containers)
	if err != nil {
		return err
	}
	managed := map[string]Record{}
	for _, r := range records {
		managed[r.ID] = r
	}
	seen := map[string]bool{}
	imported, skipped, failed, ready := 0, 0, 0, 0
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return err
		}
		c, err := h.docker.inspect(ctx, cfg.Endpoint, ref)
		if err != nil {
			fmt.Fprintf(out, "失败 %s：%v\n", ref, err)
			failed++
			continue
		}
		if seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		if r, ok := managed[c.ID]; ok && r.Endpoint == cfg.Endpoint && r.Daemon == daemon {
			fmt.Fprintf(out, "跳过 %s (%s)：已登记\n", r.Name, r.ID)
			skipped++
			continue
		}
		// Import establishes management, not a member assignment. Container names
		// and Docker labels must not implicitly claim a registered username.
		report, record := h.check(ctx, cfg, c.ID)
		// Bind the check to the daemon and configuration originally discovered.
		if report.OK && (record.Daemon != daemon || record.Fingerprint != c.Fingerprint()) {
			report.add("容器身份", false, "扫描期间 Docker daemon 或容器配置发生变化，请重试")
		}
		if !report.OK {
			fmt.Fprintf(out, "失败 %s (%s)\n", strings.TrimPrefix(c.Name, "/"), c.ID)
			for _, check := range report.Checks {
				if !check.OK {
					fmt.Fprintf(out, "  %s：%s\n", check.Name, check.Reason)
				}
			}
			failed++
			continue
		}
		if opts.DryRun {
			fmt.Fprintf(out, "可导入 %s (%s)：%s，SSH %d\n", record.Name, record.ID, importOwner(record.Owner), record.Spec.Port)
			ready++
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err = commitImport(h.db, original, cfg, record)
		if err != nil {
			return fmt.Errorf("登记 %s 失败（此前已导入 %d 个）：%w", record.Name, imported, err)
		}
		original = cfg
		imported++
		fmt.Fprintf(out, "已导入 %s (%s)：%s，SSH %d\n", record.Name, record.ID, importOwner(record.Owner), record.Spec.Port)
	}
	fmt.Fprintf(out, "导入 %d，可导入 %d，已登记跳过 %d，失败 %d\n", imported, ready, skipped, failed)
	if failed > 0 {
		return fmt.Errorf("%d 个容器未通过导入检查；已成功导入的记录保留", failed)
	}
	return nil
}

func (h dockerClient) importRefs(ctx context.Context, endpoint string, refs []string) ([]string, error) {
	if len(refs) == 0 {
		ids, err := h.run(ctx, endpoint, []string{"ps", "-a", "--no-trunc", "--quiet"}, "")
		if err != nil {
			return nil, err
		}
		refs = strings.Fields(ids)
		for _, id := range refs {
			if !fullID.MatchString(id) {
				return nil, fmt.Errorf("Docker 容器列表未返回完整 ID")
			}
		}
	}
	return refs, nil
}

func (opts ImportOptions) config(cfg Config, db *platform.Database) (Config, error) {
	if opts.Endpoint != "" {
		cfg.Endpoint = opts.Endpoint
	}
	if opts.BaseDir != "" {
		cfg.BaseDir = opts.BaseDir
	}
	if err := cfg.validate(); err != nil {
		return cfg, err
	}
	return cfg, db.Transaction(func(tx *sql.Tx) error {
		return platform.CheckContainerEndpoint(tx, cfg.Endpoint)
	})
}

func importOwner(owner string) string {
	if owner == "" {
		return "未归属"
	}
	return "保留原归属 " + owner
}

func commitImport(db *platform.Database, original, cfg Config, record Record) error {
	return db.Transaction(func(tx *sql.Tx) error {
		var current Config
		if err := platform.ContainerSettingsTx(tx, &current); err != nil {
			return err
		}
		if current != original {
			return fmt.Errorf("容器配置已被其他进程修改，请重新运行导入")
		}
		value, _ := json.Marshal(cfg)
		if err := platform.SetContainerSettings(tx, string(value)); err != nil {
			return err
		}
		return platform.ImportManaged(tx, record)
	})
}
