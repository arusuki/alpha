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
  function bindDial(dial,edit){
    const input=dial.querySelector('input');
    function point(e){
      const box=dial.getBoundingClientRect();
      const x=e.clientX-box.left-box.width/2,y=e.clientY-box.top-box.height/2;
      if(Math.hypot(x,y)<6)return;
      const angle=Math.atan2(x,-y)*180/Math.PI;
      const fraction=Math.max(0,Math.min(1,(angle+135)/270));
      input.value=Number(input.min)+fraction*(input.max-input.min);
      edit();
    }
    input.oninput=edit;
    input.onpointerdown=e=>{
      if(e.button!==0)return;
      e.preventDefault();
      input.focus();
      input.setPointerCapture(e.pointerId);
      point(e);
    };
    input.onpointermove=e=>{if(input.hasPointerCapture(e.pointerId))point(e);};
    return input;
  }

  function pollControl(area,session){
    area.hidden=false;
    area.innerHTML=`<div class="poll-setting">
      <div class="poll-dial"><i></i><input type="range" min="5" max="240" step="5" aria-label="整盘同步周期（分钟）"></div>
      <div class="poll-value"><strong>整盘同步周期</strong>
        <div><button data-less aria-label="减少 5 分钟">−</button><output></output><button data-more aria-label="增加 5 分钟">+</button></div></div>
      <div class="poll-timing"><strong></strong><small></small></div>
      <button data-apply>应用周期</button><button data-recheck>立即同步</button>
      <span role="status" aria-live="polite"></span>
    </div>`;
    const find=selector=>area.querySelector(selector);
    const dial=find('.poll-dial'),apply=find('[data-apply]'),feedback=find('[role=status]');
    let status=session.usage.poll,saving=false,edited=false;
    const controller=new AbortController();
    const input=bindDial(dial,()=>{feedback.textContent='';draw();});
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
      dial.style.setProperty('--sweep',270*(value-input.min)/(input.max-input.min)+'deg');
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
  const disk=OnlineDisk.create(root,{active,request,admin:{render,pollControl}});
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
