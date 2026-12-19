// Account settings and navigation.
'use strict';
const assert=require('assert'),fs=require('fs'),vm=require('vm');
const html=fs.readFileSync('dist/index.html','utf8');
assert(html.includes('src="/settings.js"'));
assert(!html.includes('data-page="scan-settings"'));
assert(html.includes('data-page="settings"'));
const elements=new Map();
function element(id){
  assert(html.includes(`id="${id}"`),`Missing DOM element ${id}`);
  if(!elements.has(id))elements.set(id,{value:'',checked:false,disabled:false,hidden:false,textContent:'',innerHTML:'',listeners:{},setAttribute(){},addEventListener(type,fn){this.listeners[type]=fn;},reset(){}});
  return elements.get(id);
}

let accountLoads=0;
const sandbox={window:{},$:element,platform:{user:{username:'admin',role:'admin'}},api:async path=>{if(path==='/api/users')accountLoads++;return {users:[],events:[]};}};
vm.runInNewContext(fs.readFileSync('dist/settings.js','utf8'),sandbox);
const settings=sandbox.window.SettingsUI;
settings.open();
assert.equal(element('settingsUsername').textContent,'admin');
assert.equal(element('settingsRole').textContent,'管理员');
assert.equal(accountLoads,1);
element('usersBody').innerHTML='private';
element('auditList').innerHTML='private';
settings.reset();
assert.equal(element('usersBody').innerHTML,'');
assert.equal(element('auditList').innerHTML,'');
assert.equal(element('settingsUsername').textContent,'');
sandbox.platform.user={username:'reader',role:'viewer'};
settings.open();
assert.equal(element('settingsRole').textContent,'只读');
assert.equal(accountLoads,1);
