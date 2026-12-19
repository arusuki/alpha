'use strict';
window.StorageWorkspace=(()=>{
  const root=$('onlineStorage');
  let ownerId;
  $('closeOwner').addEventListener('click',()=>$('ownerDialog').close());
  $('ownerForm').addEventListener('submit',e=>{e.preventDefault();act(async()=>{
    const result=await api('/api/owners',{method:'PUT',body:JSON.stringify({container_id:ownerId,owner:$('ownerInput').value})});
    $('ownerDialog').close();
    message(result.warning||'容器所属用户已保存。');
    window.StorageWorkspace.open();
  },e.submitter);});
  const route='/api/storage/workspace';
  const active=()=>platform.page==='overview'&&platform.user?.role==='admin'&&!document.hidden;
  const request=(body,signal)=>api(route,{method:'POST',body:JSON.stringify(body),signal});
  function render(area,session,target,path){
    area.innerHTML=`<details><summary>运维操作</summary>
      <div>常驻只读挂载 · 交互终端每次限时 15 分钟</div>
      ${target?'<button data-copy>复制进入目录的命令</button><button data-owner>设置归属</button>':''}
      <button data-sync>更新节点挂载</button>
    </details>`;
    if(target){
      area.querySelector('[data-copy]').onclick=async e=>{
        const cmd="docker --host unix:///var/run/docker.sock exec -it -w '"+path.replaceAll("'","'\\''")+"' "+session.session+" /usr/bin/timeout --foreground --signal=KILL 900s /bin/sh";
        try{await AlphaClipboard.writeText(cmd);e.target.textContent='已复制';}catch{message(cmd);}
      };
      area.querySelector('[data-owner]').onclick=()=>{
        ownerId=target.id;
        $('ownerContainer').textContent=target.owner||'未归属 · '+target.id.slice(0,8);
        $('ownerInput').value=target.owner||'';
        $('ownerDialog').showModal();
      };
    }
    area.querySelector('[data-sync]').onclick=()=>sync(session);
  }
  async function sync(session){
    if(!confirm('挂载有变化时会重建共享容器并断开交互终端，继续吗？'))return;
    try{
      await request({action:'sync',session:session.session});
      if(active())return disk.open();
    }catch(error){message(error.message);}
  }
  const disk=OnlineDisk.create(root,{active,request,admin:{render}});
  document.addEventListener('visibilitychange',()=>{
    if(document.hidden)disk.pause();
    else if(active())disk.resume();
  });
  return {...disk,open(){
    root.hidden=platform.user?.role!=='admin';
    if(root.hidden)$('nodeDisks').hidden=false;
    if(active())return disk.open();
  }};
})();
