'use strict';
(()=>{
const containerView={busy:false,data:null,action:null,sequence:0,permissions:null,permissionAction:null};
const fullID=/^[a-f0-9]{64}$/;
function linkedContainer(){
  if(window.location?.hash!=='#containers')return null;
  const values=new URLSearchParams(window.location.search).getAll('container');
  if(!values.length)return null;
  return values.length===1&&fullID.test(values[0])?values[0]:'';
}
function clearContainerLink(){
  if(!window.location?.search)return;
  const url=new URL(window.location.href);
  if(!url.searchParams.has('container'))return;
  url.searchParams.delete('container');
  window.history.replaceState(window.history.state,'',url);
}
$('containerSearch').addEventListener('input',clearContainerLink);
$('containerFilter').addEventListener('change',clearContainerLink);
const pager=directoryPager('container',renderContainers,$('managedContainerRows'));
$('managedResultCount').addEventListener('click',event=>{
  if(!event.target.closest('[data-show-all]'))return;
  clearContainerLink();
  Motion.reflow($('managedContainerRows'),renderContainers);
  $('containerSearch').focus();
});
function containerControls(){
  document.querySelectorAll('.container-heading button, #page-containers button:not([data-prev],[data-next]), #page-containers form input, #page-containers select, #containerActionDialog button, #containerActionDialog input, #containerPermissionDialog button, #containerPermissionDialog input')
    .forEach(el=>el.disabled=containerView.busy);
  $('newContainerProxy').disabled=containerView.busy||$('newContainerNetwork').value!=='bridge';
  const p=containerView.permissions;
  $('containerGroupRepair').disabled=containerView.busy||!p||!!p.sudo_error||p.uid===0||p.group_member;
  $('containerDirectoryRepair').disabled=containerView.busy||!p||!!p.sudo_error||p.directory_writable;
}
function renderPermissions(){
  const p=containerView.permissions;if(!p)return;
  $('containerPermissionAccount').textContent=`worker 运行账号：${p.username}（UID ${p.uid}）。检查使用节点已保存的配置；修改目录后请先保存。`;
  $('containerGroupStatus').textContent=p.uid===0?'当前以 root 运行，无需加入 docker 组；建议使用普通服务账号。':p.group_error||(!p.group_member?'账号尚未加入 docker 组。':p.restart_required?'账号已加入 docker 组，当前进程尚未生效；请重启 worker 后重新检查。':'账号已加入 docker 组，当前进程已生效。');
  const directory=p.directory_writable?'可写，已验证创建和删除临时目录。':p.directory_error;
  $('containerDirectoryStatus').textContent=directory.includes(p.base_dir)?directory:`${p.base_dir}：${directory}`;
  const repeated=p.docker_error&&p.docker_error===containerView.data?.error;
  const docker=p.docker_available?'连接正常':repeated?'连接异常，详见列表上方提示':p.docker_error;
  $('containerDockerStatus').textContent=`Docker ${p.endpoint}：${docker}。Docker 组成员身份与实际连接结果分别检查。`;
  $('containerSudoStatus').textContent=p.sudo_error||'修复只作用于本节点运行账号及数据根目录；加组后需重启 worker。';
  containerControls();
}
async function refreshPermissions(){
  if(platform.user?.role!=='admin')return;
  const generation=platform.generation;
  containerView.permissions=null;containerControls();
  $('containerGroupStatus').textContent='正在检查…';$('containerDirectoryStatus').textContent='正在检查…';
  $('containerDockerStatus').textContent='';$('containerSudoStatus').textContent='';
  $('containerPermissionAccount').textContent='正在读取 worker 运行账号…';
  let p;
  try{p=await api('/api/containers/permissions');}
  catch(error){
    if(generation!==platform.generation)return;
    $('containerPermissionAccount').textContent='无法读取 worker 权限。';
    $('containerGroupStatus').textContent='检查未完成';$('containerDirectoryStatus').textContent='检查未完成';
    $('containerPermissionError').textContent=error.message;
    return;
  }
  if(generation!==platform.generation)return;
  containerView.permissions=p;renderPermissions();
}
function managedActions(c){
  if(platform.user?.role!=='admin')return {controls:'',maintenance:''};
  const controls=[],maintenance=['release'];
  const available=!c.error&&['running','created','exited'].includes(c.state);
  if(available){
    if(!c.initialized)controls.push('initialize');
    else controls.push(c.state==='running'?'stop':'start','restart');
    if(c.state!=='running')maintenance.push('delete');
  }
  const button=action=>`<button data-container-action="${action}" data-id="${esc(c.id)}"
    ${action==='delete'?'class="danger"':''}>${containerActionNames[action]}</button>`;
  return {
    controls:controls.length?`<div class="managed-actions">${controls.map(button).join('')}</div>`:'',
    maintenance:`<div class="managed-maintenance">${maintenance.map(button).join('')}</div>`
  };
}
function linkInspector(list,wide){
  function selectFirst(){
    const active=list.querySelector('details[open]');
    if(!wide.matches){
      if(active?.hasAttribute('data-preview')){active.open=false;active.removeAttribute('data-preview');}
      return;
    }
    const first=list.querySelector('details');
    if(!active&&first){
      first.setAttribute('data-preview','');
      first.open=true;
    }
  }
  new MutationObserver(selectFirst).observe(list,{childList:true});
  wide.addEventListener('change',selectFirst);
  list.addEventListener('click',event=>{
    const row=event.target.closest('details');
    row?.removeAttribute('data-preview');
    if(!wide.matches||!event.target.closest('summary'))return;
    event.preventDefault();
    if(row.open&&!row.lastElementChild.inert)return;
    row.open=true;
    Motion.arrive(row.lastElementChild);
  },true);
  list.addEventListener('keydown',event=>{
    if(!wide.matches||event.target.localName!=='summary'||event.altKey||event.metaKey||event.ctrlKey)return;
    const rows=[...list.querySelectorAll('summary')];
    const index=rows.indexOf(event.target),tree=list.id==='managedContainerRows';
    const step={ArrowUp:-1,ArrowDown:1,ArrowLeft:tree&&index%2?-1:0,ArrowRight:tree&&index%2===0?1:0}[event.key];
    if(!step)return;
    event.preventDefault();
    const target=rows[index+step];
    if(target){target.focus();target.click();}
  });
}
const wide=window.matchMedia?.('(min-width:1100px)');
if(wide)for(const list of [$('managedContainerRows'),$('allocationRows')])linkInspector(list,wide);
function sshPort(c){
  const {port}=c.spec;
  return Number.isInteger(port)&&port>0&&port<=65535?port:null;
}
function managedAccess(c,port){
  if(!port||c.error||!c.initialized)return '';
  const help=c.state==='running'?'命令':'配置 · 启动后使用';
  return `<div class="managed-access">
    <span>SSH ${help}</span><code>${esc(sshCommand(port))}</code>
    ${containerView.data.ssh_host?'<button data-copy-ssh>复制命令</button><span role="status"></span>':'<small>请替换主机地址</small>'}
  </div>`;
}
function managedRow(c,open){
  const {image,network,gpus}=c.spec;
  const port=sshPort(c);
  const hardware=`${esc(network)} · ${gpus==='all'?'全部 GPU':esc(gpus)+' 张 GPU'}`;
  const repeated=c.error&&c.error===containerView.data.error;
  const note=repeated?'':c.error?'需检查':!c.initialized?'待初始化':'';
  const {controls,maintenance}=managedActions(c);
  const owner=c.owner||'未指定使用者';
  const origin=c.origin==='adopt'?'命令行导入':'平台创建';
  const title=c.owner||c.name;
  const gpu=gpus==='all'?'全部':gpus;
  const detail=c.state!=='running'?containerStates[c.state]:gpus==='all'?'':`${gpus} 张 GPU`;
  return `<details class="managed-container" name="managed" data-id="${esc(c.id)}" ${open?'open':''}>
    <summary class="managed-grid" data-flow="${esc(c.id)}" data-ready="${!!port&&c.initialized&&!c.error&&c.state==='running'}"
      title="${esc(`${title} · ${containerStates[c.state]||c.state||'状态未知'} · ${image}`)} · ${hardware}">
      <span class="managed-tap">
        <i class="status-mark" data-state="${esc(c.state)}" aria-hidden="true"></i>
        <code><span class="sr-only">SSH </span>${port||'未配置'}</code>
      </span>
      <span class="managed-spec">
        <strong class="record-title" title="${esc(title)}">${esc(title)}</strong>
        <span class="sr-only">${containerStatus(c.state)}</span>
        ${note?`<span class="managed-note">${note}</span>`:''}
        ${!note&&detail?`<span class="managed-extra" aria-hidden="true">${esc(detail)}</span>`:''}
        <small>${hardware}</small>
      </span>
    </summary>
    <div class="fold-clip"><div class="managed-details">
      <div class="inspector-name"><strong>${esc(owner)}</strong>${containerStatus(c.state)}</div>
      <div class="managed-signals">
        <span>SSH 端口<b>${port||'未配置'}</b></span>
        <span>GPU<b>${esc(gpu)}</b></span>
        <span>网络<b>${esc(network)}</b></span>
      </div>
      ${repeated?'<p class="managed-offline">仅显示已保存的配置，当前无法确认容器状态。</p>':c.error?`<p class="error-text">${esc(c.error)}</p>`:''}
      ${managedAccess(c,port)}
      ${controls}
      <dl>
        <dt>镜像</dt><dd><code>${esc(image)}</code></dd>
        <dt>容器名</dt><dd><code>${esc(c.name)}</code><span class="resource-tag">${origin}</span></dd>
        <dt>容器 ID</dt><dd>${containerIdentifier(c.id)}</dd>
      </dl>
      ${maintenance}
    </div></div>
  </details>`;
}
function emptyMessage(target,total){
  if(target==='')return '容器链接中的 ID 无效，请从使用者容器重新进入。';
  if(target!==null)return '找不到指定的已接管容器。该容器可能已删除或已解除接管。';
  return total?'没有匹配的容器，请调整筛选或搜索条件。':'尚无管理记录。';
}
function renderContainers(){
  const data=containerView.data;if(!data)return;
  const list=$('managedContainerRows');
  const active=list.querySelector('details[open]:not(:has(> [inert]))');
  const target=linkedContainer();
  const query=$('containerSearch').value.trim().toLowerCase(),filter=pager.filter;
  const counts={running:0,exited:0,other:0};
  const rows=data.managed.filter(c=>{
    const status=['running','exited'].includes(c.state)?c.state:'other';
    counts[status]++;
    if(target!==null)return target!==''&&c.id===target;
    if(filter!=='all'&&status!==filter)return false;
    if(fullID.test(query))return c.id===query;
    return [c.owner||'未指定使用者 未归属',c.name,c.id,c.spec.image,c.spec.port].join(' ').toLowerCase().includes(query);
  });
  const result=$('managedResultCount');
  result.hidden=!query&&target===null;
  result.textContent=`${rows.length} / ${filter==='all'?data.managed.length:counts[filter]} 个容器`;
  if(target!==null)result.insertAdjacentHTML('beforeend',' <button type="button" data-show-all>查看全部容器</button>');
  $('managedCount').textContent=data.managed.length;
  $('managedRunning').textContent=counts.running;
  $('managedStopped').textContent=counts.exited;
  $('managedOther').textContent=counts.other;
  const empty=emptyMessage(target,data.managed.length);
  const items=pager.slice(rows.sort((a,b)=>(sshPort(a)??Infinity)-(sshPort(b)??Infinity)));
  list.innerHTML=items.length?`<div class="managed-root">
    <svg aria-hidden="true"><use href="#container-box"/></svg>SSH 端口配置 ${esc(data.ssh_host||'')}
    <small class="tap-hint" aria-hidden="true">点按展开</small>
  </div>${items.map(c=>managedRow(c,(target??active?.dataset?.id)===c.id)).join('')}`:`<p class="empty">${empty}</p>`;
  const selected=list.querySelector('details[open]');
  if(active?.hasAttribute?.('data-preview'))selected?.setAttribute('data-preview','');
  if(active?.lastElementChild?.scrollTop&&selected)selected.lastElementChild.scrollTop=active.lastElementChild.scrollTop;
  containerControls();
}
function sshCommand(port){const d=containerView.data||{};return `ssh ${d.proxy_jump?'-J '+d.proxy_jump+' ':''}-p ${port} root@${d.ssh_host||'<主机地址>'}`;}
async function refreshContainers(){
  const generation=platform.generation,sequence=++containerView.sequence;
  const data=await api('/api/containers');
  if(generation!==platform.generation||sequence!==containerView.sequence)return;
  containerView.data=data;
  $('containerAvailability').textContent=data.error||'';
  if(containerView.permissions)renderPermissions();
  renderContainers();
}
async function containerTask(fn){
  if(containerView.busy||!platform.user)return;
  const generation=platform.generation;
  containerView.busy=true;
  containerControls();
  $('containersStatus').textContent='';
  $('containersError').textContent='';
  $('containerActionError').textContent='';
  $('containerPermissionError').textContent='';
  $('containerPermissionDialogError').textContent='';
  try{await fn(generation);}
  catch(error){
    if(generation!==platform.generation)return;
    const target=$('containerActionDialog').open?'containerActionError':
      $('containerPermissionDialog').open?'containerPermissionDialogError':'containersError';
    $(target).textContent=error.message;
  }
  finally{if(generation===platform.generation){containerView.busy=false;containerControls();}}
}
function showContainerCredentials(value){
  $('containerCredentials').textContent=`容器：${value.name}\nroot 密码：${value.password}\n${sshCommand(value.port)}${value.warning?"\n\n"+value.warning:""}`;
  $('containerCredentialsDialog').showModal();
}
function showCreate(visible){
  $('containerCreatePanel').hidden=!visible;
  $('containerCreateToggle').setAttribute('aria-expanded',String(visible));
  if(visible)$('newContainerName').focus();
  else $('createContainerForm').reset();
  containerControls();
}
function resetContainers(){
  containerView.sequence++;Object.assign(containerView,{busy:false,data:null,action:null,permissions:null,permissionAction:null});
  for(const id of ['containerActionDialog','containerCredentialsDialog','containerPermissionDialog'])if($(id).open)$(id).close();
  $('containerSudoPassword').value='';$('containerPermissionDialogError').textContent='';$('containerPermissionError').textContent='';
  $('containerPermissionAccount').textContent='检查运行 worker 的系统账号及已保存的数据目录。';
  $('containerGroupStatus').textContent='等待检查';$('containerDirectoryStatus').textContent='等待检查';$('containerDockerStatus').textContent='';$('containerSudoStatus').textContent='';
  $('containerCredentials').textContent='';$('managedContainerRows').innerHTML='';$('containersStatus').textContent='';$('containersError').textContent='';
  pager.reset();
  $('containerAvailability').textContent='';
  $('managedResultCount').textContent='';$('managedResultCount').hidden=true;
  for(const id of ['managedCount','managedRunning','managedStopped','managedOther'])$(id).textContent='';
  $('containerSettingsForm').reset();showCreate(false);
}
window.ContainersUI={reset:resetContainers,leave(){
  if(window.location?.hash!=='#containers')clearContainerLink();
},open(){containerTask(async generation=>{
  if(linkedContainer()!==null){
    pager.reset();
    $('managedContainerRows').innerHTML='';
    $('managedResultCount').hidden=true;
  }
  await refreshContainers();
  if(generation!==platform.generation)return;
  if(platform.user?.role==='admin'){
    const c=await api('/api/containers/settings');if(generation!==platform.generation)return;
    for(const [id,key] of Object.entries({containerEndpoint:'endpoint',containerDefaultImage:'image',containerBaseDir:'base_dir',containerStartPort:'start_port',containerSSHHost:'ssh_host',containerProxyJump:'proxy_jump'}))$(id).value=c[key];
    await refreshPermissions();
  }
});}};
$('containersRefresh').addEventListener('click',()=>containerTask(async generation=>{await refreshContainers();if(generation===platform.generation)await refreshPermissions();}));
$('containerPermissionsRefresh').addEventListener('click',()=>containerTask(refreshPermissions));
$('containerSettingsForm').addEventListener('submit',event=>{event.preventDefault();containerTask(async generation=>{
  const value={endpoint:$('containerEndpoint').value.trim(),image:$('containerDefaultImage').value.trim(),base_dir:$('containerBaseDir').value.trim(),start_port:Number($('containerStartPort').value),ssh_host:$('containerSSHHost').value.trim(),proxy_jump:$('containerProxyJump').value.trim()};
  await api('/api/containers/settings',{method:'PUT',body:JSON.stringify(value)});if(generation!==platform.generation)return;
  containerView.permissions=null;containerControls();$('containersStatus').textContent='容器配置已保存。';await refreshPermissions();if(generation===platform.generation)await refreshContainers();
});});
$('containerCreateToggle').addEventListener('click',()=>{
  if(platform.user?.role==='admin')showCreate($('containerCreatePanel').hidden);
});
$('containerCreateCancel').addEventListener('click',()=>{showCreate(false);$('containerCreateToggle').focus();});
$('newContainerNetwork').addEventListener('change',()=>{if($('newContainerNetwork').value!=='bridge')$('newContainerProxy').checked=false;containerControls();});
$('createContainerForm').addEventListener('submit',event=>{event.preventDefault();containerTask(async generation=>{
  const value={name:$('newContainerName').value.trim(),owner:$('newContainerOwner').value.trim(),image:$('newContainerImage').value.trim(),network:$('newContainerNetwork').value,port:Number($('newContainerPort').value),gpus:$('newContainerGPUs').value,local_proxy:$('newContainerProxy').checked,password:$('newContainerPassword').value};
  $('newContainerPassword').value='';$('containersStatus').textContent='正在创建容器并初始化密码…';
  let result;
  try{result=await api('/api/containers',{method:'POST',body:JSON.stringify(value)});}
  catch(error){
    if(generation===platform.generation){$('containersStatus').textContent='创建未完成，请根据错误提示处理；已登记的容器可重试初始化。';try{await refreshContainers();}catch(_){/* Preserve the original creation failure. */}}
    throw error;
  }
  if(generation!==platform.generation)return;
  $('containersStatus').textContent=`已创建 ${result.name}。${result.warning||""}`;showCreate(false);showContainerCredentials(result);await refreshContainers();
});});
const containerActionNames={start:'启动',stop:'停止',restart:'重启',delete:'删除',release:'解除接管',initialize:'初始化密码并启动'};
const actionHints={
  delete:'仅允许删除已停止的容器。容器可写层（含 /root）将永久删除，宿主机挂载目录与数据卷保留。',
  release:'仅解除平台管理记录，容器继续保持当前状态。之后可以通过命令行重新导入。',
  initialize:'为尚未完成初始化的容器生成新的随机 root 密码，并启动 SSH。',
  start:'启动此容器。'
};
$('managedContainerRows').addEventListener('click',copyContainerText);
$('managedContainerRows').addEventListener('click',event=>{
  const button=event.target.closest('[data-container-action]');if(!button||containerView.busy||platform.user?.role!=='admin')return;
  const row=containerView.data?.managed.find(c=>c.id===button.dataset.id);if(!row)return;
  const action=button.dataset.containerAction;containerView.action={row,action};
  $('containerActionTitle').textContent=`${containerActionNames[action]} ${row.name}`;
  const hint=actionHints[action]||'此操作会中断容器内正在执行的任务和 SSH 连接。';
  $('containerActionHint').textContent=row.owner?`使用者为 ${row.owner}。${hint}`:hint;
  $('containerActionSubmit').textContent=`确认${containerActionNames[action]}`;
  $('containerActionSubmit').className=['delete','release','stop','restart'].includes(action)?'danger':'primary';
  $('containerConfirmLabel').hidden=!['delete','release'].includes(action);$('containerConfirmName').required=!$('containerConfirmLabel').hidden;$('containerConfirmName').value='';$('containerActionError').textContent='';$('containerActionDialog').showModal();
});
$('containerActionForm').addEventListener('submit',event=>{event.preventDefault();containerTask(async generation=>{
  const {row,action}=containerView.action;
  const result=await api(`/api/containers/${row.id}/${action}`,{method:'POST',body:JSON.stringify({confirm:$('containerConfirmName').value})});
  if(generation!==platform.generation)return;
  $('containerActionDialog').close();if(result.password)showContainerCredentials(result);
  $('containersStatus').textContent=`${row.name}：${containerActionNames[action]}操作完成。${result.warning||""}`;await refreshContainers();
});});
$('containerActionClose').addEventListener('click',()=>$('containerActionDialog').close());
$('containerActionDialog').addEventListener('cancel',event=>{if(containerView.busy)event.preventDefault();});
$('containerCredentialsClose').addEventListener('click',()=>{$('containerCredentials').textContent='';$('containerCredentialsDialog').close();});
$('containerCredentialsDialog').addEventListener('close',()=>{$('containerCredentials').textContent='';});

function openPermissionRepair(action){
  const p=containerView.permissions;if(containerView.busy||!p||platform.user?.role!=='admin')return;
  if(p.sudo_error||(action==='docker_group'?(p.uid===0||p.group_member):p.directory_writable))return;
  containerView.permissionAction={action,base_dir:p.base_dir,endpoint:p.endpoint};
  $('containerPermissionTitle').textContent=action==='docker_group'?'加入 Docker 组':'设置数据目录 ACL';
  $('containerPermissionHint').textContent=action==='docker_group'?`使用 ${p.username} 的 sudo 权限将此账号加入 docker 组（不存在时创建）。完成后请重启 worker。`:`使用 ${p.username} 的 sudo 权限为 ${p.base_dir} 添加该账号的读、写和进入目录权限。目录不存在时创建；父目录须已存在。不递归修改已有数据。`;
  $('containerSudoPassword').value='';$('containerPermissionDialogError').textContent='';$('containerPermissionDialog').showModal();$('containerSudoPassword').focus();
}
$('containerGroupRepair').addEventListener('click',()=>openPermissionRepair('docker_group'));
$('containerDirectoryRepair').addEventListener('click',()=>openPermissionRepair('directory'));
$('containerPermissionForm').addEventListener('submit',event=>{event.preventDefault();containerTask(async generation=>{
  if(!containerView.permissionAction)return;
  const request={method:'POST',body:JSON.stringify({...containerView.permissionAction,sudo_password:$('containerSudoPassword').value})};
  $('containerSudoPassword').value='';
  let p;
  try{p=await api('/api/containers/permissions',request);}
  finally{request.body='';}
  if(generation!==platform.generation)return;
  containerView.permissions=p;renderPermissions();$('containerPermissionDialog').close();
  $('containersStatus').textContent=p.restart_required?'权限操作已完成。请重启 worker 使 Docker 组权限生效，再重新检查。':'权限操作已完成，已重新检查当前状态。';
  await refreshContainers();
});});
$('containerPermissionClose').addEventListener('click',()=>{if(!containerView.busy){$('containerSudoPassword').value='';containerView.permissionAction=null;$('containerPermissionDialog').close();}});
$('containerPermissionDialog').addEventListener('cancel',event=>{if(containerView.busy)event.preventDefault();else $('containerSudoPassword').value='';});
$('containerPermissionDialog').addEventListener('close',()=>{if(!$('containerPermissionDialog').open){$('containerSudoPassword').value='';containerView.permissionAction=null;}});

})();
