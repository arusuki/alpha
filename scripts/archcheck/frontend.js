// Parse source without loading application scripts. Keep the scanner runnable
// on the Linux development host, whose Node is older than the frontend.
'use strict';
const fs = require('fs');
const acorn = require('../../bin/arch-tools/acorn.js');
const functions = new Set(['FunctionDeclaration','FunctionExpression','ArrowFunctionExpression']);
const controls = new Set(['IfStatement','ForStatement','ForOfStatement','ForInStatement',
  'WhileStatement','DoWhileStatement','SwitchStatement','CatchClause','ConditionalExpression']);

function analyze(file) {
  const code = fs.readFileSync(file,'utf8');
  const program = acorn.parse(code, {ecmaVersion: 'latest', locations: true, sourceType: 'module'});
  const metrics = [], hooks = [], names = new Map();

  function scope(name, node) {
    const times = (names.get(name) || 0) + 1;
    names.set(name, times);
    if (times > 1) name += '@'+times;
    const m = {Name: name, Line: node.loc.start.line, End: node.loc.end.line,
               Depth: 0, Deepest: 0, Complexity: 1};
    metrics.push(m);
    return m;
  }

  function walk(node, parent, current, depth) {
    if (!node || !node.type) return;
    if (functions.has(node.type)) {
      const id = node.id || parent.id || parent.key;
      const label = id && id.name ? file+'/'+id.name : current.Name+'@func';
      current = scope(label, node);
      depth = 0;
    }
    if (controls.has(node.type)) {
      if (node.type !== 'SwitchStatement') current.Complexity++;
      if (!(parent.type === 'IfStatement' && parent.alternate === node && node.type === 'IfStatement')) depth++;
      if (depth > current.Depth) {
        current.Depth = depth;
        current.Deepest = node.loc.start.line;
      }
    }
    if ((node.type === 'SwitchCase' && node.test) || node.type === 'LogicalExpression') current.Complexity++;
    if (node.type === 'CallExpression' && node.callee.type === 'MemberExpression') {
      const obj = node.callee.object;
      const method = node.callee.property.name;
      if (obj.type === 'MemberExpression' && obj.object.name === 'window' &&
          /UI$/.test(obj.property.name) && ['open','close','leave','reset'].includes(method)) {
        hooks.push([current.Name,obj.property.name,method,node.loc.start.line]);
      }
    }
    for (const child of Object.values(node)) {
      if (Array.isArray(child)) {
        for (const x of child) walk(x,node,current,depth);
      } else if (child && child.type) {
        walk(child,node,current,depth);
      }
    }
  }
  walk(program, {}, scope(file,program), 0);
  return {file, metrics, hooks};
}

process.stdout.write(JSON.stringify(process.argv.slice(2).map(analyze)));
