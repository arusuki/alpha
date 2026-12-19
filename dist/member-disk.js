'use strict';
// Both entry points share navigation, rendering and the refresh lifecycle.
// The member transport only returns the caller's authorized mount list.
const OnlineDisk = (() => {
  const {esc}=DiskCapacity;
  const markup=`<div class="online-disks" data-slot="volumes"></div>
    <section class="live-panel">
      <div class="live-top"><button data-action="home" hidden>← 整盘</button><label>按归属进入<select aria-label="按归属进入" data-slot="target"></select></label>
        <span data-slot="owner"></span>
        <button data-action="connect">重新连接</button></div>
      <div class="live-target-name" data-slot="fullName"></div>
      <div class="live-mounts" role="status" data-slot="mounts"></div>
      <p class="live-info" role="status" data-slot="notice"></p>
      <section data-slot="overview" hidden>
        <nav class="usage-volumes" data-slot="partitions" aria-label="分区"></nav>
        <div data-slot="poll" hidden></div>
        <header class="usage-heading"><button data-action="all" hidden>← 全部归属</button><h3 data-slot="heading"></h3>
          <div class="usage-modes" role="group" aria-label="用量视图" hidden>
            <button data-mode="chart"><svg viewBox="0 0 16 16" aria-hidden="true"><circle cx="8" cy="8" r="5.5" stroke-width="3" stroke-dasharray="23 2 8 2"/></svg>分布图</button>
            <button data-mode="rank"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M2 3h12M2 8h8M2 13h5" stroke-width="2.4"/></svg>占用排行</button>
          </div>
        </header>
        <div class="usage-figure" data-slot="distribution"></div>
        <section class="usage-ranking" hidden>
          <div class="rank-tools">
            <label><svg viewBox="0 0 16 16" aria-hidden="true"><circle cx="6.5" cy="6.5" r="5"/><path d="m10 10 4.5 4.5"/></svg>
              <input type="search" aria-label="搜索用量排行" autocomplete="off"></label>
            <button data-skip></button><span role="status"></span>
          </div>
          <div class="rank-columns" aria-hidden="true"><span></span><span>相对大小</span><span>占用量</span><span></span></div>
          <div class="rank-list"></div>
          <nav aria-label="排行翻页"><button data-step="-1">上一页</button><span></span><button data-step="1">下一页</button></nav>
        </section>
        <p class="usage-note" data-slot="limits"></p>
        <p class="usage-note" data-slot="breakdown"></p>
      </section>
      <div data-slot="browser" hidden>
        <div class="live-path"><nav data-slot="sources" aria-label="存储来源"></nav>
          <span data-slot="scope"></span></div>
        <div class="live-location"><nav aria-label="当前目录" data-slot="crumbs"></nav>
          <button data-action="expand" hidden>索引直接子目录</button></div>
        <div class="usage-figure" data-slot="chart"></div>
        <div class="live-caption"><span role="status" data-slot="progress"></span>
          <span data-slot="coverage"></span></div>
        <div class="live-list-title"><h3>文件与目录</h3><span data-slot="time"></span><button data-action="reload">刷新文件</button></div>
        <div class="live-columns"><span>名称</span><span>实际占用</span><span>占比</span><span>修改时间</span></div>
        <ul class="live-list" data-slot="files"></ul>
        <div class="live-pager"><button data-action="prev">上一页</button><span data-slot="page"></span><button data-action="next">下一页</button></div>
      </div>
    </section>`;

  const short=id=>id.slice(0,8);
  function ownerLabel(t,targets){
    if(!t.owner)return '未归属 · '+short(t.id);
    return t.owner+(targets.filter(row=>row.owner===t.owner).length>1?' · '+short(t.id):'');
  }
  const leaders=7,pageSize=8;
  function subtotal(rows){
    return {
      allocated:rows.reduce((sum,r)=>sum+r.allocated,0),
      pending:rows.some(r=>r.pending),gaps:rows.some(r=>r.gaps)
    };
  }
  function ranking(root){
    const panel=root.querySelector('.usage-ranking'),list=panel.querySelector('.rank-list');
    const search=panel.querySelector('input'),skip=panel.querySelector('[data-skip]');
    const nav=panel.querySelector('nav'),status=panel.querySelector('[role=status]');
    const columns=panel.querySelector('.rank-columns');
    skip.textContent='隐藏前 '+leaders+' 项';
    let rows,total,state;
    function draw(){
      const query=state.query.trim().toLowerCase();
      const matched=rows.filter(r=>!(state.skip&&r.rank<=leaders)&&(
        r.name.toLowerCase().includes(query)||r.container?.includes(query)||r.lines?.some(l=>l.container?.includes(query))));
      const pages=Math.ceil(matched.length/pageSize);
      state.page=Math.min(state.page,Math.max(0,pages-1));
      const start=state.page*pageSize,peak=matched[0]?.allocated;
      skip.setAttribute('aria-pressed',state.skip);
      status.textContent=matched.length?`${matched.length} 项 · 合计 ${Usage.amount(subtotal(matched))}`:'没有匹配项';
      columns.hidden=!matched.length;
      const body=matched.slice(start,start+pageSize).map(r=>{
        const button=r.pick!=null,tag=button?'button':'div';
        return `<${tag} class="usage-rank" ${button?'data-pick="'+r.pick+'"':''}>
          <small>${r.rank}</small><span>${esc(r.name)}</span>
          <i aria-hidden="true"><b style="width:${DiskCapacity.percent(r.allocated,peak)}%"></b></i>
          <strong>${Usage.amount(r)}</strong><small>${DiskCapacity.percentLabel(r.allocated,total)}</small>
        </${tag}>`;
      }).join('')||'<p>试试其他关键词，或清除筛选条件。</p>';
      if(list.rendered!==body){list.innerHTML=body;list.rendered=body;}
      nav.hidden=pages<=1;
      nav.querySelector('span').textContent=`${state.page+1} / ${pages}`;
      nav.firstElementChild.disabled=!start;
      nav.lastElementChild.disabled=state.page+1>=pages;
    }
    search.oninput=()=>{state.query=search.value;state.page=0;draw();};
    skip.onclick=()=>{state.skip=!state.skip;state.page=0;draw();};
    for(const button of nav.querySelectorAll('button'))button.onclick=()=>{
      state.page+=Number(button.dataset.step);
      draw();
      if(list.getBoundingClientRect().top<0)list.scrollIntoView({block:'start'});
    };
    return {
      show(items,size,view,detail){
        state=view;total=size;
        rows=items.map((row,i)=>({...row,rank:i+1}));
        panel.hidden=false;
        if(search.value!==state.query)search.value=state.query;
        search.placeholder=detail?'搜索来源或容器 ID':'搜索归属或容器 ID';
        columns.firstElementChild.textContent=detail?'排名 · 来源':'排名 · 归属';
        columns.lastElementChild.textContent=detail?'组内占比':'占比';
        draw();
      },
      clear(){
        if(panel.hidden)return;
        panel.hidden=true;
        rows=[];state=null;
        search.value=status.textContent='';
        list.rendered=null;
        list.replaceChildren();
      }
    };
  }
  function overview(root,showSource){
    const chart=root.querySelector('[data-slot=distribution]'),tip=root.querySelector('[data-slot=breakdown]');
    const heading=root.querySelector('[data-slot=heading]'),note=root.querySelector('[data-slot=limits]');
    const nav=root.querySelector('[data-slot=partitions]'),back=root.querySelector('[data-action=all]');
    const modes=root.querySelector('.usage-modes'),ranks=ranking(root);
    const {fmt,percentLabel}=DiskCapacity;
    let data,part,selected,rank,parentRank,picks=[];
    function update(newData,passive=false){
      data=newData;
      const disk=data.disks.find(d=>d.mount===part)||data.disks[0];
      if(!disk){heading.textContent='没有可用分区';return;}
      part=disk.mount;
      const html=data.disks.map((d,i)=>`<button data-part="${i}" aria-pressed="${d===disk}">
        <strong>${esc(d.mount)}</strong><small>${esc(d.fs)}</small><span>${percentLabel(d.used,d.total)} 已用</span>
        <i><u style="width:${DiskCapacity.percent(d.used,d.total)}%"></u></i>
        <small>${fmt(d.total)} 总量 · ${fmt(d.available)} 可用</small></button>`).join('');
      if(nav.innerHTML!==html)nav.innerHTML=html;
      const groups=disk.groups.map(g=>({...g,color:g.kind==='host'?'#586b60':g.kind==='shared'?'#bf8e48':null}));
      if(disk.difference>0)groups.push({
        name:'待归属与系统开销',allocated:disk.difference,kind:'unknown',color:'#d6d3c9',lines:[]
      });
      groups.sort((a,b)=>b.allocated-a.allocated||a.name.localeCompare(b.name));
      const group=groups.find(g=>selected===g.kind+'/'+g.name);
      const pending=disk.pending?`还有 ${disk.pending.toLocaleString()} 个目录待统计`:'';
      const gaps=disk.gaps?`${disk.gaps.toLocaleString()} 处无法完整核验，请检查挂载和权限`:'';
      const excess=disk.difference<0?'已归属超出当前已用 '+fmt(-disk.difference):'';
      note.textContent=[pending,gaps,excess,'按实际分配块去重','后台定期复查，统计可能滞后',data.updated?'归属变更于 '+Usage.time(data.updated):''].filter(Boolean).join(' · ');
      if(passive&&root.querySelector('[data-slot=distribution] .linked,.usage-rank:is(:focus,:hover)'))return;
      chart.parentElement.classList.toggle("updating",passive);
      back.hidden=!group;
      heading.textContent=group?group.name+' · 用量明细':'按归属查看';
      if(group)detail(group);
      else{
        if(selected)backToGroups();
        summary(groups,disk);
      }
    }
    function render(title,total,rows,description){
      modes.hidden=rows.length<=leaders+1;
      if(modes.hidden)rank=null;
      for(const button of modes.children)button.setAttribute('aria-pressed',button.dataset.mode===(rank?'rank':'chart'));
      tip.textContent=description;
      chart.hidden=!!rank;
      if(rank){
        chart.replaceChildren();chart.rendered=null;
        ranks.show(rows,total,rank,!!selected);
        return;
      }
      ranks.clear();
      const top=modes.hidden?rows:rows.slice(0,leaders);
      if(!modes.hidden){
        const rest=rows.slice(leaders);
        top.push({...subtotal(rest),name:'其余 '+rest.length+' 项合计',color:'#8c98a2',pick:'more'});
      }
      const html=Usage.chart({items:top,allocated:total,caption:title});
      if(chart.rendered!==html){chart.innerHTML=html;chart.rendered=html;}
    }
    function summary(groups,disk){
      picks=groups.map(g=>()=>{parentRank=rank;rank=null;selected=g.kind+'/'+g.name;update(data);});
      const colors=['#b94f2e','#768857','#476a70','#9a644d','#97965c','#665d6e','#c08b54'];
      let index=0;
      const rows=groups.map((g,i)=>({...g,pick:i,color:g.color||colors[index++%colors.length]}));
      const total=Math.max(disk.used,disk.used-disk.difference);
      render(disk.difference<0?'已归属合计':'分区已用',total,rows,'点击归属查看明细。同一用户的共享挂载只计算一次。');
    }
    function detail(group){
      picks=[];
      const ids=new Set(group.lines.map(l=>l.container).filter(Boolean));
      const rows=group.lines.slice().sort((a,b)=>b.allocated-a.allocated||a.name.localeCompare(b.name)).map(line=>{
        const name=(ids.size>1&&line.container?short(line.container)+' · ':'')+line.name;
        const pick=line.source>=0&&line.container?picks.push(()=>showSource(line.container,line.source))-1:null;
        return {...line,name,pick};
      });
      const tips={
        host:'Host 已识别部分仅含镜像与基础层。分区中尚未归属的文件和系统开销另列。',
        others:'其他用户的文件与挂载明细仅管理员可见。',
        shared:'多个用户共同引用，整盘只计算一次。',
        unknown:'分区已用减去已识别的占用。包括尚未统计的文件、其他宿主机文件、元数据和已删除但仍打开的文件。'
      };
      if(!rows.length)rows.push({name:group.name,allocated:group.allocated,color:group.color});
      render(group.kind==='unknown'?'待归属':'已识别占用',group.allocated,rows,tips[group.kind]||'点击可写层或业务挂载进入目录。日志和已停止的实例仅显示用量。');
    }
    function backToGroups(){
      selected=null;rank=parentRank;parentRank=null;
    }
    function choose(key){
      if(key.part!=null){
        part=data.disks[Number(key.part)].mount;
        selected=rank=parentRank=null;
        update(data);
      }else if(key.mode||key.pick==='more'){
        if(key.mode==='rank'&&rank)return;
        rank=key.mode==='chart'?null:{skip:key.pick==='more',query:'',page:0};
        update(data);
        if(key.pick==='more'){
          modes.lastElementChild.focus({preventScroll:true});
          heading.parentElement.scrollIntoView({block:'nearest'});
        }
      }else if(key.pick!=null)picks[Number(key.pick)]?.();
    }
    back.onclick=()=>{backToGroups();update(data);};
    return {update,choose,clear:ranks.clear,reset(){part=selected=rank=parentRank=null;}};
  }

  function create(root,{active,request,admin}){
    let figureHTML,task,timer,session,tuning,target,source=0,path=[],offset=0,rows=[],usage,revision;
    root.classList.add('online-browser');
    root.innerHTML=markup;
    const view=Object.fromEntries([...root.querySelectorAll('[data-slot]')].map(el=>[el.dataset.slot,el]));
    const action=name=>root.querySelector('[data-action="'+name+'"]');
    const current=()=>target.sources[source];
    Usage.interactions(root);
    const summary=overview(root,(id,index)=>{
      const choice=session.targets.find(t=>t.id===id);
      if(choice?.sources[index])select(choice,choice.sources[index].destination);
    });
    const stop=()=>{
      clearTimeout(timer);
      task?.abort();
      task=null;
    };
    function reset(){
      stop();
      tuning?.close();
      tuning=null;
      session=target=usage=null;
      rows=[];path=[];
      figureHTML=null;
      view.browser.hidden=view.overview.hidden=action('home').hidden=true;
      action('connect').textContent='重新连接';
      view.target.replaceChildren();
      summary.clear();
      view.distribution.rendered=null;
      for(const key of ['distribution','breakdown','heading','limits','partitions'])view[key].replaceChildren();
      view.target.removeAttribute("title");
      for(const key of ['volumes','fullName','chart','files','owner','mounts','notice','scope','crumbs','sources','time','progress','page','coverage'])view[key].replaceChildren();
    }
    function fail(error){
      view.notice.textContent=error.message;
      view.notice.classList.add('live-error');
      view.coverage.textContent='';
    }
    async function open(){
      const previous=target?.id,previousSource=target&&current().destination,previousPath=path;
      if(!session)summary.reset();

      reset();
      if(!active())return;
      const controller=task=new AbortController();
      view.notice.classList.remove('live-error');
      view.notice.textContent='正在连接只读目录…';
      try{
        const data=await request({action:'open'},controller.signal);
        if(controller.signal.aborted || !active())return;
        if(!data.usage&&data.filesystems)view.volumes.innerHTML=DiskCapacity.cards(data.filesystems);
        if(admin)document.getElementById('nodeDisks').hidden=!!data.usage;
        session=data;
        if(admin)action('connect').textContent='刷新容器列表';
        if(data.changed)admin?.mountChange(view.mounts,session);
        if(admin&&data.usage?.poll)tuning=admin.pollControl(view.poll,session);
        const choices=data.targets.filter(t=>t.sources.length);
        view.target.replaceChildren(...choices.map(t=>new Option(ownerLabel(t,choices),t.id)));
        if(data.usage)view.target.prepend(new Option('选择用户或实例…',''));
        view.target.disabled=!choices.length;
        const keep=choices.find(t=>t.id===previous);
        if(data.usage&&!keep)return home();
        if(!choices.length){
          view.notice.textContent='没有可浏览的运行中容器。';
          return;
        }
        select(keep||choices[0],keep?previousSource:null,keep?previousPath:[]);
      }catch(error){if(!controller.signal.aborted)fail(error);}
    }
    function home(){
      stop();
      target=null;revision=null;
      view.browser.hidden=action('home').hidden=true;
      view.chart.replaceChildren();
      view.overview.hidden=false;
      view.target.value='';
      view.target.removeAttribute('title');
      view.fullName.textContent='';
      view.notice.textContent='';
      view.owner.replaceChildren();
      summary.update(session.usage);
      watchDisk();
    }
    async function watchDisk(){
      if(!active()||!session?.usage||target)return;
      const controller=task=new AbortController();
      try{
        const data=await request({action:'usage',session:session.session,after:session.usage.revision},controller.signal);
        if(controller.signal.aborted||!active())return;
        session.usage=data;
        tuning?.update(data.poll);
        summary.update(data,true);
        timer=setTimeout(watchDisk,1100);
      }catch(error){
        if(controller.signal.aborted)return;
        if(error.status===409){timer=setTimeout(()=>open(),1200);return;}
        fail(error);
      }
    }
    function select(t,destination,parts=[]){
      if(!t)return home();
      view.overview.hidden=true;
      view.distribution.replaceChildren();
      view.breakdown.replaceChildren();
      summary.clear();
      view.distribution.rendered=null;
      action('home').hidden=!session.usage;
      target=t;
      view.target.value=t.id;
      const label=view.target.selectedOptions[0].text;
      view.target.title=label;
      view.fullName.textContent=label;
      admin?.ownerControl(view.owner,t);
      view.browser.hidden=false;
      const found=t.sources.findIndex(s=>s.destination===destination);
      navigate(found<0?0:found,found<0?[]:parts);
    }
    function navigate(index,parts){
      stop();
      source=index;path=parts;offset=0;revision=null;
      rows=[];usage=null;
      figureHTML=null;
      view.files.classList.remove('entering');
      view.files.replaceChildren();
      view.page.textContent='';
      view.time.textContent='';
      view.chart.innerHTML='<div class="usage-wait">正在读取目录…</div>';
      view.progress.textContent='';
      view.sources.innerHTML=target.sources.map((s,i)=>`<button data-source="${i}" aria-pressed="${i===index}">${s.destination==='/'?'根文件系统':esc(s.destination)}</button>`).join('');
      view.scope.textContent=current().destination==='/'?'包含镜像层，独立挂载请切换查看':'独立挂载';
      view.crumbs.innerHTML=[current().destination,...path].map((s,i)=>`<button data-crumb="${i}" ${i===path.length?'aria-current="location"':''}>${esc(s)}</button>`).join('<span>›</span>');
      view.notice.textContent=target.warning||'';
      view.notice.classList.remove('live-error');
      action('prev').disabled=action('next').disabled=action('expand').hidden=true;
      view.coverage.textContent='';
      read(parts.length>0);
    }
    function list(data,page){
      rows=data.entries;offset=page;
      view.time.textContent='目录更新于 '+Usage.time(data.observed_at);
      view.page.textContent=`第 ${1+offset/100} 页 · 本页 ${rows.length} 项`;
      action('prev').disabled=!page;
      action('next').disabled=!data.more;
    }
    function draw(data){
      if(data.measurement){
        usage=data.measurement;
        const figure=Usage.chart(usage);
        if(figureHTML!==figure){
          view.chart.innerHTML=figure;
          figureHTML=figure;
        }
      }else{
        usage=null;figureHTML=null;
        view.chart.innerHTML=`<div class="usage-wait">${data.measurement_error?'统计未完成':'正在建立目录索引，可先浏览下方文件'}</div>`;
      }
      const html=Usage.files(rows,usage);
      if(view.files.innerHTML!==html){
        view.files.innerHTML=html;
        view.files.classList.add('entering');
      }
      action('expand').hidden=!data.can_expand;
      action('expand').disabled=!!data.measuring;
      view.coverage.textContent=[usage?.pending?usage.pending+' 个分支待统计':'',
        usage?.gaps?usage.gaps+' 处未覆盖，数值可能滞后':'',usage?.errors?'部分路径不可读':''].filter(Boolean).join(' · ');
      view.progress.textContent=data.measurement_error||(data.measuring?'正在建立索引…':
        '后台定期复查，统计可能滞后 · '+Usage.time(usage?.observed_at));
    }
    async function read(expand=false,page=offset,after=null,refresh=false){
      if(!active()||!target)return;
      stop();
      const controller=task=new AbortController();
      const location={action:'list',session:session.session,container:target.id,source,path:path.join('/')};
      try{
        const params=after?{after}:{offset:page,expand};
        action('reload').disabled=refresh;
        if(refresh){
          params.refresh=true;
          view.progress.textContent='正在复查当前目录…';
        }
        const data=await request({...location,...params},controller.signal);
        if(controller.signal.aborted||!active())return;
        if(after){
          if(data.changed)return read();
        }else{
          revision=data.revision;
          list(data,page);
          draw(data);
        }
        if(revision)timer=setTimeout(()=>read(false,offset,revision),100);
      }catch(error){
        if(controller.signal.aborted)return;
        if(error.status===409&&admin&&session.changed&&session.usage)return home();
        if(revision && error.status===409){
          view.progress.textContent='挂载已更新，正在重新连接…';
          timer=setTimeout(()=>open(),1200);
          return;
        }
        reset();
        fail(error);
      }finally{
        if(task===controller)action('reload').disabled=false;
      }
    }
    const actions={home,connect:()=>open(),reload:()=>read(false,offset,null,true),expand:()=>read(true),prev:()=>read(false,offset-100),next:()=>read(false,offset+100)};
    view.target.onchange=()=>select(session.targets.find(t=>t.id===view.target.value));
    root.addEventListener('click',e=>{
      const key=e.target.closest('button,[data-dir],[data-pick]')?.dataset;
      if(!key)return;
      if(key.action)actions[key.action]?.();
      if(key.part!=null||key.pick!=null||key.mode)summary.choose(key);
      if(key.dir!==undefined)navigate(source,[...path,key.dir]);
      if(key.source!==undefined)navigate(Number(key.source),[]);
      if(key.crumb!==undefined)navigate(source,path.slice(0,Number(key.crumb)));
    });
    function resume(){
      if(!active())return;
      if(!target)return open();
      return read();
    }
    return {open,reset,leave:reset,close:reset,pause:stop,resume};
  }
  return {create};
})();
