// Resolve object literals and factory results without executing application code.
'use strict';
const {functions, key, line} = require('./scope.js');

function surfaces(units, scope) {
  const {value, resolve, field, globalObject, builtin, parent, result} = scope;
  const names = new Map(), definitions = [], additions = [];

  function moduleName(n) {
    const ref = value(n);
    if (ref?.type === 'Identifier' && !resolve(ref) && names.has(ref.name)) return ref.name;
    return globalObject(ref);
  }

  function property(object, name, depth = 0) {
    if (depth > 12) return;
    const exports = names.get(moduleName(object));
    if (exports) {
      if (exports.length !== 1) return;
      return exports[0].fields.get(name);
    }
    return shape(object, depth + 1).fields.get(name);
  }

  function callable(n, depth = 0) {
    if (depth > 12) return;
    const ref = value(n);
    if (functions.has(ref?.type)) return ref;
    if (ref?.type === 'MemberExpression')
      return callable(property(ref.object, field(ref), depth + 1), depth + 1);
  }

  function literal(n, depth = 0) {
    if (depth > 12) return;
    const ref = value(n);
    if (ref?.type === 'ObjectExpression') return ref;
    if (ref?.type === 'CallExpression')
      return literal(result(callable(ref.callee, depth + 1)), depth + 1);
  }

  function shape(n, depth = 0) {
    const fields = new Map();
    const obj = literal(n, depth);
    if (!obj) return {fields, partial: true};
    let partial = false;
    for (const p of obj.properties) {
      if (p.type === 'SpreadElement') {
        const extra = shape(p.argument, depth + 1);
        for (const [name, item] of extra.fields) fields.set(name, item);
        partial ||= extra.partial;
      } else {
        const name = p.computed ? value(p.key)?.value : key(p.key);
        if (name == null) partial = true;
        else fields.set(String(name), p.value);
      }
    }
    return {fields, partial};
  }

  function conditional(n) {
    for (let p = parent(n); p && !functions.has(p.type); p = parent(p))
      if (['IfStatement', 'ConditionalExpression', 'SwitchCase', 'LogicalExpression'].includes(p.type)) return true;
    return false;
  }

  function assignment(n) {
    const c = n.callee;
    return c?.type === 'MemberExpression' && builtin(c.object, 'Object') && field(c) === 'assign';
  }

  for (const unit of units) for (const n of unit.nodes) {
    if (n.type === 'CallExpression' && assignment(n)) additions.push(n);
    if (n.type !== 'AssignmentExpression') continue;
    const name = globalObject(n.left);
    if (!name) continue;
    const def = {unit, name, node: n, conditional: conditional(n), sources: [n.right], ...shape(n.right)};
    definitions.push(def);
    if (!names.has(name)) names.set(name, []);
    names.get(name).push(def);
  }
  for (const n of additions) {
    const [dest, ...sources] = n.arguments;
    const targets = names.get(moduleName(dest)) || [];
    for (const target of targets) {
      target.sources.push(...sources);
      for (const src of sources) {
        const extra = shape(src);
        extra.fields.forEach((item, name) => target.fields.set(name, item));
        target.partial ||= extra.partial;
      }
    }
  }

  return {moduleName, callable, literal, shape, names, definitions, assignment};
}

const hooks = new Set(['open', 'leave', 'close', 'reset']);

function consumedTables(units, scope, api) {
  const {builtin, field, parent, resolve, value} = scope;
  const consumers = new Map(), consumed = new Set();
  for (const unit of units) for (const n of unit.nodes) {
    if (n.type !== 'CallExpression' || n.callee.type !== 'MemberExpression') continue;
    const c = n.callee;
    if (!builtin(c.object, 'Object') || !['entries', 'values'].includes(field(c))) continue;
    const table = api.literal(n.arguments[0]);
    if (!table) continue;
    const p = parent(n);
    let item;
    if (p.type === 'ForOfStatement' && p.right === n)
      item = p.left.declarations?.[0].id || p.left;
    if (p.type === 'MemberExpression' && field(p) === 'forEach')
      item = api.callable(parent(p).arguments?.[0])?.params[0];
    if (field(c) === 'entries') item = item?.elements?.[1];
    if (item?.type === 'Identifier') consumers.set(resolve(item), table);
  }
  for (const unit of units) for (const n of unit.nodes) {
    if (n.type !== 'CallExpression' || n.callee.type !== 'MemberExpression') continue;
    const target = resolve(value(n.callee.object));
    if (target && consumers.has(target) && hooks.has(field(n.callee))) consumed.add(consumers.get(target));
  }
  return consumed;
}

function collectTables(units, scope, api) {
  const consumed = consumedTables(units, scope, api);
  for (const unit of units) collect(unit, consumed, scope, api);
}

function collect(unit, consumed, scope, api) {
  for (const n of unit.nodes) {
    const fn = unit.label(scope.owner(n));
    if (n.type === 'ObjectExpression') {
      const entries = [];
      for (const p of n.properties) {
        if (p.type !== 'Property') continue;
        const ui = api.moduleName(p.value);
        if (!ui) continue;
        const page = p.computed ? scope.value(p.key)?.value : key(p.key);
        if (page == null) continue;
        entries.push([page, ui, line(p)]);
        unit.report.registrations.push([fn, page, ui, line(p), n.start]);
      }
      if (entries.length) unit.report.registries.push({
        fn, line: line(n), objStart: n.start, lifecycleConsumed: consumed.has(n), entries
      });
    }
    if (n.type !== 'CallExpression') continue;
    const c = scope.value(n.callee);
    if (c.type !== 'MemberExpression' || !hooks.has(scope.field(c))) continue;
    const ui = api.moduleName(c.object);
    if (ui && (/UI$/.test(ui) || api.names.has(ui)))
      unit.report.hooks.push([fn, ui, scope.field(c), line(n)]);
  }
}

module.exports = {surfaces, collectTables};
