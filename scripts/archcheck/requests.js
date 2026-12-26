'use strict';
const {key, line} = require('./scope.js');

const methods = new Set(['get', 'put', 'post', 'patch', 'delete']);
const collections = new Set(['Map', 'WeakMap', 'Set', 'WeakSet', 'URLSearchParams', 'Headers', 'FormData']);

function requests(scope) {
  const {value, resolve, field, builtin, result} = scope;

  function verbs(method, options, branch) {
    if (method === 'apiURL') return [];
    if (methods.has(method)) return [method.toUpperCase()];
    if (!options) return ['GET'];
    const obj = value(options);
    if (obj.type !== 'ObjectExpression') return ['?'];
    for (const p of obj.properties.slice().reverse()) {
      if (p.type === 'SpreadElement' || p.computed) return ['?'];
      if (key(p.key) !== 'method') continue;
      const v = value(p.value);
      if (v.type !== 'ConditionalExpression') return [verb(v)];
      if (branch && v.test.type === 'Identifier' && v.test.name === branch.name)
        return [verb(v[branch.arm])];
      return [verb(v.consequent), verb(v.alternate)];
    }
    return ['GET'];
  }

  function verb(n) {
    const literal = value(n)?.value;
    return typeof literal === 'string' ? literal.toUpperCase() : '?';
  }

  function url(n, params, depth = 0) {
    if (!n || depth > 10) return '{}';
    if (n.type === 'Identifier' && params?.has(resolve(n))) return params.get(resolve(n));
    n = value(n);
    const expand = part => url(part, params, depth + 1);
    if (n.type === 'Literal' && typeof n.value === 'string') return n.value;
    if (n.type === 'BinaryExpression' && n.operator === '+') return expand(n.left) + expand(n.right);
    if (n.type === 'TemplateLiteral') return n.quasis.map((q, i) =>
      q.value.cooked + (i < n.expressions.length ? expand(n.expressions[i]) : '')).join('');
    if (!params && n.type === 'CallExpression') {
      const fn = value(n.callee), body = result(fn);
      if (body?.type === 'TemplateLiteral' && fn.params.every(p => p.type === 'Identifier')) {
        const args = fn.params.map((p, i) => [resolve(p), expand(n.arguments[i])]);
        return url(body, new Map(args), depth + 1);
      }
    }
    return '{}';
  }

  function routes(arg, emit, prefix = '', branch, depth = 0) {
    if (!arg || depth > 10) return;
    arg = value(arg);
    if (arg.type === 'CallExpression' && arg.callee.name === 'apiURL')
      return routes(arg.arguments[0], emit, prefix, branch, depth + 1);
    if (arg.type === 'ConditionalExpression') {
      for (const arm of ['consequent', 'alternate'])
        routes(arg[arm], emit, prefix, {name: arg.test.name, arm}, depth + 1);
      return;
    }
    if (arg.type === 'BinaryExpression' && arg.operator === '+' &&
        value(arg.right).type === 'ConditionalExpression')
      return routes(arg.right, emit, prefix + url(arg.left), branch, depth + 1);
    const path = (prefix + url(arg)).split('?')[0];
    if (path.startsWith('/api/')) emit(path, branch);
  }

  function collection(n) {
    const obj = value(n);
    return obj.type === 'NewExpression' && collections.has(obj.callee.name) && builtin(obj.callee, obj.callee.name);
  }

  return function request(n, fn, calls) {
    const c = n.callee;
    const method = c.type === 'MemberExpression' ? field(c) : c.name;
    if (methods.has(method)) {
      if (c.object && collection(c.object)) return false;
    } else if (!['api', 'apiURL', 'fetch', 'request'].includes(method)) return false;
    let network = builtin(c, 'fetch') || scope.globalObject(c) === 'fetch';
    routes(n.arguments[0], (path, branch) => {
      const choices = verbs(method, n.arguments[1], branch);
      calls.push([fn, path, line(n), choices]);
      if (choices.length && !resolve(c)) network = true;
    });
    return network;
  };
}

module.exports = {requests};
