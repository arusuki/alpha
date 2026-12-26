'use strict';
const {functions, line, key} = require('./scope.js');

function platformMethod(scope, c) {
  const ref = scope.value(c);
  return scope.globalObject(ref) || (scope.builtin(ref, ref.name) ? ref.name : undefined);
}

function listener(scope, n) {
  const c = n.callee;
  return c.type === 'MemberExpression' && scope.field(c) === 'addEventListener'
    && (scope.builtin(c.object, 'document') || scope.builtin(c.object, 'window'))
    && scope.value(n.arguments[0])?.value === 'visibilitychange';
}

function group(map, key, item) {
  if (!map.has(key)) map.set(key, []);
  map.get(key).push(item);
}

function graph(units, scope, api) {
  const calls = new Map(), sites = new Map(), timers = [], listeners = [], clears = [];
  const network = new Set();
  for (const unit of units) {
    for (const fn of unit.network) network.add(fn);
    for (const n of unit.nodes) {
      if (n.type !== 'CallExpression') continue;
      const owner = scope.owner(n), target = api.callable(n.callee);
      const kind = platformMethod(scope, n.callee);
      if (target) group(sites, target, n);
      group(calls, owner, {node: n, target});
      if (listener(scope, n)) listeners.push(api.callable(n.arguments[1]));
      if (kind === 'clearTimeout' || kind === 'clearInterval') clears.push(n);
      if (kind !== 'setTimeout' && kind !== 'setInterval') continue;
      const timer = {node: n, owner, kind, target: api.callable(n.arguments[0])};
      timers.push(timer);
      group(calls, owner, timer);
    }
  }
  return {calls, sites, timers, listeners, clears, network};
}

// A factory's callback parameters belong to the invocation, not its source file.
function instance(scope, api, factory, site) {
  const args = new Map();
  factory?.params.forEach((param, i) => {
    const arg = site.arguments[i];
    if (param.type === 'Identifier') args.set(scope.resolve(param), arg);
    if (param.type === 'ObjectPattern') {
      const {fields} = api.shape(arg);
      for (const p of param.properties) if (p.value?.type === 'Identifier')
        args.set(scope.resolve(p.value), fields.get(key(p.key)));
    }
  });
  function bound(n) {
    const ref = scope.value(n);
    if (ref?.type === 'MemberExpression' && args.has(scope.resolve(ref.object)))
      return api.shape(args.get(scope.resolve(ref.object))).fields.get(scope.field(ref));
    return args.get(scope.resolve(ref)) || ref;
  }
  return {factory, site, bound};
}

function instances(timer, g, scope, api) {
  for (let fn = timer.owner; functions.has(fn.type); fn = scope.owner(scope.parent(fn))) {
    if (!api.literal(scope.result(fn))) continue;
    const sites = g.sites.get(fn) || [];
    if (sites.length) return sites.map(site => instance(scope, api, fn, site));
  }
  return [instance(scope, api)];
}

function sameInstance(object, ctx, scope, api) {
  const ref = scope.value(object);
  if (ref === ctx.site) return true;
  const defs = api.names.get(api.moduleName(ref)) || [];
  return defs.some(def => def.sources.some(n => scope.value(n) === ctx.site));
}

function reachable(roots, g, ctx, scope, api, synchronous = false) {
  const reached = new Set(roots.filter(Boolean));
  for (const fn of reached) {
    for (const call of g.calls.get(fn) || []) {
      if (synchronous && (call.kind || guarded(call.node, ctx, scope, api))) continue;
      const c = call.kind ? call.node.arguments[0] : call.node.callee;
      const target = call.target || api.callable(ctx.bound(c));
      if (!target) continue;
      // A visibility listener may pause just one of several factory instances.
      if (ctx.site && c.type === 'MemberExpression' && scope.owner(scope.parent(target)) === ctx.factory
          && !sameInstance(c.object, ctx, scope, api)) continue;
      reached.add(target);
    }
  }
  return reached;
}

function handle(n, scope) {
  const path = [];
  const seen = new Set();
  while (n && !seen.has(n)) {
    seen.add(n);
    if (n.type === 'Identifier') {
      const binding = scope.resolve(n), init = binding?.init;
      if (!['Identifier', 'MemberExpression'].includes(init?.type))
        return {binding, text: [n.name, ...path].join('.')};
      n = init;
      continue;
    }
    if (n.type !== 'MemberExpression') return;
    const field = scope.field(n);
    if (field == null) return;
    path.unshift(field);
    n = n.object;
  }
}

function timerHandle(timer, scope) {
  const p = scope.parent(timer.node);
  if (p.type === 'VariableDeclarator') return handle(p.id, scope);
  if (p.type === 'AssignmentExpression') return handle(p.left, scope);
}

function cleared(slot, g, ctx, scope, api) {
  if (!slot || !g.listeners.length) return false;
  const reached = reachable(g.listeners, g, ctx, scope, api, true);
  return g.clears.some(n => {
    if (!reached.has(scope.owner(n)) || guarded(n, ctx, scope, api)) return false;
    const other = handle(n.arguments[0], scope);
    return other?.text === slot.text && other.binding === slot.binding;
  });
}

// Whether taking the given arm entails that the document is visible.
function visible(n, truth, ctx, scope, api, depth = 0) {
  if (!n || depth > 10) return false;
  n = scope.value(n);
  const visit = (next, arm = truth) => visible(next, arm, ctx, scope, api, depth + 1);
  if (n.type === 'UnaryExpression' && n.operator === '!') return visit(n.argument, !truth);
  if (n.type === 'LogicalExpression' && n.operator === (truth ? '&&' : '||'))
    return visit(n.left) || visit(n.right);
  if (n.type === 'CallExpression') return visit(scope.result(api.callable(ctx.bound(n.callee))));
  return !truth && n.type === 'MemberExpression' && scope.builtin(n.object, 'document')
    && scope.field(n) === 'hidden';
}

function guarded(node, ctx, scope, api) {
  const test = (n, arm) => visible(n, arm, ctx, scope, api);
  for (let n = node; n && !functions.has(n.type); n = scope.parent(n)) {
    const p = scope.parent(n);
    if (!p) return false;
    if ((p.type === 'IfStatement' || p.type === 'ConditionalExpression') && p.test !== n
        && test(p.test, p.consequent === n)) return true;
    if (p.type === 'LogicalExpression' && p.right === n && test(p.left, p.operator === '&&')) return true;
    if (p.type !== 'BlockStatement') continue;
    for (const s of p.body) {
      if (s === n) break;
      if (s.type !== 'IfStatement') continue;
      const body = s.consequent;
      const first = body.type === 'BlockStatement' ? body.body[0] : body;
      if (first?.type === 'ReturnStatement' && test(s.test, false)) return true;
    }
  }
  return false;
}

function poll(timer, ctx, g, scope, api) {
  const ref = ctx.bound(timer.node.arguments[0]);
  const cb = timer.target || api.callable(ref);
  const reached = reachable([cb], g, ctx, scope, api);
  if (timer.kind === 'setTimeout' && !reached.has(timer.owner)) return;
  if (!scope.builtin(ref, 'fetch') && ![...reached].some(fn => g.network.has(fn))) return;
  const slot = timerHandle(timer, scope);
  const unit = scope.unit(timer.node), host = ctx.site ? scope.unit(ctx.site) : unit;
  const stopped = cleared(slot, g, ctx, scope, api);
  const gated = timer.kind === 'setTimeout' && guarded(timer.node, ctx, scope, api);
  const target = ctx.site && scope.parent(ctx.site);
  const instanceOf = target?.id?.name || (ctx.site ? host.label(scope.owner(ctx.site)) : null);
  host.report.polls.push({
    fn: unit.label(timer.owner), line: line(ctx.site || timer.node), kind: timer.kind,
    handle: slot?.text || '', guarded: stopped || gated,
    factory: ctx.factory ? unit.label(ctx.factory) : null, instanceOf,
    timer: unit.file + ':' + line(timer.node)
  });
}

function linkLifecycle(units, scope, api) {
  const g = graph(units, scope, api);
  for (const def of api.definitions) {
    const {name, unit, conditional, partial, fields, node} = def;
    const methods = [...fields.keys()];
    const roots = [...fields.values()].map(n => api.callable(n));
    for (const source of def.sources.map(scope.value))
      if (source.type === 'CallExpression') roots.push(api.callable(source.callee));
    const reached = reachable(roots, g, instance(scope, api), scope, api);
    const apiReachable = [...reached].some(fn => g.network.has(fn));
    unit.report.exports.push([name, methods, line(node)]);
    unit.report.exportDetails.push({name, methods, partial, conditional, apiReachable, line: line(node)});
  }
  for (const timer of g.timers) for (const ctx of instances(timer, g, scope, api))
    poll(timer, ctx, g, scope, api);
}

module.exports = {linkLifecycle};
