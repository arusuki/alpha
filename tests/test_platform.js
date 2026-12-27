// Exercise real page modules against a deterministic clock and controllable responses.
'use strict';
const assert=require('assert'),fs=require('fs'),vm=require('vm'),test=require('node:test');
const node='e'.repeat(32),proxy='/api/cluster/nodes/'+node;
const settle=()=>new Promise(setImmediate);
const response=(data,status=200)=>({ok:status===200,status,json:async()=>data});
const session={user:{role:'admin',username:'test'},csrf:'token'};
const config={revision:1,config:{binary:'mihomo',mixed_port:7890,refresh_minutes:30,filter:'',template:'original'}};
const status={nodes:[{id:'control',role:'control',name:'本机总控',online:true,service:{running:true},sync:{}}]};
const gpu={now:100,current:{at:100,devices:[],stale:false},history:{from:0,to:100,step:15,series:[],users:[]}};
const processes={status:{connected:true,bootstrapped:true},forest:{containers:[]}};

function clock(){
  const tasks=new Map();
  let next=0;
  return {
    setTimeout(fn,delay){tasks.set(++next,{fn,delay});return next;},
    clearTimeout(id){tasks.delete(id);},
    delays(){return [...tasks.values()].map(t=>t.delay).sort((a,b)=>a-b);},
    fire(delay){
      const matches=[...tasks].filter(([,t])=>t.delay===delay);
      assert.equal(matches.length,1,'expected exactly one timer at '+delay);
      const [[id,task]]=matches;
      tasks.delete(id);
      task.fn();
    }
  };
}

function events(){
  const handlers={};
  return {
    addEventListener(name,fn){(handlers[name]??=[]).push(fn);},
    async emit(name){
      await Promise.all((handlers[name]||[]).map(fn=>fn({preventDefault(){}})));
      await settle();
    }
  };
}

async function workspace(hash,central=false){
  const timers=clock(),elements=new Map(),calls=[],requests=[];
  function element(id){
    if(!elements.has(id))elements.set(id,{
      ...events(),id,value:'',hidden:false,checked:false,disabled:false,innerHTML:'',textContent:'',
      dataset:{},style:{},attributes:{},children:[],firstElementChild:{},parentElement:{style:{setProperty(){}},toggleAttribute(){}},
      classList:{add(){},toggle(){},remove(){}},querySelector:selector=>element(selector.replace(/^#/,'')),querySelectorAll:()=>[],
      setAttribute(key,val){this.attributes[key]=val;},removeAttribute(key){delete this.attributes[key];},
      reset(){},close(){this.open=false;},contains(){return false;},get options(){return this.children;},
      replaceChildren(){this.children=[];this.innerHTML=this.textContent=this.value='';},
      append(child){this.children.push(child);if(id==='mihomoTarget')this.value=child.value;}
    });
    return elements.get(id);
  }
  element('mihomoTarget').append({value:'control'});
  const document={...events(),hidden:false,getElementById:element,querySelectorAll:()=>[]};
  const context=vm.createContext({
    ...events(),document,AbortController,URLSearchParams,history:{state:null,replaceState(){}},
    location:{pathname:central?'/':'/nodes/'+node+'/',hash:'#'+hash,search:''},
    StorageWorkspace:{open(){calls.push('open');},reset(){calls.push('reset');},leave(){calls.push('leave');}},
    setTimeout:timers.setTimeout,clearTimeout:timers.clearTimeout,
    fetch(path,{method='GET',signal}){
      calls.push(path);
      if(path==='/api/session'||path==='/api/login')return response(session);
      if(path==='/api/logout')return response({});
      if(path===proxy+'/api/state')return response({filesystems:[{mount:'/data',total:100,used:50,available:50}]});
      if(path==='/api/mihomo/control/settings'&&method==='GET')return response(config);
      // Let aborted requests finish late to exercise stale-response checks.
      return new Promise(resolve=>requests.push({path,method,signal,reply:(data,status)=>resolve(response(data,status))}));
    }
  });
  context.window=context;
  for(const file of ['disk-capacity','motion','app','navigation','platform','dashboard','gpu','process','mihomo'])
    vm.runInContext(fs.readFileSync('dist/'+file+'.js','utf8'),context,{filename:file+'.js'});
  await context.emit('DOMContentLoaded');
  const {showPage,showAuth,api}=vm.runInContext('({showPage,showAuth,api})',context);
  const visibility=hidden=>{document.hidden=hidden;return document.emit('visibilitychange');};
  return {element,calls,requests,timers,context,api,showPage,showAuth,visibility};
}

async function dashboard(){
  const {element,calls,requests,timers,context,api,showPage,showAuth}=await workspace('overview');
  assert.equal(element('console').dataset.page,'overview');
  assert(calls.includes('open'));
  assert.equal(calls.filter(p=>p===proxy+'/api/state').length,1);
  for(const retired of ['history','scan-settings'])showPage(retired,false);
  assert.equal(element('console').dataset.page,'overview');
  showPage('dashboard',false);
  assert.equal(calls.at(-1),'leave');
  assert(!element('dashboardRefresh').hidden);
  await settle();
  assert.equal(calls.filter(p=>p===proxy+'/api/state').length,2);
  assert.equal(element('welcomeUser').textContent,'test');
  assert(element('dashboardStorageStatus').textContent);
  assert(element('dashboardDisks').innerHTML.includes('/data'));
  showPage('overview',false);
  assert(element('dashboardRefresh').hidden);
  assert(element('nodeDisks').innerHTML.includes('/data'));

  const delayed=api('/api/users');
  await element('logoutButton').emit('click');
  for(const id of ['welcomeUser','dashboardStorageStatus','sessionUser'])assert.equal(element(id).textContent,'');
  for(const id of ['dashboardDisks','nodeDisks'])assert.equal(element(id).innerHTML,'');
  assert.deepEqual(timers.delays(),[]);
  await element('authForm').emit('submit');
  requests.at(-1).reply({},401);
  await assert.rejects(delayed,e=>e.status===401);
  assert(!element('console').hidden,'an earlier session must not log out its successor');

  const malformed=async()=>{throw new SyntaxError('unexpected <html>');};
  for(const code of [200,503,401]){
    context.fetch=async()=>({ok:code===200,status:code,json:malformed});
    await assert.rejects(api('/api/state'),e=>e.status===code&&e.message==='服务返回的数据格式不正确（HTTP '+code+'）');
    assert.equal(element('console').hidden,code===401);
  }
  assert.equal(element('authError').textContent,'会话已过期，请重新登录。');
  const canceled=Object.assign(new Error('canceled'),{name:'AbortError'});
  context.fetch=async()=>({ok:true,status:200,json:async()=>{throw canceled;}});
  await assert.rejects(api('/api/state'),e=>e===canceled);
  showAuth(false);
  assert.equal(calls.at(-1),'reset');
  assert(!calls.some(url=>/\/api\/(settings|jobs)/.test(url)));
  assert(element('console').hidden);
}

async function polling(page,path,interval,data,indicator,valid){
  const central=page==='mihomo',background=central?10000:20000;
  const {element,requests,timers,showPage,visibility}=await workspace(page,central);
  const reads=()=>requests.filter(r=>r.path.startsWith(path));
  const state=()=>element(indicator);
  assert.equal(reads().length,1,page);
  reads()[0].reply(data);
  await settle();
  assert(valid(state()),page+' failed to render');
  assert.deepEqual(timers.delays(),[interval,background]);
  timers.fire(interval);
  const old=reads()[1];
  await visibility(true);
  assert(old.signal.aborted);
  assert.deepEqual(timers.delays(),[]);
  await visibility(false);
  assert.equal(reads().length,3);
  reads()[2].reply(data);
  await settle();
  old.reply({error:'stale'},503);
  await settle();
  assert(valid(state()),page+' accepted a stale error');
  assert.deepEqual(timers.delays(),[interval,background]);

  await visibility(true);
  assert.deepEqual(timers.delays(),[]);
  await visibility(false);
  assert.equal(reads().length,4);
  showPage(central?'cluster':'dashboard',false);
  assert(reads()[3].signal.aborted);
  await visibility(true);
  await visibility(false);
  assert.equal(reads().length,4);
  assert.deepEqual(timers.delays(),[background]);

  showPage(page,false);
  await settle();
  assert.equal(reads().length,5);
  const fields=['processTreeTitle','processTreeID','processTreeHint','processTreeFoot','mihomoSummary'];
  for(const id of fields)element(id).textContent='private';
  await element('logoutButton').emit('click');
  assert(reads()[4].signal.aborted);
  reads()[4].reply(data);
  await visibility(true);
  await visibility(false);
  assert.equal(reads().length,5);
  assert.deepEqual(timers.delays(),[]);
  for(const id of fields)assert.equal(element(id).textContent,'',id);
  assert.equal(element('mihomoTarget').options.length,0);
}

async function savingWhileHidden(){
  const {element,requests,timers,visibility}=await workspace('mihomo',true);
  await element('mihomoForm').emit('submit');
  const save=requests.at(-1);
  assert.equal(save.method,'PUT');
  await visibility(true);
  assert(requests[0].signal.aborted);
  assert(!save.signal?.aborted);
  assert(element('mihomoEditor').disabled);
  await element('mihomoForm').emit('submit');
  assert.equal(requests.length,2,'a hidden save must keep its write lock');
  save.reply({...config,config:{...config.config,template:'saved'}});
  await settle();
  assert(!element('mihomoEditor').disabled);
  assert.equal(element('mihomoTemplate').value,'saved');
  assert.match(element('mihomoMessage').textContent,/已保存/);
  assert.deepEqual(timers.delays(),[]);
  await visibility(false);
  assert.equal(requests.length,3);
  requests[2].reply(status);
  await settle();
  assert.deepEqual(timers.delays(),[5000,10000]);
}

test('dashboard navigation, logout and stale 401 responses',dashboard);
test('GPU polling follows visibility and the active page',()=>polling(
  'gpus',proxy+'/api/gpu/overview?',15000,gpu,'gpuStatus',el=>el.dataset.error==='false'));
test('process polling follows visibility and the active page',()=>polling(
  'processes',proxy+'/api/process/forest',3000,processes,'processConnection',el=>el.dataset.state==='connected'));
test('Mihomo polling follows visibility and the active page',()=>polling(
  'mihomo','/api/mihomo/status',5000,status,'mihomoSummary',el=>el.textContent.includes('1 / 1')));
test('hiding the page leaves an in-flight Mihomo save intact',savingWhileHidden);
