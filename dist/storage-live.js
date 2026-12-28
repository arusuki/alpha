'use strict';
window.StorageWorkspace=(()=>{
  const root=$('onlineStorage');
  let ownerId;
  $('closeOwner').addEventListener('click',()=>$('ownerDialog').close());
  $('ownerForm').addEventListener('submit',e=>{e.preventDefault();act(async notify=>{
    const {generation}=platform,id=ownerId;
    const result=await api('/api/owners',{method:'PUT',body:JSON.stringify({container_id:ownerId,owner:$('ownerInput').value})});
    if(generation!==platform.generation||id!==ownerId)return;
    $('ownerDialog').close();
    notify(result.warning||'容器所属用户已保存。');
    window.StorageWorkspace.open();
  },e.submitter);});
  const route='/api/storage/workspace';
  const active=()=>platform.page==='overview'&&platform.user?.role==='admin'&&!document.hidden;
  const request=(body,signal)=>api(route,{method:'POST',body:JSON.stringify(body),signal});
  function ownerControl(area,target){
    area.innerHTML='<button data-owner>设置容器归属</button>';
    area.querySelector('button').onclick=()=>{
      ownerId=target.id;
      const label=target.accounting?'未绑定 · 仅统计为 '+target.accounting:'未归属';
      $('ownerContainer').textContent=(target.owner||label)+' · '+target.id.slice(0,8);
      $('ownerInput').value=target.owner||'';
      $('ownerDialog').showModal();
    };
  }
  function mountChange(area,session){
    area.innerHTML='<span>容器、挂载或归属配置已变化，当前仍显示原统计范围。</span><button data-sync>更新挂载</button>';
    const button=area.querySelector('button');
    button.onclick=async()=>{
      if(!confirm('更新此节点的只读挂载？目录浏览会短暂中断，业务容器会继续运行。'))return;
      button.disabled=true;
      button.textContent='正在更新…';
      try{
        await request({action:'sync',session:session.session});
        if(button.isConnected)await disk.open();
      }catch(error){
        button.disabled=false;
        button.textContent='更新挂载';
        if(active()&&button.isConnected)message(error.message);
      }
    };
  }
  function pollControl(area,session){
    area.hidden=false;
    area.innerHTML=`<div class="poll-setting">
      <div class="poll-timing"><strong></strong><small></small></div>
      <button data-tune aria-expanded="false" aria-controls="pollEditor"></button>
      <button data-recheck>立即同步</button>
      <div class="poll-value" id="pollEditor" hidden>
        <span>同步间隔 · 5–240 分钟</span><button data-less aria-label="减少 5 分钟">−</button>
        <input type="range" min="5" max="240" step="5" aria-label="整盘同步周期（分钟）">
        <button data-more aria-label="增加 5 分钟">+</button>
        <output></output><button data-apply>应用周期</button>
      </div>
      <span role="status" aria-live="polite"></span>
    </div>`;
    const find=selector=>area.querySelector(selector);
    const tune=find('[data-tune]'),editor=find('.poll-value'),apply=find('[data-apply]'),feedback=find('[role=status]');
    let status=session.usage.poll,saving=false,edited=false;
    const controller=new AbortController();
    const input=find('input');
    tune.onclick=()=>{
      editor.hidden=!editor.hidden;
      tune.setAttribute('aria-expanded',String(!editor.hidden));
      if(!editor.hidden)input.focus({preventScroll:true});
    };
    input.oninput=()=>{feedback.textContent='';draw();};
    input.value=status.interval_minutes;
    function duration(seconds){
      return seconds<60?seconds+' 秒':Math.ceil(seconds/60)+' 分钟';
    }
    function timing(minutes){
      const stamp=at=>new Date(at*1000).toLocaleString('zh-CN',{month:'numeric',day:'numeric',hour:'2-digit',minute:'2-digit',hour12:false});
      const {started,finished,last_seconds:last,estimated_finish:end,queued_seconds:queued}=status;
      const next=Math.max(started+minutes*60,finished||end||0,Math.floor(Date.now()/1000));
      find('.poll-timing strong').textContent=finished?'预计下轮完成 '+stamp(next+last):
        end?'预计本轮完成 '+stamp(end):last?'正在同步 · 本轮用时已超出预估':'首次同步中 · 正在统计目录';
      const hint=last?'上轮用时 '+duration(last):queued?'已排队任务约需 '+duration(queued)+'，仍在发现目录':'首轮结束后可估算完成时间';
      find('.poll-timing small').textContent=hint+(last>minutes*60?' · 超过周期时连续复查':
        ' · 下轮计划 '+stamp(next));
    }
    function draw(){
      const value=Number(input.value);
      edited=value!==status.interval_minutes;
      const label=value%60?value+' 分钟':value/60+' 小时';
      input.setAttribute('aria-valuetext',label);
      find('output').textContent=label;
      tune.textContent=(edited?'待应用 ':'周期 ')+label;
      input.disabled=saving;
      find('[data-less]').disabled=saving||value===Number(input.min);
      find('[data-more]').disabled=saving||value===Number(input.max);
      apply.disabled=saving||!edited;
      find('[data-recheck]').disabled=saving||!status.finished||edited;
      timing(value);
    }
    find('[data-less]').onclick=()=>{input.stepDown();input.oninput();};
    find('[data-more]').onclick=()=>{input.stepUp();input.oninput();};
    apply.onclick=()=>submit({action:'poll',interval_minutes:Number(input.value)});
    find('[data-recheck]').onclick=()=>submit({action:'recheck'});
    async function submit(params){
      saving=true;
      feedback.textContent=params.action==='poll'?'正在保存…':'正在启动同步…';
      draw();
      try{
        const saved=await request({...params,session:session.session},controller.signal);
        if(controller.signal.aborted)return;
        status=saved;
        feedback.textContent=params.action==='poll'?'周期已保存':'同步已开始';
      }catch(error){
        if(!controller.signal.aborted)feedback.textContent=error.message;
      }finally{
        saving=false;
        if(!controller.signal.aborted)draw();
      }
    };
    draw();
    return {
      update(data){
        if(!data||saving)return;
        if(status.interval_minutes!==data.interval_minutes||data.finished&&feedback.textContent==='同步已开始')feedback.textContent='';
        status=data;
        if(!edited)input.value=data.interval_minutes;
        draw();
      },
      close(){controller.abort();area.hidden=true;area.replaceChildren();}
    };
  }
  const disk=OnlineDisk.create(root,{active,request,admin:{tools:$('storageTools'),ownerControl,mountChange,pollControl}});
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
