package app

import (
	"context"
	"os"
	"sort"
	"time"

	"project-alpha/internal/cluster"
	"project-alpha/internal/platform"
	"project-alpha/internal/storage"
)

func inventory(db *platform.Database) (cluster.Inventory, error) {
	out := cluster.Inventory{Containers: []cluster.Container{}, Filesystems: []cluster.Filesystem{}}
	out.Host, _ = os.Hostname()
	out.ObservedAt = time.Now().UTC().Format(time.RFC3339)
	for _, fs := range storage.Filesystems() {
		out.Filesystems = append(out.Filesystems, cluster.Filesystem{Mount: fs.Mount, FS: fs.FS, Total: &fs.Total, Used: &fs.Used})
	}
	live, err := storage.Containers(context.Background())
	if err != nil {
		out.DockerError = "无法读取 Docker 运行状态"
	}
	tx, err := db.SQL.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	byID := map[string]cluster.Container{}
	ownerMap, err := platform.ContainerOwners(tx)
	if err != nil {
		return out, err
	}
	for _, c := range live {
		byID[c.ID] = cluster.Container{ID: c.ID, Name: c.Name, State: c.State, Owner: ownerMap[c.ID], ObservedAt: out.ObservedAt}
	}
	rows, err := tx.Query("SELECT id,name,owner FROM managed_containers")
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, owner string
		if err := rows.Scan(&id, &name, &owner); err != nil {
			return out, err
		}
		if override, ok := ownerMap[id]; ok {
			owner = override
		}
		c := byID[id]
		c.ID, c.Name, c.Owner, c.Managed = id, name, owner, true
		byID[id] = c
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if err = tx.Commit(); err != nil {
		return out, err
	}
	for _, c := range byID {
		out.Containers = append(out.Containers, c)
	}
	sort.Slice(out.Containers, func(i, j int) bool {
		a, b := out.Containers[i], out.Containers[j]
		if a.Name == b.Name {
			return a.ID < b.ID
		}
		return a.Name < b.Name
	})
	return out, nil
}
