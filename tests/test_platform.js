// Frontend API/state contract tests. Runs without a browser or external packages.
'use strict';
const assert=require('assert'),fs=require('fs'),vm=require('vm');
const elements=new Map();
function element(id){
  if(!elements.has(id))elements.set(id,{id,value:'',hidden:false,checked:false,disabled:false,innerHTML:'',textContent:'',dataset:{},style:{},attributes:{},listeners:{},querySelector(){return {focus(){}};},classList:{values:new Set(),toggle(name,on){if(on)this.values.add(name);else this.values.delete(name);},remove(name){this.values.delete(name);}},setAttribute(name,value){this.attributes[name]=value;},removeAttribute(name){delete this.attributes[name];},addEventListener(type,fn){this.listeners[type]=fn;},reset(){},showModal(){this.open=true;},close(){this.open=false;}});
  return elements.get(id);
}
const document={getElementById:element,addEventListener(){},querySelectorAll:()=>[]};
const node='e'.repeat(32);
const calls=[];
const window={location:{pathname:'/nodes/'+node+'/',hash:'#overview'},addEventListener(){},
  StorageWorkspace:{open(){calls.push('open');},reset(){calls.push('reset');},leave(){calls.push('leave');}}};
const sandbox=vm.createContext({document,window,setTimeout:()=>1,clearTimeout(){},fetch:async path=>{
  calls.push(path);
  return {ok:true,json:async()=>({filesystems:[]})};
}});
for(const file of ['disk-capacity','motion','app','navigation','platform','dashboard'])vm.runInContext(fs.readFileSync('dist/'+file+'.js','utf8'),sandbox);
(async()=>{
  await sandbox.enter({user:{role:'admin',username:'test'},csrf:'token'});
  assert.equal(element('console').dataset.page,'overview');
  assert(calls.includes('open'));
  assert(calls.includes('/api/cluster/nodes/'+node+'/api/state'));
  for(const retired of ['history','scan-settings'])sandbox.showPage(retired,false);
  assert.equal(element('console').dataset.page,'overview');
  sandbox.showPage('dashboard',false);
  assert.equal(calls.at(-1),'leave');
  const malformed=async()=>{throw new SyntaxError('unexpected <html>');};
  for(const status of [200,503,401]){
    sandbox.fetch=async()=>({ok:status===200,status,json:malformed});
    await assert.rejects(sandbox.api('/api/state'),e=>e.status===status&&e.message==='服务返回的数据格式不正确（HTTP '+status+'）');
    assert.equal(element('console').hidden,status===401);
  }
  assert.equal(element('authError').textContent,'会话已过期，请重新登录。');
  const canceled=Object.assign(new Error('canceled'),{name:'AbortError'});
  sandbox.fetch=async()=>({ok:true,status:200,json:async()=>{throw canceled;}});
  await assert.rejects(sandbox.api('/api/state'),e=>e===canceled);
  sandbox.showAuth(false);
  assert.equal(calls.at(-1),'reset');
  assert(!calls.some(url=>/\/api\/(settings|jobs)/.test(url)));
  assert.equal(element('console').hidden,true);
})().catch(e=>{console.error(e);process.exitCode=1;});
