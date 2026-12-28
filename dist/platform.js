'use strict';
const platform = {
  nodeID:(window.location?.pathname||'').match(/^\/nodes\/([a-f0-9]{32})\/$/)?.[1]||'',
  user:null,csrf:'',setup:false,page:'dashboard',poll:null,generation:0
};
const dateTime = value => value ? new Date(value*1000).toLocaleString('zh-CN') : '—';
async function api(path,options={}) {
  function apiURL(path){
    return platform.nodeID && /^\/api\/(state|owners|containers|process|gpu|storage)([/?]|$)/.test(path) ? `/api/cluster/nodes/${platform.nodeID}${path}` : path;
  }
  const generation=platform.generation;
  const response=await fetch(apiURL(path),{credentials:'same-origin',cache:'no-store',...options,headers:{'Content-Type':'application/json','X-CSRF-Token':platform.csrf,...options.headers}});
  return readAPIResponse(response,undefined,generation);
}
async function readAPIResponse(response,fallback,generation=platform.generation) {
  function failure(detail) {
    const status=response.status;
    if(status===401 && platform.user && generation===platform.generation)showAuth(false,'会话已过期，请重新登录。');
    return Object.assign(Error(detail||'请求失败，请稍后重试'),{status});
  }
  let data;
  try{data=await response.json();}
  catch(error){
    if(error.name!=='SyntaxError')throw error;
    throw failure(`服务返回的数据格式不正确（HTTP ${response.status}）`);
  }
  if(!response.ok)throw failure(data?.error||fallback);
  return data;
}
async function act(fn,button) {
  const {generation,page}=platform;
  const notify=text=>{if(generation===platform.generation&&page===platform.page)message(text);};
  if(button)button.disabled=true;
  try{await fn(notify);}catch(error){notify(error.message);}finally{if(button)button.disabled=false;}
}
const {showAuth,syncState}=(()=>{
function resetWorkspace() {
  for(const module of Object.values(pageModules())) module?.reset?.();
}
function showAuth(setup,error='') {
  resetWorkspace();
  clearTimeout(platform.poll);platform.generation++;platform.user=null;platform.csrf='';platform.setup=setup;
  $('sessionUser').textContent='';
  $('console').hidden=true;$('sessionControls').hidden=true;$('authPanel').hidden=false;
  for (const id of ['ownerDialog','passwordDialog']) if ($(id).open) $(id).close();
  $('authTitle').textContent=setup?'初始化管理员':'登录总控';
  $('authEyebrow').textContent=setup?'INITIAL SETUP':'SIGN IN';
  $('authHint').textContent=setup?'创建首个管理员账号，用于添加节点和管理成员。':'使用平台账号登录。成员请打开个人状态页。';
  $('authSubmit').textContent=setup?'创建管理员':'登录总控';
  $('authPassword').minLength=setup?12:1;$('authPassword').autocomplete=setup?'new-password':'current-password';
  $('authPasswordHint').hidden=!setup;
  $('authError').textContent=error;
  window.AuthUI?.show({immediate:!!error});
}
async function enter(session,restorePage=true,back) {
  resetWorkspace();
  clearTimeout(platform.poll);
  platform.generation++;
  Object.assign(platform,{user:session.user,csrf:session.csrf,poll:null});
  $('authPanel').hidden=true;$('console').hidden=false;$('sessionControls').hidden=false;
  $('sessionUser').textContent=`${session.user.username}\n${session.user.role==='admin'?'管理员':'只读'}`;
  document.querySelectorAll('[data-admin]').forEach(e=>e.hidden=session.user.role!=='admin');
  window.AuthUI?.hide();
  message('');
  window.ClusterUI?.configure(back);
  const home=!platform.nodeID?'cluster':'dashboard';
  showPage(home,false);
  if(restorePage&&window.location?.hash)showPage(window.location.hash.slice(1),false);
  window.history?.replaceState(window.history.state,'',`#${platform.page}`);
  try{await syncState();}catch(error){if(platform.user){message(error.message);if(platform.nodeID)window.ClusterUI?.unavailable(error.message);}}finally{schedulePoll();}
}
function pollsState() {
  return !platform.nodeID || ['dashboard','overview'].includes(platform.page);
}
function schedulePoll() {
  clearTimeout(platform.poll);
  if(!platform.user || document.hidden)return;
  const delay=!platform.nodeID?10000:20000;
  platform.poll=setTimeout(async()=>{
    try {
      if(pollsState())await syncState();
      await window.UpdatesUI?.refreshHealth();
    } catch(error) {
      if(platform.user)message('状态更新失败：'+error.message);
    } finally {schedulePoll();}
  },delay);
}
document.addEventListener('visibilitychange',()=>{
  if(document.hidden || !platform.user){clearTimeout(platform.poll);return;}
  if(pollsState()) {
    syncState().catch(e=>message(e.message)).finally(schedulePoll);
  } else schedulePoll();
});
let stateRequest=0;
async function syncState(){
  if(document.hidden)return;
  if(!platform.nodeID){
    if(['cluster','allocations'].includes(platform.page))await window.ClusterUI?.refresh();
    return;
  }
  const generation=platform.generation,request=++stateRequest;
  const state=await window.DashboardUI.read();
  if(generation!==platform.generation || request!==stateRequest || document.hidden)return;
  window.ClusterUI?.connected();
  window.DashboardUI.render(state.filesystems);
}
$('authForm').addEventListener('submit',async e=>{
  e.preventDefault();$('authSubmit').disabled=true;$('authError').textContent='';
  try{const session=await api(platform.setup?'/api/setup':'/api/login',{method:'POST',body:JSON.stringify({username:$('authUsername').value,password:$('authPassword').value})});$('authPassword').value='';await enter(session);}
  catch(error){$('authError').textContent=error.message;if(platform.user)message(error.message);}
  finally{$('authSubmit').disabled=false;}
});
$('logoutButton').addEventListener('click',()=>act(async()=>{await api('/api/logout',{method:'POST',body:'{}'});window.history.replaceState(null,'',window.location.pathname);showAuth(false);},$('logoutButton')));
document.addEventListener('click',e=>{
  const button=e.target.closest('button');if(!button || !platform.user)return;
  const {page,nodeUpdate}=button.dataset;
  if(page)showPage(page,true,nodeUpdate?{updateTarget:nodeUpdate}:null);
});
// Deferred modules must finish registering before restoring a session.
async function restoreSession(){
  const back=window.history.state?.alphaAllocation;
  if(back)window.history.replaceState(window.history.state.previous,'');
  try{
    const session=await api('/api/session');
    if(session.user)await enter(session,true,back);
    else showAuth(session.setup_required);
  }catch(error){showAuth(false,'无法连接后端：'+error.message);}
}
window.addEventListener('DOMContentLoaded',restoreSession,{once:true});
window.addEventListener('pagehide',event=>{
  window.ClusterUI?.leave();
  if(event.persisted&&platform.page==='allocations')$('console').hidden=true;
});
window.addEventListener('pageshow',event=>{
  if(event.persisted&&platform.page==='allocations')restoreSession();
});
return {showAuth,syncState};
})();
