'use strict';
(()=>{
let epoch=0,tokenEpoch=0,revision=null,tokenRevision=null,busy=false,reopen=false,healthEpoch=null,lastState='';
let loading=false,loadingToken=false,updateAttempt=false;
const admin=()=>platform.user?.role==='admin';
const target=()=>$('updateTarget').value;
const endpoint=action=>`/api/updates/${target()}/${action}`;
const locked=()=>busy||target()==='control'&&(loading||loadingToken);
function fields(){
 $('updateFields').disabled=$('updateNow').disabled=locked()||revision===null;
 $('updateTokenFields').disabled=locked()||tokenRevision===null;
 $('updateTarget').disabled=busy||!$('updateTarget').options.length;
 $('updateReload').disabled=busy;
}
function checkRevision(sent,received){
 if(received!==sent+1)throw Error('保存后设置已再次变化，请重新载入后核对。');
}
function finishWrite(){
 busy=false;
 const reload=reopen&&platform.page==='update-settings';
 reopen=false;
 if(reload)return open();
 fields();
}
function renderToken(c){
 tokenRevision=c.revision;
 $('updateTokenState').textContent=c.has_token?'已保存统一 Token；留空保留':c.has_environment_token?'使用总控服务环境中的 Token':'尚未配置统一 Token';
}
async function loadToken(){
 const seq=tokenEpoch;
 loadingToken=true;
 fields();
 try{const data=await api('/api/updates/github-token');if(seq===tokenEpoch)renderToken(data);}
 catch(e){if(seq===tokenEpoch)$('updateTokenError').textContent=e.message;}
 finally{if(seq===tokenEpoch){loadingToken=false;fields();}}
}
function renderHealth(h){
 const states={idle:'等待更新',downloading:'正在后台下载并校验',restarting:'正在停止服务并启动更新器',verifying:'等待运维容器就绪',completed:'上次更新完成',failed:'上次更新失败'};
 const health=h.workspace_ready===false?'在线，运维容器未就绪':h.healthy?'在线':'不可用';
 $('updateHealth').textContent=`${h.mode} · ${h.version} · ${health} · ${states[h.update_state]||h.update_state}`;
 $('updateRelease').textContent=h.release?`最近通知：${h.release.tag} · ${h.release.repo} · ${new Date(h.release.published_at).toLocaleString()}`:'尚未收到 release 通知';
 $('updateFailure').textContent=h.update_state==='failed'?(h.error||h.result?.error||'更新失败，请检查日志'):(h.workspace_error||'');
 if(updateAttempt&&$('updateFailure').textContent&&$('updateError').textContent===$('updateFailure').textContent)$('updateError').textContent='';
 $('updateDeliveryError').textContent=h.delivery_error?`版本通知失败：${h.delivery_error}`:'';
 $('updateConnectionError').textContent='';
 const recovery=h.update_state==='failed'?h.recovery:null;
 $('updateRecovery').hidden=!recovery;
 $('updateRecoveryNote').textContent=recovery?.note||'';
 $('updateRetryCommand').value=recovery?.command||'';
 $('updateLogPath').textContent=recovery?`完整日志：${recovery.log_path}`:'';
 $('updatePendingPath').hidden=!recovery?.required;
 $('updatePendingPath').textContent=recovery?.required?`需要先完成人工恢复，请检查：${recovery.pending_path}`:'';
 if(h.update_state!==lastState&&['failed','completed','verifying'].includes(h.update_state))$('updateStatus').textContent='';
 if(updateAttempt&&h.update_state!==lastState&&h.update_state==='completed')$('updateError').textContent='';
 lastState=h.update_state;
 if(h.pending_deliveries)$('updateRelease').textContent+=` · ${h.pending_deliveries} 条通知等待下游确认`;
}
function clearHealth(){
 lastState='';$('updateRecovery').hidden=true;$('updateRetryCommand').value='';
 for(const id of ['updateHealth','updateRelease','updateFailure','updateDeliveryError','updateConnectionError','updateRecoveryNote','updateLogPath','updatePendingPath'])$(id).textContent='';
}
function clearTarget(){
 revision=null;
 loading=false;
 updateAttempt=false;
 clearHealth();
 $('updateSettingsForm').reset();
 $('updateWebhook').hidden=true;
 $('updateSecretState').textContent='';
 $('updateError').textContent='';
 $('updateStatus').textContent='';
}
async function refreshHealth(){
 if(!admin()||busy||loading||healthEpoch===epoch||platform.page!=='update-settings'||!target())return;
 const seq=epoch;healthEpoch=seq;
 try{const h=await api(endpoint('health'));if(seq===epoch&&!busy&&platform.page==='update-settings'){renderHealth(h);if(revision===null)await load();}}
 catch(e){if(seq===epoch&&!busy&&platform.page==='update-settings')$('updateConnectionError').textContent=`暂时无法读取目标节点的更新状态：${e.message}。已有报告保留，恢复通信后自动刷新。`;}
 finally{if(healthEpoch===seq)healthEpoch=null;}
}
async function load(){
 if(!admin()||busy||!target())return;
 const seq=++epoch;
 clearTarget();
 loading=true;
 fields();
 $('updateStatus').textContent='正在读取…';
 try{
  const data=await api(endpoint('settings'));
  if(seq!==epoch||reopen)return;
  const c=data.config;
  $('updateCommand').value=c.command;$('updateProxy').value=c.http_proxy;$('updateRepo').value=c.repo;
  $('updatePrerelease').checked=c.prerelease;$('updateAutomatic').checked=c.automatic;
  $('updateSecret').value='';$('updateClearSecret').checked=false;$('updateSecretState').textContent=c.has_webhook_secret?'已保存 Secret；留空保留':'尚未启用 webhook';
  const isRegistry=data.health.mode==='registry';$('updateWebhook').hidden=!isRegistry;
  const option=$('updateTarget').selectedOptions[0];$('updateWebhookURL').value=isRegistry?(option.dataset.url||'')+data.webhook_path:'';
  renderHealth(data.health);
  revision=data.revision;
  $('updateStatus').textContent='设置已载入';
 }catch(e){if(seq===epoch&&!reopen){$('updateError').textContent=e.message;$('updateStatus').textContent='';}}
 finally{if(seq===epoch){loading=false;fields();}}
}
async function open(){
 if(!admin())return;
 const select=$('updateTarget');
 clearTarget();
 clearToken();
 select.replaceChildren();
 fields();
 if(busy){
  reopen=true;
  $('updateStatus').textContent='正在等待上一次操作完成…';
  return;
 }
 const seq=++epoch,route=window.location.hash.slice(1);
 const selected=route==='update-settings'?'control':route.slice(updatePrefix.length);
 try{
  const data=await api('/api/updates/targets');if(seq!==epoch)return;
  select.innerHTML='<option value="control">control · 本机总控</option>'+data.nodes.map(n=>`<option value="${esc(n.id)}" data-url="${esc(n.url)}">${esc(n.kind)} · ${esc(n.name)}</option>`).join('');
  select.value=selected;
  if(!target()){
   const missing=new Option('原目标已不存在，请重新选择','',false,true);
   missing.disabled=true;
   select.prepend(missing);
   $('updateError').textContent='原更新目标已不存在，请重新选择。';
   return loadToken();
  }
  await Promise.all([load(),loadToken()]);
 }catch(e){if(seq===epoch)$('updateError').textContent=e.message;}
}
$('updateSettingsForm').addEventListener('submit',async e=>{
 e.preventDefault();if(!admin()||locked()||revision===null)return;
 const seq=epoch,sent=revision;
 busy=true;
 updateAttempt=false;
 fields();
 $('updateError').textContent='';
 $('updateStatus').textContent='';
 const config={command:$('updateCommand').value.trim(),http_proxy:$('updateProxy').value.trim(),repo:$('updateRepo').value.trim(),prerelease:$('updatePrerelease').checked,automatic:$('updateAutomatic').checked,webhook_secret:$('updateSecret').value,clear_webhook_secret:$('updateClearSecret').checked};
 try{
  const data=await api(endpoint('settings'),{method:'PUT',body:JSON.stringify({revision:sent,config})});
  if(seq!==epoch||reopen)return;
  $('updateSecret').value='';
  $('updateClearSecret').checked=false;
  checkRevision(sent,data.revision);
  revision=data.revision;
  if(target()==='control'&&tokenRevision===sent)tokenRevision=revision;
  $('updateProxy').value=data.config.http_proxy||'';
  $('updateSecretState').textContent=data.config.has_webhook_secret?'已保存 Secret；留空保留':'尚未启用 webhook';
  $('updateStatus').textContent='更新设置已保存';
 }
 catch(e){if(seq===epoch)$('updateError').textContent=e.message;}
 finally{if(seq===epoch)finishWrite();}
});
$('updateTokenForm').addEventListener('submit',async e=>{
 e.preventDefault();if(!admin()||locked()||tokenRevision===null)return;
 const seq=epoch,sent=tokenRevision;
 busy=true;
 fields();
 $('updateTokenError').textContent='';
 $('updateTokenStatus').textContent='';
 try{
  const data=await api('/api/updates/github-token',{method:'PUT',body:JSON.stringify({revision:sent,token:$('updateToken').value,clear:$('updateClearToken').checked})});
  if(seq!==epoch||reopen)return;
  $('updateTokenForm').reset();
  checkRevision(sent,data.settings.revision);
  renderToken(data.settings);
  if(target()==='control'&&revision===sent)revision=tokenRevision;
  $('updateTokenStatus').textContent=data.pending_nodes.length?`统一 Token 已保存，${data.pending_nodes.length} 个节点待同步；恢复通信或更新前会再次下发。`:'统一 Token 已保存并下发。';
 }catch(e){if(seq===epoch)$('updateTokenError').textContent=e.message;}
 finally{if(seq===epoch)finishWrite();}
});
$('updateNow').addEventListener('click',async()=>{
 if(!admin()||locked()||revision===null)return;
 const seq=++epoch;
 busy=true;
 updateAttempt=true;
 fields();
 $('updateError').textContent='';
 $('updateStatus').textContent='';
 try{await api(endpoint('update'),{method:'POST',body:'{}'});if(seq!==epoch)return;lastState='downloading';$('updateStatus').textContent='更新已接受，正在后台下载和校验。准备成功后服务会短暂断开并重启；下载失败不影响服务。状态将自动刷新。';}
 catch(e){if(seq===epoch)$('updateError').textContent=e.message;}
 finally{if(seq===epoch){finishWrite();await refreshHealth();}}
});
$('updateTarget').addEventListener('change',()=>{
 window.history.replaceState(window.history.state,'','#'+updateRoute(target()));
 load();
});
$('updateReload').addEventListener('click',open);
function clearToken(){
 tokenEpoch++;
 tokenRevision=null;
 loadingToken=false;
 $('updateTokenForm').reset();
 $('updateTokenState').textContent='';
 $('updateTokenStatus').textContent='';
 $('updateTokenError').textContent='';
}
function reset(){
 epoch++;
 busy=false;
 reopen=false;
 clearTarget();
 clearToken();
 $('updateTarget').replaceChildren();
 fields();
}
window.UpdatesUI={open,refreshHealth,reset};
})();
