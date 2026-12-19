// Lexical bindings for classic browser scripts. Never identify a parameter,
// block-local object or imported binding by the name of a global store.
'use strict';
const key = n => n?.type==='Identifier' ? n.name : n?.value;
const prop = n => n.computed ? n.property.value : n.property.name;

function bindings(program, functions) {
  const scopes=new WeakMap();
  const top=new Map(), declared=new WeakSet();
  function declare(scope,node,value) {
    if (!node) return;
    if (node.type==='Identifier') {scope.set(node.name,value); declared.add(node);}
    if (node.type==='AssignmentPattern') declare(scope,node.left);
    if (node.type==='RestElement') declare(scope,node.argument);
    for (const x of node.elements||[]) declare(scope,x);
    for (const p of node.properties||[]) declare(scope,p.value||p.argument);
  }
  function index(node,scope,fn) {
    if(!node?.type)return;
    if(node.type==='FunctionDeclaration'||node.type==='ClassDeclaration')declare(scope,node.id);
    if(functions.has(node.type)) {
      fn=scope=Object.assign(new Map(),{outer:scope});
      declare(scope,node.id);
      for(const p of node.params)declare(scope,p);
    } else if(['BlockStatement','CatchClause','ForStatement','ForOfStatement','ForInStatement'].includes(node.type)){
      scope=Object.assign(new Map(),{outer:scope});
      declare(scope,node.param);
    }
    scopes.set(node,scope);
    if(node.type==='VariableDeclaration')
      for(const d of node.declarations)declare(node.kind==='var'?fn:scope,d.id,node.kind==='const'?d.init:null);
    if(node.type==='ImportDeclaration')for(const p of node.specifiers)declare(scope,p.local);
    for(const child of Object.values(node)){
      if(Array.isArray(child))for(const n of child)index(n,scope,fn);
      else index(child,scope,fn);
    }
  }
  index(program,top,top);
  function resolve(n) {
    let scope=scopes.get(n);
    while(scope && !scope.has(n.name))scope=scope.outer;
    return scope;
  }
  function path(n,depth=0) {
    if(!n || depth>12)return '';
    if(n.type==='Identifier') {
      const scope=resolve(n), alias=scope?.get(n.name);
      if(['Identifier','MemberExpression'].includes(alias?.type))return path(alias,depth+1);
      if(scope && scope!==top)return '';
      return ['window','globalThis'].includes(n.name)?'@':n.name;
    }
    if(n.type!=='MemberExpression')return '';
    const root=path(n.object,depth+1), field=prop(n);
    if(!root || typeof field!=='string')return '';
    if(root==='@' && ['location','history','document','navigator'].includes(field))return '';
    return root==='@'?field:root+'.'+field;
  }
  function url(n,depth=0) {
    if(depth>10 || !n)return '{}';
    if(n.type==='Identifier')return url(resolve(n)?.get(n.name),depth+1);
    if(n.type==='Literal' && typeof n.value==='string')return n.value;
    if(n.type==='BinaryExpression' && n.operator==='+')return url(n.left,depth+1)+url(n.right,depth+1);
    if(n.type==='TemplateLiteral')return n.quasis.map((q,i)=>q.value.cooked+
      (i<n.expressions.length?url(n.expressions[i],depth+1):'')).join('');
    return '{}';
  }
  function value(node) {
    const seen=new Set();
    while(node?.type==='Identifier' && !seen.has(node)){
      seen.add(node);
      const init=resolve(node)?.get(node.name);
      if(!init)break;
      node=init;
    }
    return node;
  }
  function globalRead(node,parent) {
    if(node.type!=='Identifier'||declared.has(node))return false;
    if(!parent.computed && (parent.property===node||parent.key===node))return false;
    const scope=resolve(node);
    return !scope||scope===top;
  }
  return {path,url,value,globalRead};
}
module.exports={bindings,key,prop};
