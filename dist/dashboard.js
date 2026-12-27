'use strict';
window.DashboardUI={
  open(){$('dashboardRefresh').hidden=false;},
  leave(){$('dashboardRefresh').hidden=true;},
  reset(){
    this.leave();
    $('welcomeUser').textContent='';
    $('dashboardStorageStatus').textContent='';
    $('dashboardDisks').replaceChildren();
    $('nodeDisks').replaceChildren();
  },
  read:()=>api('/api/state'),
  render(disks){
    $('welcomeUser').textContent=platform.user.username;
    $('dashboardStorageStatus').textContent=disks.length?`${disks.length} 个在线分区`:'暂无分区信息';
    const cards=DiskCapacity.cards(disks);
    for(const id of ['dashboardDisks','nodeDisks']) $(id).innerHTML=cards;
  }
};
$('dashboardRefresh').addEventListener('click',()=>act(syncState,$('dashboardRefresh')));
