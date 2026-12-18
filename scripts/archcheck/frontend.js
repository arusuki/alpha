// Parse source without loading application scripts. Keep the scanner runnable
// on the Linux development host, whose Node is older than the frontend.
'use strict';
const {bindings,key,prop}=require('./scope.js');
const fs = require('fs');
const acorn = require('../../bin/arch-tools/acorn.js');
const functions = new Set(['FunctionDeclaration','FunctionExpression','ArrowFunctionExpression']);
const controls = new Set(['IfStatement','ForStatement','ForOfStatement','ForInStatement',
  'WhileStatement','DoWhileStatement','SwitchStatement','CatchClause','ConditionalExpression']);

function analyze(file) {
  const code = fs.readFileSync(file,'utf8');
  const program = acorn.parse(code, {ecmaVersion: 'latest', locations: true, sourceType: 'module'});
  const metrics = [], hooks = [], names = new Map();

  const {path,url}=bindings(program,functions);
  const writes=[], calls=[], objects=[], registrations=[], exports=[], arithmetic=[];
  const uiName=n => n?.type==='MemberExpression' && ['window','globalThis'].includes(n.object.name)
    ? prop(n) : null;
  function write(target,current,line) {
    const field=path(target);
    if(field.includes('.'))writes.push([current.Name,field,line]);
  }
  function request(arg,current,line) {
    if(!arg)return;
    if(arg.type==='ConditionalExpression'){
      request(arg.consequent,current,line);
      request(arg.alternate,current,line);
      return;
    }
    const route=url(arg).split('?')[0];
    if(route.startsWith('/api/'))calls.push([current.Name,route,line]);
  }
  function facts(node,current) {
    const line=node.loc.start.line;
    if(node.type==='AssignmentExpression'){
      write(node.left,current,line);
      const ui=uiName(node.left);
      if(ui)exports.push([ui,(node.right.properties||[]).map(p=>key(p.key)),line]);
      if(['+=','-=','*=','/='].includes(node.operator))arithmetic.push([current.Name,node.left.type==='MemberExpression'?prop(node.left):key(node.left),line]);
    }
    if(node.type==='UpdateExpression'||node.type==='UnaryExpression'&&node.operator==='delete')
      write(node.argument,current,line);
    if(node.type==='ObjectExpression'){
      const fields=node.properties.filter(p=>p.type==='Property');
      const calculated=fields.filter(p=>p.value.type==='BinaryExpression' &&
        ['+','-','*','/','%'].includes(p.value.operator)).map(p=>key(p.key));
      objects.push([current.Name,fields.map(p=>key(p.key)),line,calculated]);
      for(const p of fields){
        const ui=uiName(p.value);
        if(typeof ui==="string")registrations.push([current.Name,key(p.key),ui,p.loc.start.line,node.start]);
      }
    }
    if(node.type!=='CallExpression')return;
    const c=node.callee;
    const method=c.type==='MemberExpression'?prop(c):c.name;
    if(['api','apiURL','fetch','request','get','put','post','patch','delete'].includes(method))
      request(node.arguments[0],current,line);
    if(c.type!=='MemberExpression')return;
    if(['push','pop','shift','unshift','splice','sort','reverse','fill','copyWithin','set','add','delete','clear'].includes(method))
      write(c.object,current,line);
    if(c.object.name==='Object' && method==='assign'){
      const dest=path(node.arguments[0]);
      if(dest)for(const obj of node.arguments.slice(1))for(const p of obj.properties||[])
        if(p.key)writes.push([current.Name,dest+'.'+key(p.key),p.loc.start.line]);
    }
  }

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
    facts(node,current);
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
  return {file, metrics, hooks, writes, calls, objects, registrations, exports, arithmetic};
}

process.stdout.write(JSON.stringify(process.argv.slice(2).map(analyze)));
