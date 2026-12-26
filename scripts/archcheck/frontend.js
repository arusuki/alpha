// Scan scripts as data. Resolve bindings across the selected tree before linking calls.
'use strict';
const fs = require('fs');
const acorn = require('../../bin/arch-tools/acorn.js');
const {bindings, functions, key, line} = require('./scope.js');
const {surfaces, collectTables} = require('./surfaces.js');
const {requests} = require('./requests.js');
const {linkLifecycle} = require('./lifecycle.js');

const controls = new Set(['IfStatement', 'ForStatement', 'ForOfStatement', 'ForInStatement',
  'WhileStatement', 'DoWhileStatement', 'SwitchStatement', 'CatchClause', 'ConditionalExpression']);
const mutators = new Set(['push', 'pop', 'shift', 'unshift', 'splice', 'sort', 'reverse',
  'fill', 'copyWithin', 'set', 'add', 'delete', 'clear']);

function parse(file) {
  const ast = acorn.parse(fs.readFileSync(file, 'utf8'), {
    ecmaVersion: 'latest', locations: true, sourceType: 'module'
  });
  const report = {file, exposed: [], bindingsUsed: [], metrics: [], hooks: [], writes: [],
    calls: [], objects: [], registrations: [], exports: [], arithmetic: [], exportDetails: [],
    registries: [], topDecls: [], packedLines: [], polls: [], domWrites: []};
  return {ast, file, report, network: new Set()};
}

function statementCounts(n, fn, packed) {
  if (!['Program', 'BlockStatement', 'SwitchCase'].includes(n.type)) return;
  const counts = new Map();
  for (const stmt of n.body || n.consequent) {
    const i = line(stmt);
    if (stmt.type === 'EmptyStatement' || i !== stmt.loc.end.line) continue;
    const count = (counts.get(i) || 0) + 1;
    counts.set(i, count);
    if (count > (packed.get(i)?.count || 1)) packed.set(i, {line: i, count, fn});
  }
}

function metrics(unit, scope) {
  const names = new Map(), owners = new Map(), depth = new WeakMap(), packed = new Map();
  for (const n of unit.nodes) {
    const p = scope.parent(n);
    if (functions.has(n.type) || n === unit.ast) {
      const id = n.id || p?.id || p?.key;
      const outer = owners.get(scope.owner(p));
      let name = id?.name ? unit.file + '/' + id.name : outer ? outer.Name + '@func' : unit.file;
      const times = (names.get(name) || 0) + 1;
      names.set(name, times);
      if (times > 1) name += '@' + times;
      owners.set(n, {Name: name, Line: line(n), End: n.loc.end.line, Depth: 0, Deepest: 0, Complexity: 1});
    }
    const m = owners.get(scope.owner(n));
    statementCounts(n, m.Name, packed);
    let d = functions.has(n.type) ? 0 : depth.get(p) || 0;
    if (controls.has(n.type)) {
      if (n.type !== 'SwitchStatement') m.Complexity++;
      if (!(p.type === 'IfStatement' && p.alternate === n && n.type === 'IfStatement')) d++;
      if (d > m.Depth) {
        m.Depth = d;
        m.Deepest = line(n);
      }
    }
    if ((n.type === 'SwitchCase' && n.test) || n.type === 'LogicalExpression') m.Complexity++;
    depth.set(n, d);
  }
  unit.label = n => owners.get(n).Name;
  unit.report.metrics = [...owners.values()];
  unit.report.packedLines = [...packed.values()].sort((a, b) => a.line - b.line);
}

function expose(unit, api) {
  const declarations = unit.ast.body.filter(s => s.type === 'VariableDeclaration' && s.kind === 'const');
  for (const {id, init} of declarations.flatMap(s => s.declarations)) {
    if (id.type === 'ObjectPattern' && init?.type === 'Identifier') {
      for (const p of id.properties) if (p.value?.type === 'Identifier')
        unit.report.exposed.push([p.value.name, '', line(p)]);
    }
    if (id.type !== 'Identifier') continue;
    if (init?.type === 'ObjectExpression') unit.report.exposed.push([id.name, '', line(id)]);
    if (init?.type !== 'CallExpression' || !functions.has(init.callee.type)) continue;
    const surface = api.shape(init);
    if (surface.partial) continue;
    for (const [name, item] of surface.fields)
      unit.report.exposed.push([id.name, name, line(item)]);
    if (!surface.fields.size) unit.report.exposed.push([id.name, '', line(id)]);
  }
}

function reads(unit, scope, api) {
  const {bindingsUsed, topDecls} = unit.report;
  for (const n of unit.nodes) {
    if (!scope.globalRead(n)) continue;
    const p = scope.parent(n);
    if (p.type === 'VariableDeclarator' && p.id.type === 'ObjectPattern') {
      for (const item of p.id.properties)
        bindingsUsed.push([n.name, item.computed ? null : key(item.key)]);
    } else {
      const field = p.type === 'MemberExpression' && p.object === n ? scope.field(p) : null;
      bindingsUsed.push([n.name, field]);
    }
    const global = scope.globalObject(p);
    if (global && scope.parent(p)?.left !== p) bindingsUsed.push([global, null]);
  }
  if (!unit.classic) return;
  const used = new Set(bindingsUsed.map(([name]) => name));
  for (const [name, {id, kind, init}] of unit.top) {
    if (kind === 'class') continue;
    const factory = init?.type === 'CallExpression' && functions.has(init.callee.type)
      && !api.shape(init).partial;
    topDecls.push({name, kind, line: line(id), localRead: used.has(name), factory});
  }
}

function domId(n, scope) {
  const call = scope.value(n);
  if (call?.type !== 'CallExpression') return;
  const callee = scope.path(call.callee);
  if (callee !== '$' && callee !== 'document.getElementById') return;
  const id = scope.value(call.arguments[0])?.value;
  if (typeof id === 'string') return id;
}

function writes(unit, scope, api, n, fn) {
  const {writes, domWrites, arithmetic} = unit.report;
  function record(target) {
    const path = scope.path(target);
    if (path.includes('.')) writes.push([fn, path, line(n)]);
    if (target.type !== 'MemberExpression') return;
    const id = domId(target.object, scope), field = scope.field(target);
    if (id && field) domWrites.push([fn, '#' + id + '.' + field, line(n)]);
  }
  if (n.type === 'AssignmentExpression') {
    record(n.left);
    if (['+=', '-=', '*=', '/=', '%='].includes(n.operator))
      arithmetic.push([fn, n.left.type === 'MemberExpression' ? scope.field(n.left) : key(n.left), line(n)]);
  }
  if (n.type === 'UpdateExpression' || n.type === 'UnaryExpression' && n.operator === 'delete')
    record(n.argument);
  if (n.type !== 'CallExpression' || n.callee.type !== 'MemberExpression') return;
  const method = scope.field(n.callee);
  if (mutators.has(method)) record(n.callee.object);
  if (['replaceChildren', 'append', 'prepend', 'reset', 'showModal', 'close'].includes(method)
      && domId(n.callee.object, scope)) record(n.callee);
  if (api.assignment(n)) {
    const [target, ...sources] = n.arguments;
    const dest = scope.path(target);
    if (!dest) return;
    for (const obj of sources) for (const p of obj.properties || [])
      if (p.key) writes.push([fn, dest + '.' + key(p.key), line(p)]);
  }
}

function collect(unit, scope, api) {
  metrics(unit, scope);
  expose(unit, api);
  reads(unit, scope, api);
  const request = requests(scope);
  for (const n of unit.nodes) {
    const owner = scope.owner(n), fn = unit.label(owner);
    writes(unit, scope, api, n, fn);
    if (n.type === 'ObjectExpression') {
      const fields = n.properties.filter(p => p.type === 'Property');
      const calculated = fields.filter(p => p.value.type === 'BinaryExpression' &&
        ['+', '-', '*', '/', '%'].includes(p.value.operator)).map(p => key(p.key));
      unit.report.objects.push([fn, fields.map(p => key(p.key)), line(n), calculated]);
    }
    if (n.type === 'CallExpression' && request(n, fn, unit.report.calls))
      unit.network.add(owner);
  }
}

const units = process.argv.slice(2).map(parse);
const scope = bindings(units);
const api = surfaces(units, scope);
for (const unit of units) collect(unit, scope, api);
collectTables(units, scope, api);
linkLifecycle(units, scope, api);
process.stdout.write(JSON.stringify(units.map(u => u.report)));
