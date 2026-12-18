'use strict';
const Usage = (() => {
  const UNASSIGNED = '';
  const ownerOf = c => typeof c.owner === 'string' && c.owner.trim() && c.owner.trim() !== '未标注' ? c.owner.trim() : UNASSIGNED;
  const parentPath = path => path === '/' ? null : path.slice(0, path.lastIndexOf('/')) || '/';
  const filesystemEntrances = data => new Set(['/', ...data.filesystems.map(fs => fs.mount)]);
  function restore(model) {
    model.inspect = path => {
      const node = resolveNode(model.nodes,path);
      return {node, known:!!node && !['excluded','unreadable'].includes(node.kind), partial:!node || model.incomplete.has(node.path)};
    };
    return model;
  }
  function resolveNode(nodes,path) {
    let node = nodes.get(path);
    const seen = new Set();
    while (node && node.kind === 'reference') {
      if (seen.has(node.path)) return null;
      seen.add(node.path); node = nodes.get(node.reference);
    }
    return node;
  }
  // Sources are reference ranges, not additive slices of container usage.
  function sources(data, model, container) {
    const result = [{label:'可写层', path:container.upper_path, destination:'/', type:'writable', hint:'容器内未挂载的写入'}];
    const entrances = filesystemEntrances(data);
    for (const m of container.mounts) {
      const accessOnly = m.type === 'bind' && entrances.has(m.source);
      result.push({label:m.destination, path:['bind','volume'].includes(m.type) ? m.source : null, destination:m.destination, type:m.type, accessOnly, hint:accessOnly ? '宿主机分区入口访问引用 · 不计入容器用量' : `${m.type} · ${m.rw ? '读写' : '只读'}`});
    }
    const logs = new Set(data.resources.filter(r => r.kinds.includes('container-data') && r.containers.includes(container.id)).map(r => r.path));
    if (container.log_path) logs.add(parentPath(container.log_path));
    for (const path of logs) result.push({label:'日志与元数据', path, destination:path, type:'logs', hint:'宿主机路径 · 包括轮转日志'});
    return result.map(source => ({...source, ...model.inspect(source.path)}));
  }
  function hostSources(data, model) {
    return [
      {label:'Host · 未关联容器',type:'host',hostOnly:true,hint:'仅展示未被容器引用的空间'},
      {label:'全部已扫描目录',type:'host',hostOnly:false,hint:'包含容器数据，按物理路径浏览'}
    ].map(source => ({...source,path:data.tree.path,destination:'扫描范围',bytes:source.hostOnly ? model.unrelated : data.tree.allocated,...model.inspect(data.tree.path)}));
  }
  function directorySize(model, node, hostOnly = false) {
    return hostOnly ? model.host.get(node.path) : node;
  }
  function directoryEntries(model, node, hostOnly = false) {
    const size = n => directorySize(model,n,hostOnly);
    // Bind mounts can point at one file rather than a directory.
    if (!['directory','root'].includes(node.kind)) return [{name:node.name,path:node.path,bytes:size(node).allocated,kind:node.kind,...model.inspect(node.path)}];
    const entries = node.children.filter(child => !hostOnly || size(child).visible).map(child => {
      const status = model.inspect(child.path);
      const prefix = node.path.replace(/\/$/,'') + '/';
      return {name:node.kind === 'root' ? child.path : child.path.startsWith(prefix) ? child.path.slice(prefix.length) : child.name, path:child.path, bytes:status.known && !child.size_unknown ? size(child).allocated : null, kind:child.kind, ...status,known:status.known && !child.size_unknown};
    });
    const residual = Math.max(0, size(node).allocated - node.children.reduce((sum, child) => sum + (child.size_unknown ? 0 : size(child).allocated), 0));
    const pending = !!(node.omitted_entries || node.size_unknown || node.scanning);
    if (residual || pending) entries.push({name:pending ? '子目录待分析的历史占用' : '目录自身及其他已统计空间', bytes:node.size_unknown ? null : residual, kind:'residual', known:!node.size_unknown, partial:pending, pending, node:null});
    return entries.sort((a,b) => Number(b.known)-Number(a.known) || (b.bytes || 0)-(a.bytes || 0) || a.name.localeCompare(b.name,'zh-CN'));
  }
  // Bound each chart view; its group tile opens the remaining small entries.
  function mapEntries(entries, limit = 48) {
    const positive = entries.map((entry,index) => ({...entry,index:entry.index == null ? index : entry.index})).filter(e => e.bytes > 0);
    if (positive.length <= limit) return positive;
    return [...positive.slice(0,limit-1), {name:`其他 ${positive.length-limit+1} 项`, kind:'group', bytes:positive.slice(limit-1).reduce((sum,e) => sum+e.bytes,0), index:-1}];
  }
  // Balanced binary partition: area always represents allocated bytes.
  function treemap(entries, width = 100, height = 60) {
    const result = [];
    function split(items,x,y,w,h) {
      if (!items.length) return;
      if (items.length === 1) { result.push({...items[0],x,y,w,h}); return; }
      const total = items.reduce((sum,e) => sum+e.bytes,0);
      let pivot = 1, left = items[0].bytes;
      while (pivot < items.length-1 && Math.abs(left+items[pivot].bytes-total/2) < Math.abs(left-total/2)) left += items[pivot++].bytes;
      const ratio = left/total;
      if (w >= h) { split(items.slice(0,pivot),x,y,w*ratio,h); split(items.slice(pivot),x+w*ratio,y,w*(1-ratio),h); }
      else { split(items.slice(0,pivot),x,y,w,h*ratio); split(items.slice(pivot),x,y+h*ratio,w,h*(1-ratio)); }
    }
    split(entries.filter(e => e.bytes > 0),0,0,width,height);
    return result;
  }
  return {restore, ownerOf, UNASSIGNED, sources, hostSources, directorySize, directoryEntries, mapEntries, treemap};
})();
if (typeof module !== 'undefined' && module.exports) module.exports = Usage;
