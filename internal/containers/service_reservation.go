package containers

import (
	"errors"
	"maps"
	"reflect"
	"slices"

	"project-alpha/internal/platform"
)

// A control socket belongs to the host. A destination is shared by services
// only when both select the same user or recorded container.
type servicePath struct {
	user, container, path string
}

type mountTargets struct {
	paths map[servicePath]bool
	ids   map[string]bool
}

func (h *nodeServices) mountTargets(name string, current, next ServiceConfig, heldID string) (mountTargets, error) {
	t := mountTargets{paths: map[servicePath]bool{}, ids: map[string]bool{}}
	if !mountService(name) {
		return t, nil
	}
	for _, c := range []ServiceConfig{current, next} {
		t.paths[servicePath{path: c.ControlSocket}] = true
		for _, user := range c.Users {
			t.paths[servicePath{user: user, path: c.SocketPath}] = true
		}
	}
	if heldID != "" {
		t.paths[servicePath{container: heldID, path: current.SocketPath}] = true
		return t, nil
	}
	records, err := platform.ManagedContainers(h.db.SQL)
	if err != nil {
		return t, err
	}
	for _, r := range records {
		for _, c := range []ServiceConfig{current, next} {
			if t.paths[servicePath{user: r.Owner, path: c.SocketPath}] {
				t.paths[servicePath{container: r.ID, path: c.SocketPath}] = true
				t.ids[r.ID] = true
			}
		}
	}
	mounts, err := h.serviceMounts()
	if err != nil {
		return t, err
	}
	for _, m := range mounts {
		if m.Service == name {
			t.ids[m.ContainerID] = true
			t.paths[servicePath{container: m.ContainerID, path: m.SocketPath}] = true
			t.paths[servicePath{user: m.Owner, path: m.SocketPath}] = true
		}
	}
	return t, nil
}

func (h *nodeServices) reserveService(name string, current, next ServiceConfig, heldID string) (*operation, error) {
	targets, err := h.mountTargets(name, current, next, heldID)
	if err != nil {
		return nil, err
	}
	op := &operation{service: name, paths: targets.paths}
	ids := slices.Collect(maps.Keys(targets.ids))
	if !h.ops.tryWithTargets(op, ids) {
		return nil, errBusy
	}
	saved, err := serviceConfig(h.db, name)
	if err == nil && !reflect.DeepEqual(saved, current) {
		err = errBusy
	}
	if err == nil && mountService(name) && heldID == "" {
		var after mountTargets
		after, err = h.mountTargets(name, current, next, heldID)
		if err == nil && (!maps.Equal(targets.paths, after.paths) || !maps.Equal(targets.ids, after.ids)) {
			err = errBusy
		}
	}
	if err != nil {
		h.ops.done(op)
		return nil, err
	}
	return op, nil
}

// Stopped services can have no journal while retaining a selection that
// will be restored at their next start.
func checkServicePaths(db *platform.Database, name string, next ServiceConfig) error {
	other := rootlessService
	if name == rootlessService {
		other = "dram-bw"
	}
	existing, err := serviceConfig(db, other)
	if err != nil {
		return err
	}
	if existing.ControlSocket == next.ControlSocket {
		return errors.New("管理 socket 已被其他服务使用")
	}
	if existing.SocketPath == next.SocketPath {
		for _, user := range next.Users {
			if slices.Contains(existing.Users, user) {
				return errors.New("目标路径已被其他服务使用，请选择不同的 socket 路径")
			}
		}
	}
	return nil
}
