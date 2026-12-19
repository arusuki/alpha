'use strict';
window.SettingsUI={
  reset(){
    $('settingsUsername').textContent='';$('settingsRole').textContent='';$('usersBody').innerHTML='';$('auditList').innerHTML='';$('createUserForm').reset();
  },
  open(){
    if(!platform.user)return;
    $('settingsUsername').textContent=platform.user.username;$('settingsRole').textContent=platform.user.role==='admin'?'管理员':'只读';
    if(platform.user.role==='admin')loadAccounts().catch(error=>{if(platform.user)message(error.message);});
  },
};
const actionNames = {
  'member.node_permissions':'修改使用者节点权限',
  'bastion.key.sync':'补齐跳板用户公钥',
  'bastion.key.clean':'清理 free 跳板公钥',
  'bastion.account.init.start':'安装跳板开始',
  'bastion.account.init.completed':'安装跳板完成',
  'bastion.account.init.failed':'安装跳板失败',
  'bastion.account.adopt.start':'接管跳板开始',
  'bastion.account.adopt.completed':'接管跳板完成',
  'bastion.account.adopt.failed':'接管跳板失败',
  'bastion.account.release.start':'取消跳板接管开始',
  'bastion.account.release.completed':'取消跳板接管完成',
  'bastion.account.release.failed':'取消跳板接管失败',
  'bastion.account.delete.start':'删除跳板账号开始',
  'bastion.account.delete.completed':'删除跳板账号完成',
  'bastion.account.delete.failed':'删除跳板账号失败',
  'cluster.node.add':'添加节点',
  'cluster.node.update':'修改节点连接',
  'cluster.node.remove':'移除节点连接',
  'member.schema':'修改使用者注册配置',
  'member.register':'登记机器使用者',
  'member.invitation.create':'生成注册邀请码',
  'member.invitation.revoke':'作废注册邀请码',
  'member.invitation.delete':'删除注册邀请码',
  'container.create':'创建容器',
  'container.adopt':'接管容器',
  'container.start':'启动容器',
  'container.stop':'停止容器',
  'container.restart':'重启容器',
  'container.delete':'删除容器',
  'container.release':'解除容器接管',
  'container.initialize':'初始化容器密码',
  'container.settings':'修改容器配置',
  'container.permissions.start':'开始修复节点权限',
  'container.permissions.completed':'节点权限修复完成',
  'container.permissions.failed':'节点权限修复失败',
  'storage.workspace.open':'启动节点运维容器',
  'storage.workspace.close':'关闭节点运维容器',
  'user.create':'创建账号',
  'user.update':'修改账号权限',
  'user.password':'修改登录密码',
  'session.login':'登录',
  'container.owner':'设置容器归属'
};
async function loadAccounts() {
  const generation=platform.generation;
  const [users,audit]=await Promise.all([api('/api/users'),api('/api/audit')]);
  if(generation!==platform.generation || !platform.user)return;
  $('usersBody').innerHTML=users.users.map(u=>`<tr>
      <td>${esc(u.username)}${u.id===platform.user.id?'<span class="sub">当前账号</span>':''}</td>
      <td>${u.id===platform.user.id?'管理员':`<select aria-label="${esc(u.username)} 的角色" data-user-role="${esc(u.id)}" data-enabled="${u.enabled}">
      <option value="viewer" ${u.role==='viewer'?'selected':''}>只读</option>
      <option value="admin" ${u.role==='admin'?'selected':''}>管理员</option></select>`}</td>
      <td>${u.enabled?'已启用':'已禁用'}</td>
      <td>${u.id!==platform.user.id?`<button data-user-id="${esc(u.id)}" data-user-enabled="${u.enabled?0:1}" data-role="${esc(u.role)}">${u.enabled?'禁用':'启用'}</button>`:'—'}</td></tr>`).join('');
  $('auditList').innerHTML=audit.events.map(e=>`<div class="audit-row"><span>${esc(dateTime(e.at))}</span><b>${esc(e.actor)}</b><span>${esc(actionNames[e.action]||e.action)}</span><span>${esc(e.detail)}</span></div>`).join('') || '<p>暂无操作记录</p>';
}
$('passwordButton').addEventListener('click',()=>{$('passwordForm').reset();$('passwordError').textContent='';$('passwordDialog').showModal();});
$('closePassword').addEventListener('click',()=>$('passwordDialog').close());
$('passwordForm').addEventListener('submit',async e=>{e.preventDefault();const button=e.submitter;if(button)button.disabled=true;try{await api('/api/password',{method:'POST',body:JSON.stringify({old_password:$('oldPassword').value,new_password:$('changedPassword').value})});$('passwordDialog').close();showAuth(false,'密码已修改，请使用新密码登录。');}catch(error){$('passwordError').textContent=error.message;}finally{if(button)button.disabled=false;}});
$('createUserForm').addEventListener('submit',e=>{e.preventDefault();act(async()=>{
  await api('/api/users',{method:'POST',body:JSON.stringify({username:$('newUsername').value,password:$('newPassword').value,role:$('newRole').value})});
  $('createUserForm').reset();await loadAccounts();message('账号已创建。');
},e.submitter);});
$('reloadAudit').addEventListener('click',()=>act(()=>loadAccounts(),$('reloadAudit')));
$('usersBody').addEventListener('click',e=>{
  const button=e.target.closest('button');
  if(!button || platform.user?.role!=='admin')return;
  if(button.dataset.userId)act(async()=>{await api(`/api/users/${button.dataset.userId}`,{method:'PATCH',body:JSON.stringify({enabled:button.dataset.userEnabled==='1',role:button.dataset.role})});await loadAccounts();},button);
});
$('usersBody').addEventListener('change',e=>{
  const el=e.target;if(el.dataset && el.dataset.userRole)act(async()=>{try{await api(`/api/users/${el.dataset.userRole}`,{method:'PATCH',body:JSON.stringify({enabled:el.dataset.enabled==='1',role:el.value})});}finally{await loadAccounts();}},el);
});
