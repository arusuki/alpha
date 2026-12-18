'use strict';
// Create mock server totals for UI tests with synthetic full-tree fixtures.
const Usage = require('../dist/usage.js');
const {restore,ownerOf,UNASSIGNED} = Usage;
const parentPath = path => path === '/' ? null : path.slice(0, path.lastIndexOf('/')) || '/';
const filesystemEntrances = data => new Set(['/', ...data.filesystems.map(fs => fs.mount)]);
function build(data) {
  const nodes = new Map(), containers = new Map(), owners = new Map();
  for (const c of data.containers) {
    const owner = ownerOf(c);
    const row = {container:c, owner, exclusive:0, shared:0, known:false, partial:false};
    containers.set(c.id, row);
    if (!owners.has(owner)) owners.set(owner, {owner, bytes:0, shared:0, containers:[], partial:false, known:false});
    owners.get(owner).containers.push(c.id);
  }
  const stack = [data.tree];
  while (stack.length) {
    const node = stack.pop(); nodes.set(node.path, node);
    for (const child of node.children) stack.push(child);
  }
  const {claims,resources} = resourceClaims(data,nodes,containers);
  // Reverse DFS once for both completeness and bottom-up byte accounting.
  const ordered = [...nodes.values()].reverse();
  const incomplete = incompleteNodes(ordered,nodes);
  const model = restore({nodes,containers,owners,incomplete});
  model.attributionLimited = data.scan.lazy_accounting_limited || data.scan.omitted_references > 0;
  checkCoverage(model,resources);
  return Object.assign(model,aggregate(model,ordered,claims));
}
function resourceClaims(data,nodes,containers) {
  const resources = new Map();
  function addResource(path, ids) {
    if (!path) return;
    if (!resources.has(path)) resources.set(path, new Set());
    for (const id of ids) if (containers.has(id)) resources.get(path).add(id);
  }
  const entrances = filesystemEntrances(data);
  for (const r of data.resources) if (!(entrances.has(r.path) && r.kinds.includes('bind'))) addResource(r.path, r.containers);
  const membership = new Map();
  function members(path) {
    if (!path || path === '@root') return new Set();
    if (membership.has(path)) return membership.get(path);
    const ids = new Set(members(parentPath(path)));
    for (const id of resources.get(path) || []) ids.add(id);
    membership.set(path, ids);
    return ids;
  }
  const {inspect} = restore({nodes,incomplete:new Set()});
  const claims = new Map(), references = [];
  for (const node of nodes.values()) {
    claims.set(node.path, members(node.path));
    if (node.kind === 'reference') references.push(node);
  }
  // Propagate alias membership through the target subtree and any hard-link
  // references inside it. Requeue changed references until no claims change.
  while (references.length) {
    const reference = references.pop(), target = inspect(reference.path).node;
    if (!target) continue;
    const incoming = claims.get(reference.path), pending = [target];
    while (pending.length) {
      const node = pending.pop(), existing = claims.get(node.path);
      if ([...incoming].every(id => existing.has(id))) continue;
      claims.set(node.path, new Set([...existing, ...incoming]));
      if (node.kind === 'reference') references.push(node);
      for (const child of node.children) pending.push(child);
    }
  }
  return {claims,resources};
}
function incompleteNodes(ordered,nodes) {
  const incomplete = new Set();
  const {inspect} = restore({nodes,incomplete});
  for (const node of ordered) {
    if (node.scanning || node.size_unknown || node.errors || node.excluded_entries || ['excluded','unreadable'].includes(node.kind) || (node.kind === 'reference' && !inspect(node.path).node) || node.children.some(child => incomplete.has(child.path))) incomplete.add(node.path);
  }
  return incomplete;
}
function checkCoverage({containers,inspect,attributionLimited},resources) {
  for (const [path, ids] of resources) {
    const status = inspect(path);
    for (const id of ids) {
      const row = containers.get(id);
      row.known = row.known || status.known;
      row.partial = row.partial || status.partial;
    }
  }
  for (const row of containers.values()) {
    if (!row.container.upper_path || row.container.mounts.some(m => ['bind','volume'].includes(m.type) && !m.source)) row.partial = true;
    const layer = row.container.writable_layer;
    row.writable = {...layer, known:layer.allocated != null};
    if (attributionLimited || row.writable.status !== 'complete') row.partial = true;
  }
}
function aggregate({containers,owners,nodes},ordered,claims) {
  let exclusive = 0, shared = 0, crossOwner = 0, unrelated = 0;
  const host = new Map();
  for (const node of ordered) {
    const ids = claims.get(node.path);
    // Residual includes directory metadata and all omitted descendants.
    const bytes = Math.max(0, node.allocated - node.children.reduce((sum, child) => sum + child.allocated, 0));
    // Use the same resolved claims as the totals, including container aliases
    // into host paths. Parents retain only their unclaimed bytes and children.
    host.set(node.path, {
      allocated: (ids.size ? 0 : bytes) + node.children.reduce((sum, child) => sum + host.get(child.path).allocated, 0),
      apparent: (ids.size ? 0 : Math.max(0,node.apparent-node.children.reduce((sum, child) => sum+child.apparent,0))) + node.children.reduce((sum, child) => sum+host.get(child.path).apparent,0),
      visible: !ids.size || node.children.some(child => host.get(child.path).visible)
    });
    if (!ids.size) unrelated += bytes;
    else {
      const isShared = ids.size > 1;
      if (isShared) shared += bytes; else exclusive += bytes;
      const ownerIDs = new Set();
      for (const id of ids) {
        const row = containers.get(id);
        row[isShared ? 'shared' : 'exclusive'] += bytes;
        ownerIDs.add(row.owner);
      }
      // Unlabelled containers are not assumed to belong to the same person.
      if (ownerIDs.size === 1 && (!ownerIDs.has(UNASSIGNED) || ids.size === 1)) owners.get([...ownerIDs][0]).bytes += bytes;
      else {
        crossOwner += bytes;
        for (const owner of ownerIDs) owners.get(owner).shared += bytes;
      }
    }
  }
  for (const row of containers.values()) {
    const owner = owners.get(row.owner);
    owner.partial = owner.partial || row.partial;
    owner.known = owner.known || row.known;
  }
  return {exclusive,shared,crossOwner,unrelated,host};
}
module.exports = {...Usage,build};
