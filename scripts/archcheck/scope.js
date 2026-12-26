// Bind identifiers to declarations before following any cross-script references.
'use strict';

const functions = new Set(['FunctionDeclaration', 'FunctionExpression', 'ArrowFunctionExpression']);
const blocks = new Set(['BlockStatement', 'CatchClause', 'ForStatement', 'ForOfStatement',
  'ForInStatement', 'SwitchStatement']);
const key = n => n?.type === 'Identifier' ? n.name : n?.value;
const line = n => n.loc.start.line;

function bindings(units) {
  const globals = new Map(), scopes = new WeakMap(), parent = new WeakMap();
  const owner = new WeakMap(), declared = new WeakSet(), returns = new WeakMap();

  function declare(scope, id, init, kind) {
    if (!id) return;
    if (id.type === 'Identifier') {
      scope.names.set(id.name, {id, init, kind, scope});
      declared.add(id);
    }
    if (id.type === 'AssignmentPattern') declare(scope, id.left, null, kind);
    if (id.type === 'RestElement') declare(scope, id.argument, null, kind);
    for (const n of id.elements || []) declare(scope, n, null, kind);
    for (const p of id.properties || []) declare(scope, p.value || p.argument, null, kind);
  }

  function index(n, outer, scope, fnScope, fn) {
    if (!n?.type) return;
    parent.set(n, outer);
    scope.unit.nodes.push(n);
    if (n.type === 'FunctionDeclaration' || n.type === 'ClassDeclaration')
      declare(scope, n.id, n, n.type === 'FunctionDeclaration' ? 'function' : 'class');
    if (functions.has(n.type)) {
      fn = n;
      fnScope = scope = {unit: scope.unit, outer: scope, names: new Map()};
      if (n.type === 'FunctionExpression') declare(scope, n.id, n, 'function');
      for (const p of n.params) declare(scope, p, null, 'param');
      returns.set(n, []);
    } else if (blocks.has(n.type)) {
      scope = {unit: scope.unit, outer: scope, names: new Map()};
      declare(scope, n.param, null, 'catch');
    }
    scopes.set(n, scope);
    owner.set(n, fn);
    if (n.type === 'ReturnStatement') returns.get(fn).push(n.argument);
    if (n.type === 'VariableDeclaration')
      for (const d of n.declarations)
        declare(n.kind === 'var' ? fnScope : scope, d.id, n.kind === 'const' ? d.init : null, n.kind);
    if (n.type === 'ImportDeclaration')
      for (const p of n.specifiers) declare(scope, p.local, null, 'import');
    for (const child of Object.values(n)) {
      if (Array.isArray(child)) for (const x of child) index(x, n, scope, fnScope, fn);
      else if (child?.type) index(child, n, scope, fnScope, fn);
    }
  }

  for (const unit of units) {
    unit.nodes = [];
    unit.classic = !unit.ast.body.some(n => /^(Import|Export)/.test(n.type));
    const top = {unit, names: new Map()};
    unit.top = top.names;
    index(unit.ast, null, top, top, unit.ast);
    if (unit.classic) for (const [name, binding] of unit.top)
      globals.set(name, globals.has(name) ? null : binding);
  }

  function resolve(n) {
    if (n?.type !== 'Identifier') return;
    const start = scopes.get(n);
    for (let s = start; s; s = s.outer)
      if (s.names.has(n.name)) return s.names.get(n.name);
    if (start.unit.classic) return globals.get(n.name);
  }

  function value(n) {
    const seen = new Set();
    while (n?.type === 'Identifier' && !seen.has(n)) {
      seen.add(n);
      const init = resolve(n)?.init;
      if (!init) break;
      n = init;
    }
    return n;
  }

  function field(n) {
    if (!n.computed) return n.property.name;
    const literal = value(n.property);
    return literal?.type === 'Literal' ? literal.value : undefined;
  }

  function builtin(n, name) {
    return n?.type === 'Identifier' && n.name === name && !resolve(n);
  }

  function browser(n) {
    return builtin(n, 'window') || builtin(n, 'globalThis');
  }

  function globalObject(n) {
    if (n?.type !== 'MemberExpression' || !browser(value(n.object))) return;
    const name = field(n);
    if (typeof name === 'string') return name;
  }

  function path(n, depth = 0) {
    if (!n || depth > 12) return '';
    if (n.type === 'Identifier') {
      const binding = resolve(n);
      if (['Identifier', 'MemberExpression'].includes(binding?.init?.type))
        return path(binding.init, depth + 1);
      if (binding && (binding.scope.outer || !binding.scope.unit.classic)) return '';
      return browser(n) ? '@' : n.name;
    }
    if (n.type !== 'MemberExpression') return '';
    const root = path(n.object, depth + 1), name = field(n);
    if (!root || typeof name !== 'string') return '';
    if (root === '@' && ['location', 'history', 'document', 'navigator'].includes(name)) return '';
    return root === '@' ? name : root + '.' + name;
  }

  function globalRead(n) {
    if (n.type !== 'Identifier' || declared.has(n)) return false;
    const p = parent.get(n);
    if (!p.computed && (p.property === n || p.key === n)) return false;
    if (p.type === 'AssignmentExpression' && p.operator === '=' && p.left === n) return false;
    const b = resolve(n);
    return !b || (!b.scope.outer && b.scope.unit.classic);
  }

  function result(fn) {
    if (!functions.has(fn?.type)) return;
    if (fn.body.type !== 'BlockStatement') return fn.body;
    const args = returns.get(fn);
    if (args.length === 1) return args[0];
  }

  return {resolve, value, field, builtin, globalObject, path, globalRead, result,
          parent: n => parent.get(n), owner: n => owner.get(n), unit: n => scopes.get(n).unit};
}

module.exports = {bindings, functions, key, line};
