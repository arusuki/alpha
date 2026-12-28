'use strict';
(()=>{
window.SettingsUI={
  reset(){
    $('settingsUsername').textContent='';$('settingsRole').textContent='';$('usersBody').innerHTML='';$('auditList').innerHTML='';$('createUserForm').reset();
  },
  open(){
    if(!platform.user)return;
    $('settingsUsername').textContent=platform.user.username;$('settingsRole').textContent=platform.user.role==='admin'?'管理员':'只读';
    if(platform.user.role==='admin')act(loadAccounts);
  },
};
const actionNames = {
  'member.node_permissions':'修改使用者节点权限',
  'member.invitation.update':'修改注册邀请码',
  'member.password.change':'修改使用者密码',
  'member.password.reset':'重置使用者密码',
  'member.token.rotate':'更换使用者令牌',
  'member.delete.request':'提交删除使用者请求',
  'member.delete':'删除使用者',
  'member.keys.change':'修改使用者公钥',
  'member.resources.retry':'重试分配使用者资源',
  'member.container.request':'提交使用者容器申请',
  'member.container.adopt':'接管使用者容器',
  'member.containers.unassign':'解除使用者容器归属',
  'bastion.key.sync':'补齐跳板用户公钥',
  'bastion.resource.update':'修改分享节点',
  'bastion.resource.remove':'移除分享节点',
  'bastion.ssh.settings':'修改跳板 SSH 设置',
  'bastion.ssh.generate':'生成跳板 SSH 密钥',
  'bastion.ssh.delete':'删除跳板 SSH 密钥',
  'bastion.invite.sync':'同步分享邀请',
  'bastion.invite.absent':'标记分享邀请已失效',
  'tailscale.settings':'修改 Tailscale 设置',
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
  'cluster.node.reconnect':'重新连接节点',
  'interconnect.settings':'修改容器互联设置',
  'interconnect.attach':'接入容器互联网络',
  'interconnect.detach':'断开容器互联网络',
  'interconnect.save':'保存容器互联规则',
  'interconnect.disable':'停用容器互联规则',
  'interconnect.delete':'删除容器互联规则',
  'interconnect.retry':'重试下发容器互联配置',
  'interconnect.probe':'测试容器互联连通性',
  'interconnect.apply':'应用容器互联配置',
  'mihomo.settings':'修改代理配置',
  'mihomo.apply':'应用代理配置',
  'mihomo.start':'启动代理服务',
  'mihomo.stop':'停止代理服务',
  'mihomo.restart':'重启代理服务',
  'mihomo.select':'选择代理出口',
  'mihomo.service':'操作节点代理服务',
  'mihomo.selection':'选择节点代理出口',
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
  'container.password.reset':'重置容器密码',
  'rootless.owner':'设置 Rootless 容器归属',
  'service.settings':'修改节点服务设置',
  'service.start':'启动节点服务',
  'service.stop':'停止节点服务',
  'service.restart':'重启节点服务',
  'service.apply':'应用节点服务配置',
  'container.permissions.start':'开始修复节点权限',
  'container.permissions.completed':'节点权限修复完成',
  'container.permissions.failed':'节点权限修复失败',
  'storage.workspace.open':'启动磁盘采集容器',
  'storage.workspace.close':'关闭磁盘采集容器',
  'user.create':'创建账号',
  'user.update':'修改账号权限',
  'user.password':'修改登录密码',
  'database.upgrade':'升级数据库',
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
  $('auditList').innerHTML=audit.events.map(e=>`<div class="audit-row"><span>${esc(dateTime(e.at))}</span><b>${esc(e.actor)}</b><span>${esc(Object.hasOwn(actionNames,e.action)?actionNames[e.action]:e.action)}</span><span>${esc(e.detail)}</span></div>`).join('') || '<p>暂无操作记录</p>';
}
$('passwordButton').addEventListener('click',()=>{$('passwordForm').reset();$('passwordError').textContent='';$('passwordDialog').showModal();});
$('closePassword').addEventListener('click',()=>$('passwordDialog').close());
$('passwordForm').addEventListener('submit',async e=>{e.preventDefault();const button=e.submitter;if(button)button.disabled=true;try{await api('/api/password',{method:'POST',body:JSON.stringify({old_password:$('oldPassword').value,new_password:$('changedPassword').value})});$('passwordDialog').close();showAuth(false,'密码已修改，请使用新密码登录。');}catch(error){$('passwordError').textContent=error.message;}finally{if(button)button.disabled=false;}});
$('createUserForm').addEventListener('submit',e=>{e.preventDefault();act(async notify=>{
  const generation=platform.generation;
  await api('/api/users',{method:'POST',body:JSON.stringify({username:$('newUsername').value,password:$('newPassword').value,role:$('newRole').value})});
  if(generation!==platform.generation)return;
  $('createUserForm').reset();
  await loadAccounts();
  notify('账号已创建。');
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
})();
