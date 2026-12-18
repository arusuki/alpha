'use strict';
// Validate a complete scan before computing usage from it.
const SnapshotData = (() => {
  function validate(data, report = () => {}) {
    if (!data || data.schema_version !== 6 || !data.tree || !Array.isArray(data.containers) || !Array.isArray(data.resources) || !Array.isArray(data.filesystems) || !Array.isArray(data.warnings)) throw Error('这不是受支持的 project alpha 快照，请使用新的数据目录重新扫描。');
    if (!data.scan || !Number.isSafeInteger(data.scan.omitted_references) || data.scan.omitted_references < 0 || !Number.isSafeInteger(data.revision) || data.revision < 0) throw Error('扫描统计或版本格式无效。');
    validateDocker(data.docker);
    const count = validateTree(data.tree, report);
    for (const r of data.resources) if (!r || typeof r.path !== 'string' || !Array.isArray(r.kinds) || !Array.isArray(r.containers)) throw Error('挂载源格式无效。');
    const ids = new Set();
    for (const c of data.containers) validateContainer(c, ids);
    for (const disk of data.filesystems) validateDisk(disk);
    for (const w of data.warnings) if (!w || typeof w.message !== 'string') throw Error('扫描警告格式无效。');
    report({stage:'validate',done:count,total:count,unit:'节点',detail:'目录、容器、挂载与容量校验完成'});
    return data;
  }

  const bytes = x => typeof x === 'number' && Number.isFinite(x) && x >= 0;
  function validEngine(d) {
    return d && typeof d.id === 'string' && d.id &&
      typeof d.endpoint === 'string' && d.endpoint.startsWith('unix:///') &&
      typeof d.root === 'string' && d.root.startsWith('/') &&
      typeof d.root_canonical === 'string' && d.root_canonical.startsWith('/');
  }
  function validateDocker(docker) {
    if (!docker || typeof docker !== 'object' || Array.isArray(docker) ||
        (Object.keys(docker).length && !validEngine(docker))) throw Error('Docker 身份或数据目录格式无效。');
    if (docker.is_rootless !== undefined && typeof docker.is_rootless !== 'boolean') throw Error('Docker 引擎类型无效。');
    if ('rootless' in docker) {
      const d = docker.rootless;
      if (!validEngine(d) || d.rootless || d.is_rootless !== true || d.id === docker.id) throw Error('rootless Docker 身份无效。');
    }
  }
  function validateTree(root, report) {
    report({stage:'validate',done:0,total:null,unit:'节点',detail:'校验目录树结构与空间汇总'});
    const stack = [[root, 0]], paths = new Set();
    let count = 0;
    while (stack.length) {
      const [n, depth] = stack.pop();
      if (!n || typeof n.path !== 'string' || typeof n.name !== 'string' || !bytes(n.allocated) || !bytes(n.apparent) || !bytes(n.files) || !bytes(n.errors) || !Array.isArray(n.children) || paths.has(n.path) || depth > 256 || ++count > 250000) throw Error('目录树结构无效，或超过 25 万节点 / 256 层限制。');
      paths.add(n.path);
      validateTotals(n);
      if (count % 1024 === 0) report({stage:'validate',done:count,total:null,unit:'节点',detail:'校验目录树结构与空间汇总',current:n.path});
      for (const c of n.children) stack.push([c, depth+1]);
    }
    return count;
  }
  function validateTotals(n) {
    if (n.omitted_reference_targets !== undefined && (!Array.isArray(n.omitted_reference_targets) || n.omitted_reference_targets.some((p,i,a) => typeof p !== 'string' || !p.startsWith('/') || (i > 0 && p <= a[i-1])))) throw Error('折叠引用证据无效。');
    if ((n.omitted_references || 0) > n.children.reduce((sum,c) => sum + (c?.omitted_references || 0),0) && !n.omitted_reference_targets?.length) throw Error('折叠引用缺少目标证据，请使用新的数据目录重新扫描。');
    if (n.children.reduce((sum, c) => sum + (c && c.allocated || 0), 0) > n.allocated || n.children.reduce((sum, c) => sum + (c && c.apparent || 0), 0) > n.apparent) throw Error('扫描汇总与子目录用量不一致，无法可靠计算容器归属。');
  }
  function validateContainer(c, ids) {
    if (!c || typeof c.id !== 'string' || ids.has(c.id) || typeof c.name !== 'string' || !Array.isArray(c.mounts) || (c.upper_path != null && typeof c.upper_path !== 'string') || (c.log_path != null && typeof c.log_path !== 'string') || (c.size_rw != null && !bytes(c.size_rw))) throw Error('容器格式无效。');
    if (c.rootless !== undefined && typeof c.rootless !== 'boolean' || c.origin_container_id !== undefined && (!c.rootless || !/^[a-f0-9]{64}$/.test(c.origin_container_id))) throw Error('容器创建来源格式无效。');
    ids.add(c.id);
    validateLayer(c.writable_layer);
    for (const m of c.mounts) if (!m || typeof m.type !== 'string' || typeof m.destination !== 'string' || (m.source != null && typeof m.source !== 'string')) throw Error('容器挂载格式无效。');
  }
  function validateLayer(w) {
    if (!w || !['complete','partial','unreadable','excluded','unavailable'].includes(w.status) || (w.allocated !== null && !bytes(w.allocated)) || (w.apparent !== null && !bytes(w.apparent)) || typeof w.permission_denied !== 'boolean' || (w.reason != null && typeof w.reason !== 'string')) throw Error('可写层统计格式无效。');
  }
  function validateDisk(d) {
    if (!d || !bytes(d.total) || !bytes(d.used) || !bytes(d.available) || (d.scanned !== null && !bytes(d.scanned)) || (d.unexplained !== null && !Number.isFinite(d.unexplained))) throw Error('文件系统容量格式无效。');
    if (d.block_device !== undefined && typeof d.block_device !== 'string' || d.physical_disks !== undefined && (!Array.isArray(d.physical_disks) || d.physical_disks.some(p => !p || typeof p.device !== 'string' || !p.device.startsWith('/dev/') || typeof p.model !== 'string'))) throw Error('文件系统磁盘信息格式无效。');
  }
  return {validate};
})();
