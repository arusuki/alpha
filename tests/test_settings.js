// Account settings and navigation.
'use strict';
const assert=require('assert'),fs=require('fs'),vm=require('vm'),test=require('node:test');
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
const actions={
  'member.invitation.update':'修改注册邀请码',
  'service.apply':'应用节点服务配置',
  'interconnect.detach':'断开容器互联网络',
  'mihomo.select':'选择代理出口',
  'mihomo.selection':'选择节点代理出口',
  'database.upgrade':'升级数据库',
  'bastion.invite.sync':'同步分享邀请',
  'bastion.account.init.start':'安装跳板开始',
  'toString':'toString',
  '<unknown>':'&lt;unknown&gt;'
};
const sandbox=vm.createContext({
  window:{},$:element,act:fn=>fn(),platform:{user:{username:'admin',role:'admin'}},dateTime:String,
  api:async path=>{
    if(path==='/api/users')accountLoads++;
    return {users:[],events:Object.keys(actions).map(action=>({action}))};
  }
});
vm.runInContext(fs.readFileSync('dist/disk-capacity.js','utf8')+'\nconst {esc}=DiskCapacity;',sandbox);
vm.runInContext(fs.readFileSync('dist/settings.js','utf8'),sandbox);
const settings=sandbox.window.SettingsUI;
test('admin audit labels, reset and viewer access',async()=>{
  settings.open();
  assert.equal(element('settingsUsername').textContent,'admin');
  assert.equal(element('settingsRole').textContent,'管理员');
  assert.equal(accountLoads,1);
  await new Promise(setImmediate);
  for(const label of Object.values(actions))assert(element('auditList').innerHTML.includes('<span>'+label+'</span>'),label);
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
});
