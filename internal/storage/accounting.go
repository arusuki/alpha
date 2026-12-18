package storage

import (
	"fmt"
	"maps"
	"path/filepath"
)

// Allocated and Apparent use the physical tree's global inode deduplication.
// They are observations already included in the tree, not extra disk usage.
// Nil distinguishes an unreadable layer from a successfully scanned empty one.
type WritableLayer struct {
	Allocated        *int64 `json:"allocated"`
	Apparent         *int64 `json:"apparent"`
	Status           string `json:"status"`
	Reason           string `json:"reason,omitempty"`
	PermissionDenied bool   `json:"permission_denied"`
}

// Directory refreshes overlay one branch on the previous snapshot's index.
type layerIndex struct {
	nodes, ancestors map[string]*Node
	base             *directoryMerge
	references       []*Node
	deferred         map[string]bool
}

func (idx *layerIndex) node(path string) *Node {
	if idx.base == nil || within(path, idx.base.path) {
		return idx.nodes[path]
	}
	if n := idx.ancestors[path]; n != nil {
		return n
	}
	return idx.base.baseNodes[path]
}

func (idx *layerIndex) measure(path *string) *WritableLayer {
	w := &WritableLayer{Status: "unavailable", Reason: "存储驱动未提供可写层 UpperDir，无法统计实际分配空间"}
	if path == nil {
		return w
	}
	n := idx.node(*path)
	if n == nil {
		w.Reason = "可写层未被遍历；请检查扫描范围、排除目录和父目录读取权限"
		for p := filepath.Dir(*path); ; p = filepath.Dir(p) {
			ancestor := idx.node(p)
			if ancestor != nil && (ancestor.Reason != "" || ancestor.Kind == "excluded") {
				n = ancestor
				break
			}
			if p == filepath.Dir(p) {
				return w
			}
		}
	}
	w.PermissionDenied = n.PermissionDenied > 0
	switch {
	case n.Kind == "excluded":
		w.Status, w.Reason = "excluded", "可写层或其父目录被排除，未统计实际分配空间"
	case n.Kind == "unreadable" || (n.Reason != "" && (n.Path != *path || (n.Files == 0 && len(n.Children) == 0))):
		w.Status, w.Reason = "unreadable", fmt.Sprintf("无法完整读取 %s：%s", n.Path, n.Reason)
	default:
		allocated, apparent := n.Allocated, n.Apparent
		w.Allocated, w.Apparent = &allocated, &apparent
		w.Status, w.Reason = "complete", ""
		if idx.deferred[n.Path] {
			w.Status, w.Reason = "partial", "按层分析中；未读取的深层内容沿用历史统计，缺少明细的目录待继续分析"
		} else if n.Errors > 0 || n.Excluded > 0 || n.OmittedReferences > 0 || idx.externalReference(n.Path) {
			w.Status, w.Reason = "partial", "仅列出已计入扫描的去重空间；存在读取异常、排除项或共享引用，不能视为完整的可写层用量"
		}
	}
	if w.PermissionDenied {
		w.Reason = "可写层存在权限不足；请使用 Docker 只读辅助扫描，或具备相应目录读取权限的宿主机扫描服务后重新扫描"
	}
	return w
}

func (idx *layerIndex) externalReference(path string) bool {
	for _, ref := range idx.references {
		if within(ref.Path, path) && !within(ref.Reference, path) {
			return true
		}
	}
	return false
}

func writableLayers(containers []Container, tree *Node) (object, []Warning) {
	idx := layerIndex{}
	if len(containers) > 0 {
		idx.nodes = snapshotNodes(tree)
	}
	return idx.summarize(containers)
}

func (idx *layerIndex) summarize(containers []Container) (object, []Warning) {
	idx.deferred = map[string]bool{}
	if idx.base != nil {
		maps.Copy(idx.deferred, idx.base.outsideDeferred)
		idx.references = append(idx.references, idx.base.outsideReferences...)
	}
	for _, n := range idx.nodes {
		if n.Scanning || n.SizeUnknown {
			markDeferred(idx.deferred, n.Path)
		}
		if n.Kind == "reference" {
			idx.references = append(idx.references, n)
		}
	}
	complete, partial, unknown, denied := 0, 0, 0, 0
	warnings := []Warning{}
	for i := range containers {
		c := &containers[i]
		w := idx.measure(c.UpperPath)
		c.WritableLayer = w
		switch w.Status {
		case "complete":
			complete++
		case "partial":
			partial++
		default:
			unknown++
		}
		if w.PermissionDenied {
			denied++
		}
		if w.Status != "complete" {
			warnings = append(warnings, Warning{c.Name, "可写层：" + w.Reason})
		}
	}
	return object{"total": len(containers), "complete": complete, "partial": partial, "unknown": unknown, "permission_denied": denied}, warnings
}
