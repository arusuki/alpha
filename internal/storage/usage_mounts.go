package storage

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type resourceKind uint8

const (
	resourceWritableLayer resourceKind = iota + 1
	resourceImageLayer
	resourceContainerLog
	resourceMount
	resourceHostPath
)

func (k resourceKind) label() string {
	switch k {
	case resourceWritableLayer:
		return "可写层"
	case resourceImageLayer:
		return "镜像层"
	case resourceContainerLog:
		return "日志及容器数据"
	case resourceMount:
		return "挂载"
	case resourceHostPath:
		return "宿主路径"
	}
	return ""
}

// Physical attribution never uses MergedDir. An image file can be visible
// in many merged roots but occupies no space in their writable layers.
type diskResource struct {
	path, alias, destination, id, mount string
	kind                                resourceKind
	stopped, missing                    bool
	issue                               scanIssue
	source                              int
	charge                              sourceGroup
	object                              fileKey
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

func (plan *workspacePlan) usageAlias(path string, aliases map[string]string) string {
	if alias := aliases[path]; alias != "" {
		return alias
	}
	alias := fmt.Sprintf("/opt/alpha-usage/%d", len(plan.resources))
	aliases[path] = alias
	plan.bind(path, alias)
	return alias
}

func (plan *workspacePlan) prepareMounts(disks []Filesystem, rules attributionRules) {
	aliases := map[string]string{}
	all := plan.targets
	plan.targets = []workspaceTarget{}
	for _, t := range all {
		if t.stopped {
			continue
		}
		t.Accounting = rules[t.ID].name
		plan.targets = append(plan.targets, t)
		for _, s := range t.Sources {
			plan.bind(s.source, s.alias)
			aliases[s.source] = s.alias
		}
	}
	images := map[string]bool{}
	for _, t := range all {
		for _, r := range t.resources {
			r.source = -1
			if r.kind == resourceImageLayer {
				if images[r.path] {
					continue
				}
				images[r.path] = true
			} else {
				r.id, r.stopped, r.charge = t.ID, t.stopped, rules[t.ID]
			}
			r.mount = diskFor(r.path, disks)
			if r.mount != "" && r.mount == r.path {
				continue
			}
			if validMountSource(r.path) && r.mount != "" {
				r.missing = missingBind(r)
				if !r.missing {
					r.alias = plan.usageAlias(r.path, aliases)
				}
				r.source = t.sourceIndex(r.path)
			}
			plan.resources = append(plan.resources, r)
		}
	}
	plan.hostRoots(disks, rules, aliases)
}

// Host rules normally cover paths outside Docker. An exact host rule can
// classify an existing mount without adding another physical source.
func (plan *workspacePlan) hostRoots(disks []Filesystem, rules attributionRules, aliases map[string]string) {
	docker := map[string]bool{}
	mounts := map[string][]int{}
	for i, r := range plan.resources {
		if r.alias == "" {
			continue
		}
		docker[r.path] = true
		if r.kind == resourceMount && rules[r.path].kind == "host" {
			mounts[r.path] = append(mounts[r.path], i)
		}
	}
	for _, path := range slices.Sorted(maps.Keys(rules)) {
		if !filepath.IsAbs(path) {
			continue
		}
		mount := diskFor(path, disks)
		matched := mounts[path]
		if len(matched) == 0 && insideDocker(path, mount, docker) {
			continue
		}
		r := diskResource{path: path, mount: mount, charge: rules[path], kind: resourceHostPath, source: -1}
		object, err := hostObject(path, mount)
		if err != nil {
			r.issue = scanFailure(err, scanMount)
		} else if len(matched) > 0 {
			for _, i := range matched {
				plan.resources[i].charge = r.charge
				plan.resources[i].object = object
			}
			continue
		} else {
			r.object = object
			r.alias = plan.usageAlias(path, aliases)
		}
		plan.resources = append(plan.resources, r)
	}
}

func insideDocker(path, mount string, docker map[string]bool) bool {
	for p := path; p != mount && p != "/"; p = filepath.Dir(p) {
		if docker[p] {
			return true
		}
	}
	return false
}

func missingBind(r diskResource) bool {
	if !r.stopped || r.kind != resourceMount {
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
