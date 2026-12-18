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
