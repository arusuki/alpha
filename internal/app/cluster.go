package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sort"
	"time"

	"project-alpha/internal/cluster"
	"project-alpha/internal/containers"
	"project-alpha/internal/platform"
	"project-alpha/internal/storage"
)

type workerContainers struct {
	containers *containers.Handler
	storage    *storage.Handler
}

func (h workerContainers) Dispatch(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	status, body, err := h.containers.Dispatch(w, r, user)
	if _, saved := body.(containers.Config); saved && err == nil && r.Method == "PUT" {
		h.storage.ContainerSettingsChanged()
	}
	return status, body, err
}

func inventory(ctx context.Context, db *platform.Database) (cluster.Inventory, error) {
	out := cluster.Inventory{Containers: []cluster.Container{}, Filesystems: []cluster.Filesystem{}}
	out.Host, _ = os.Hostname()
	out.ObservedAt = time.Now().UTC().Format(time.RFC3339)
	for _, fs := range storage.Filesystems() {
		out.Filesystems = append(out.Filesystems, cluster.Filesystem{Mount: fs.Mount, FS: fs.FS, Total: &fs.Total, Used: &fs.Used, Available: &fs.Available})
	}
	endpoint, err := platform.ContainerEndpoint(db.SQL)
	if err != nil {
		return out, err
	}
	live, err := storage.Containers(ctx, endpoint)
	var missing *platform.MissingExecutable
	if errors.As(err, &missing) {
		out.DockerError = missing.Hint
	} else if err != nil {
		out.DockerError = "无法读取 Docker 运行状态"
	}
	ownerMap, names, err := platform.ContainerInventory(ctx, db.SQL)
	if err != nil {
		return out, err
	}
	byID := map[string]cluster.Container{}
	for _, c := range live {
		byID[c.ID] = cluster.Container{ID: c.ID, Name: c.Name, State: c.State, Owner: ownerMap[c.ID], ObservedAt: out.ObservedAt}
	}
	for id, name := range names {
		c := byID[id]
		if c.Name == "" {
			c.Name = name
		}
		c.ID, c.Managed, c.Owner = id, true, ownerMap[id]
		byID[id] = c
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
