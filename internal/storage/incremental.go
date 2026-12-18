package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"project-alpha/internal/httpapi"
)

// Private identities for retained inspection nodes, used to deduplicate links.
type InodeRecord struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
	Path   string `json:"path"`
}

func snapshotNodes(tree *Node) map[string]*Node {
	nodes := map[string]*Node{}
	pending := []*Node{tree}
	for len(pending) > 0 {
		n := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if n == nil {
			continue
		}
		nodes[n.Path] = n
		pending = append(pending, n.Children...)
	}
	return nodes
}

func validateIncrementalPath(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsRune(path, 0) || len(path) > 4096 {
		return httpapi.NewError(400, "目录路径无效")
	}
	return nil
}

func validateIncrementalTarget(base *Snapshot, path string) error {
	if base == nil || base.Tree == nil {
		return httpapi.NewError(409, "该扫描记录不支持继续分析")
	}
	if err := validateIncrementalPath(path); err != nil {
		return err
	}
	n := findSnapshotNode(base.Tree, path)
	if n == nil || n.Kind != "directory" {
		return httpapi.NewError(400, "只能继续分析扫描记录中已有的物理目录")
	}
	return nil
}

const (
	incrementalDepth    = 1
	maxIncrementalDepth = 32
	maxSnapshotNodes    = 250000
)

func validateIncrementalDepth(depth int) error {
	if depth < 1 || depth > maxIncrementalDepth {
		return httpapi.NewError(400, "每次分析深度必须为 1–32 层")
	}
	return nil
}

// Depth limits retained display detail, never the recursive byte measurement.
func expandDirectory(ctx context.Context, base *Snapshot, c Config, path string, progress func(object) error) (*Snapshot, error) {
	if err := validateIncrementalTarget(base, path); err != nil {
		return nil, err
	}
	if err := validateIncrementalDepth(c.MaxDepth); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch excludes := base.Scan["excludes"].(type) {
	case []string:
		c.Exclude = append(append([]string{}, c.Exclude...), excludes...)
	case []any:
		c.Exclude = append([]string{}, c.Exclude...)
		for _, v := range excludes {
			if p, ok := v.(string); ok {
				c.Exclude = append(c.Exclude, p)
			}
		}
	}
	c.MaxNodes = maxScanNodes
	if backend, _ := base.Scan["backend"].(string); backend == "docker" {
		c.ScanBackend, c.NoDocker = "docker", false
	}
	merger, err := newDirectoryMerge(base, path)
	if err != nil {
		return nil, err
	}
	physical, err := InspectDirectories(ctx, c, merger.inspection(), mergeScanProgress(progress))
	if err != nil {
		return nil, err
	}
	if physical.Accounting == nil || len(physical.Tree.Children) != 1 || physical.Tree.Children[0].Path != path {
		return nil, fmt.Errorf("目录检查结果与请求不一致")
	}
	raw := physical.Tree.Children[0]
	if raw.Kind != "directory" || raw.Reason != "" {
		return nil, fmt.Errorf("目录未完整读取：%s（%s）", path, raw.Reason)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return merger.merge(physical)
}

func (m *directoryMerge) inspection() DirectoryInspection {
	path := m.path
	inspection := DirectoryInspection{Paths: []string{path}, AnalyzeFiles: true}
	// A shallower refresh must keep previously expanded paths visible.
	for p := range m.baseNodes {
		if within(p, path) {
			inspection.RetainPaths = append(inspection.RetainPaths, p)
		}
	}
	for p := range m.claims {
		if m.baseNodes[p] == nil {
			inspection.RetainPaths = append(inspection.RetainPaths, p)
		}
	}
	// Resource boundaries must survive a shallow scan even when the baseline
	// has folded them. Otherwise their bytes become an unclaimed parent subtotal.
	for _, resource := range m.base.Resources {
		if within(resource.Path, path) {
			inspection.RetainPaths = append(inspection.RetainPaths, resource.Path)
		}
	}
	for _, r := range m.outsideAccounting {
		if n := m.baseNodes[r.Path]; n != nil && n.Kind != "reference" {
			inspection.Seed = append(inspection.Seed, r)
		}
	}
	return inspection
}

func (m *directoryMerge) merge(physical *physicalScan) (*Snapshot, error) {
	base, path := m.base, m.path
	result := *base
	result.Revision++
	result.Containers = append([]Container{}, base.Containers...)
	result.Scan = maps.Clone(base.Scan)
	replacement := m.preserveSharedClaims(physical)
	ancestors := map[string]*Node{}
	result.Tree = applyDirectoryReplacement(result.Tree, replacement, ancestors)
	nodes := snapshotNodes(replacement)
	nodeCount := m.outsideCount + len(nodes)
	if nodeCount > maxSnapshotNodes {
		return nil, fmt.Errorf("补充后超过 25 万明细节点，请发起新扫描")
	}
	result.Accounting = m.updatedIdentities(nodes, physical.Accounting)
	var deviceKnown bool
	result.Filesystems, deviceKnown = reconcileDevices(result.Tree, base.Filesystems, physical.Filesystems)
	warnings := []Warning{}
	for _, w := range result.Warnings {
		if strings.HasPrefix(w.Message, "可写层：") {
			continue
		}
		if nodes[w.Path] != nil {
			continue
		}
		warnings = append(warnings, w)
	}
	warnings = append(warnings, physical.Warnings...)
	index := layerIndex{nodes: nodes, ancestors: ancestors, base: m}
	layers, layerWarnings := index.summarize(result.Containers)
	limited := !deviceKnown || result.Tree.OmittedReferences > 0 || len(index.deferred) > 0
	result.Warnings = append(warnings, layerWarnings...)
	if result.Scan == nil {
		result.Scan = object{}
	}
	result.Scan["retained_nodes"] = nodeCount - 1
	result.Scan["omitted_references"] = result.Tree.OmittedReferences
	result.Scan["error_count"] = result.Tree.Errors
	result.Scan["excluded_entries"] = result.Tree.Excluded
	result.Scan["permission_denied"] = result.Tree.PermissionDenied
	result.Scan["writable_layers"] = layers
	result.Scan["lazy_accounting_limited"] = limited
	result.Scan["last_incremental"] = object{"path": path, "backend": physical.Backend, "visited_entries": physical.Visited, "allocated_delta": result.Tree.Allocated - base.Tree.Allocated, "complete": true}
	result.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	result.DirectoryAnalyses = maps.Clone(base.DirectoryAnalyses)
	if result.DirectoryAnalyses == nil {
		result.DirectoryAnalyses = map[string]DirectoryAnalysis{}
	}
	for previous := range result.DirectoryAnalyses {
		if within(previous, path) || within(path, previous) {
			delete(result.DirectoryAnalyses, previous)
		}
	}
	if physical.Analysis != nil {
		result.DirectoryAnalyses[path] = DirectoryAnalysis{ObservedAt: result.UpdatedAt, Analysis: physical.Analysis}
	}
	if err := validateIncrementalNodes(nodes); err != nil {
		return nil, err
	}
	if err := validateIncrementalNodes(ancestors); err != nil {
		return nil, err
	}
	return &result, nil
}

func (m *directoryMerge) updatedIdentities(nodes map[string]*Node, observed []InodeRecord) []InodeRecord {
	records := make([]InodeRecord, 0, len(m.outsideAccounting)+len(observed))
	records = append(records, m.outsideAccounting...)
	for _, r := range m.insideAccounting {
		if n := nodes[r.Path]; n != nil && n.SizeUnknown {
			records = append(records, r)
		}
	}
	for _, r := range observed {
		if n := nodes[r.Path]; n != nil && !n.SizeUnknown {
			records = append(records, r)
		}
	}
	return records
}

func reconcileDevices(tree *Node, base, observed []object) ([]object, bool) {
	fsByDevice := map[string]object{}
	for _, fs := range base {
		fsByDevice[fmt.Sprint(fs["device"])] = maps.Clone(fs)
	}
	for _, fs := range observed {
		fsByDevice[fmt.Sprint(fs["device"])] = maps.Clone(fs)
	}
	deviceKnown := validDeviceTotal(tree)
	if deviceKnown {
		for dev, bytes := range tree.DeviceAllocated {
			if bytes > 0 && fsByDevice[dev] == nil {
				deviceKnown = false
				break
			}
		}
	}
	filesystems := make([]object, 0, len(fsByDevice))
	for dev, fs := range fsByDevice {
		if deviceKnown {
			fs["scanned"] = tree.DeviceAllocated[dev]
			fs["unexplained"] = numberInt64(fs["used"]) - tree.DeviceAllocated[dev]
		} else {
			fs["scanned"] = nil
			fs["unexplained"] = nil
		}
		filesystems = append(filesystems, fs)
	}
	sort.Slice(filesystems, func(i, j int) bool {
		return fmt.Sprint(filesystems[i]["device"]) < fmt.Sprint(filesystems[j]["device"])
	})
	return filesystems, deviceKnown
}

func numberInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	case uint64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	}
	return 0
}

func validateIncrementalNodes(nodes map[string]*Node) error {
	for _, n := range nodes {
		localReferences := n.OmittedReferences
		for _, child := range n.Children {
			localReferences -= child.OmittedReferences
		}
		if localReferences > 0 && len(n.OmittedReferenceTargets) == 0 {
			return fmt.Errorf("折叠引用缺少目标证据：%s；请使用新的数据目录重新扫描", n.Path)
		}
		for i, target := range n.OmittedReferenceTargets {
			if validateIncrementalPath(target) != nil || (i > 0 && target <= n.OmittedReferenceTargets[i-1]) {
				return fmt.Errorf("折叠引用证据无效：%s", n.Path)
			}
		}
		allocated, apparent := int64(0), int64(0)
		for _, child := range n.Children {
			allocated += child.Allocated
			apparent += child.Apparent
		}
		if n.Allocated < allocated || n.Apparent < apparent || n.Files < 0 || n.Errors < 0 {
			return fmt.Errorf("增量扫描汇总不一致：%s", n.Path)
		}
		var devices int64
		for _, v := range n.DeviceAllocated {
			if v < 0 {
				return fmt.Errorf("设备用量不一致：%s", n.Path)
			}
			devices += v
		}
		if n.DeviceAllocated != nil && devices != n.Allocated {
			return fmt.Errorf("目录与设备用量不一致：%s", n.Path)
		}
	}
	return nil
}
