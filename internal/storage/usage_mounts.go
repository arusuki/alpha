package storage

import (
	"fmt"
	"os"
	"strings"
)

// Physical attribution never uses MergedDir. An image file can be visible
// in many merged roots but occupies no space in their writable layers.
type diskResource struct {
	path, alias, kind, destination, id, mount string
	stopped                                   bool
	source                                    int
}

func diskFor(path string, disks []Filesystem) string {
	best := ""
	for _, disk := range disks {
		if len(disk.Mount) > len(best) && (disk.Mount == path || strings.HasPrefix(path, strings.TrimSuffix(disk.Mount, "/")+"/")) {
			best = disk.Mount
		}
	}
	return best
}

func (plan *workspacePlan) bind(path, alias string) {
	plan.mounts = append(plan.mounts, "type=bind,src="+path+",dst="+alias+",readonly,bind-recursive=disabled")
}

func (plan *workspacePlan) prepareMounts(disks []Filesystem) {
	aliases := map[string]string{}
	images := map[string]bool{}
	all := plan.targets
	plan.targets = []workspaceTarget{}
	for _, t := range all {
		if t.stopped {
			continue
		}
		plan.targets = append(plan.targets, t)
		for _, s := range t.Sources {
			plan.bind(s.source, s.alias)
			aliases[s.source] = s.alias
		}
	}
	for _, t := range all {
		for _, r := range t.resources {
			r.id, r.stopped, r.source = t.ID, t.stopped, -1
			if r.kind == "镜像层" {
				if images[r.path] {
					continue
				}
				images[r.path] = true
				r.id = ""
				r.stopped = false
			}
			r.mount = diskFor(r.path, disks)
			if r.mount != "" && r.mount == r.path {
				continue
			}
			if validMountSource(r.path) && r.mount != "" {
				r.alias = aliases[r.path]
				if r.alias == "" && !missingBind(r) {
					r.alias = fmt.Sprintf("/opt/alpha-usage/%d", len(plan.resources))
					aliases[r.path] = r.alias
					plan.bind(r.path, r.alias)
				}
				r.source = t.sourceIndex(r.path)
			}
			plan.resources = append(plan.resources, r)
		}
	}
}

func missingBind(r diskResource) bool {
	if !r.stopped || r.kind != "挂载" {
		return false
	}
	_, err := os.Stat(r.path)
	return os.IsNotExist(err)
}

func (t workspaceTarget) sourceIndex(path string) int {
	for i, s := range t.Sources {
		if !t.stopped && s.source == path {
			return i
		}
	}
	return -1
}
