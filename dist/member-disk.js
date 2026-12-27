'use strict';
// Both entry points share navigation, rendering and the refresh lifecycle.
// The member transport only returns the caller's authorized mount list.
const OnlineDisk = (() => {
  const {esc}=DiskCapacity;
  const markup=admin=>`<div class="online-disks" data-slot="volumes"></div>
    <section class="live-panel">
      <div class="live-top"><button data-action="home" hidden>← 整盘</button>
        ${admin?'<label><span>浏览目录</span><select aria-label="按归属进入" data-slot="target"></select></label>':
          '<strong data-slot="diskTitle">分区概览</strong><button data-action="mine" disabled>我的目录 →</button>'}
        <span data-slot="owner"></span>
        <button data-action="connect">重新连接</button></div>
      <div class="live-target-name" data-slot="fullName"></div>
      <div class="live-mounts" role="status" data-slot="mounts"></div>
      <p class="live-info" role="status" data-slot="notice"></p>
      <section data-slot="overview" hidden>
        <nav class="usage-volumes" data-slot="partitions" aria-label="分区"></nav>
        <div class="usage-accounting">
          <div data-slot="selected" class="usage-selected"></div>
          <div class="usage-measures" data-slot="measures">
            <div><span>已识别</span><strong data-slot="measured"></strong><small data-slot="fraction"></small></div>
            <details class="usage-difference">
              <summary><span data-slot="gapLabel"></span><strong data-slot="gapValue"></strong></summary>
              <dl>
                <dt>分区已用</dt><dd data-slot="usedBytes"></dd>
                <dt>已识别</dt><dd data-slot="measuredBytes"></dd>
                <dt>差额</dt><dd data-slot="gapBytes"></dd>
              </dl>
              <div>差额 = 分区已用 − 已识别。可能来自待统计或未覆盖的文件、系统开销、已删仍打开的文件和采样时差。</div>
            </details>
          </div>
          <div data-slot="poll" hidden></div>
        </div>
        <p class="usage-notice" data-slot="issues"></p>
        <div class="usage-content">
        <header class="usage-heading"><button data-action="all" hidden></button>
          <div class="usage-title">
            <h3 data-slot="heading"></h3><small data-slot="share"></small>
            <small class="usage-scope">内环归属 · 外环来源</small>
          </div>
          <label class="rank-search">
            <svg viewBox="0 0 16 16" aria-hidden="true"><circle cx="6.5" cy="6.5" r="5"/><path d="m10 10 4.5 4.5"/></svg>
            <input type="search" aria-label="搜索用量排行" autocomplete="off">
          </label>
          <div class="usage-modes" role="group" aria-label="用量视图" hidden>
            <button data-mode="chart"><svg viewBox="0 0 16 16" aria-hidden="true"><circle cx="8" cy="8" r="5.5" stroke-width="3" stroke-dasharray="23 2 8 2"/></svg>分布图</button>
            <button data-mode="rank"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M2 3h12M2 8h8M2 13h5" stroke-width="2.4"/></svg><span>占用</span>排行</button>
          </div>
        </header>
        <div class="usage-figure" data-slot="distribution"></div>
        <section class="usage-ranking" hidden>
          <div class="rank-tools"><span role="status"></span></div>
          <div class="rank-columns" aria-hidden="true"><span></span><span>用量占比</span><span>占用量</span><span></span></div>
          <div class="rank-list"></div>
          <nav aria-label="排行翻页"><button data-step="-1">上一页</button><span></span><button data-step="1">下一页</button></nav>
        </section>
        <p class="usage-note" data-slot="breakdown"></p>
        </div>
        <p class="usage-note" data-slot="limits"></p>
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
    if(!t.owner)return (t.accounting?t.accounting+' · 仅统计':'未归属')+' · '+short(t.id);
    return t.owner+(targets.filter(row=>row.owner===t.owner).length>1?' · '+short(t.id):'');
  }
  const chartLimit=8,pageSize=8;
  function subtotal(rows){
    return {
      allocated:rows.reduce((sum,r)=>sum+r.allocated,0),
      pending:rows.some(r=>r.pending),gaps:rows.some(r=>r.gaps)
    };
  }
  function rankRow(row){
    const el=document.createElement(row.pick!=null?'button':'div');
    el.className='usage-rank';
    el.innerHTML='<small></small><span><span></span><small class="rank-match"></small></span><i aria-hidden="true"><b></b></i><strong></strong><small></small>';
    return el;
  }
  function sourceMatches(row,query){
    return row.name.toLowerCase().includes(query)||row.container?.toLowerCase().includes(query);
  }
  function sourceOrder(a,b){
    return b.allocated-a.allocated||a.name.localeCompare(b.name)||
      (a.container||'').localeCompare(b.container||'')||a.source-b.source;
  }
  function matchingLines(row,query){
    if(!query||sourceMatches(row,query))return [];
    return row.lines?.filter(line=>sourceMatches(line,query)).sort(sourceOrder)||[];
  }
  function matchingRows(rows,query){
    if(!query)return rows;
    const results=[];
    for(const row of rows){
      if(sourceMatches(row,query)){
        results.push(row);
        continue;
      }
      const lines=matchingLines(row,query);
      if(!lines.length)continue;
      const {name,container}=lines[0];
      const label=(container?short(container)+' · ':'')+name+(lines.length>1?' 等 '+lines.length+' 项':'');
      results.push({...row,...subtotal(lines),hint:label+' · 整组 '+Usage.amount(row)});
    }
    return results.sort((a,b)=>b.allocated-a.allocated);
  }
  function ranking(root,startSearch){
    const panel=root.querySelector('.usage-ranking'),list=panel.querySelector('.rank-list');
    const search=root.querySelector('.rank-search input');
    const nav=panel.querySelector('nav'),status=panel.querySelector('[role=status]');
    const columns=panel.querySelector('.rank-columns');
    let rows,total,state;
    function draw(){
      const query=state.query.trim().toLowerCase();
      const matched=matchingRows(rows,query);
      const pages=Math.ceil(matched.length/pageSize);
      state.page=Math.min(state.page,Math.max(0,pages-1));
      const start=state.page*pageSize;
      const filtered=matched.some(row=>row.hint);
      const count=filtered?' 个归属 · 命中 ':' 项 · 合计 ';
      const gap=matched.find(row=>row.kind==='unknown');
      const size=gap?DiskCapacity.fmt(subtotal(matched).allocated)+'（含差额 '+Usage.amount(gap)+'）':Usage.amount(subtotal(matched));
      status.textContent=matched.length?matched.length+count+size:'没有匹配项';
      columns.children[2].textContent=filtered?'命中用量':'占用量';
      columns.hidden=!matched.length;
      Usage.sync(list,matched.slice(start,start+pageSize),rankRow,(el,row,i)=>{
        if(row.pick!=null)el.dataset.pick=row.pick;
        Usage.text(el.firstElementChild,String(start+i+1));
        Usage.text(el.querySelector('span>span'),row.name);
        Usage.text(el.querySelector('.rank-match'),row.hint||'');
        el.querySelector('b').style.width=DiskCapacity.percent(row.allocated,total)+'%';
        Usage.text(el.querySelector('strong'),Usage.amount(row));
        Usage.text(el.lastElementChild,DiskCapacity.percentLabel(row.allocated,total));
      });
      if(!matched.length)list.innerHTML='<p>试试其他关键词，或清空搜索框。</p>';
      nav.hidden=pages<=1;
      nav.querySelector('span').textContent=`${state.page+1} / ${pages}`;
      nav.firstElementChild.disabled=!start;
      nav.lastElementChild.disabled=state.page+1>=pages;
    }
    search.oninput=()=>{
      if(!state)return startSearch(search.value);
      state.query=search.value;state.page=0;draw();
    };
    for(const button of nav.querySelectorAll('button'))button.onclick=()=>{
      state.page+=Number(button.dataset.step);
      draw();
      if(list.getBoundingClientRect().top<0)list.scrollIntoView({block:'start'});
    };
    return {
      configure(items,detail,visible){
        search.parentElement.hidden=!visible;
        search.placeholder=!detail?'搜索归属、来源或容器 ID':items.some(item=>item.container)?'搜索来源或容器 ID':'搜索来源名称';
      },
      show(items,size,view,detail){
        state=view;total=size;
        rows=items;
        panel.hidden=false;
        if(search.value!==state.query)search.value=state.query;
        columns.firstElementChild.textContent=detail?'排名 · 来源':'排名 · 归属';
        columns.lastElementChild.textContent=detail?'组内占比':'占比';
        draw();
      },
      clear(){
        if(panel.hidden)return;
        panel.hidden=true;
        rows=[];state=null;
        search.value=status.textContent='';
        list.replaceChildren();
      }
    };
  }
  function partition(){
    const el=document.createElement('button');
    el.innerHTML='<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M3 15 6 4h12l3 11M3 15h18v5H3ZM6 17.5h.2M9 17.5h.2"/></svg><strong></strong><small></small><span></span><i><u></u><b></b></i><small></small>';
    return el;
  }
  function chartRows(rows,levels){
    // Keep the clicked slice's members even when a live sample changes their ranks.
    while(levels.length){
      const members=levels.at(-1);
      const visible=rows.filter(row=>members.has(Usage.identity(row)));
      if(visible.length)return visible;
      levels.pop();
    }
    return rows;
  }
  function chartItems(rows){
    if(rows.length<=chartLimit)return {items:rows,rest:[]};
    const rest=rows.slice(chartLimit-1);
    const name='其余 '+rest.length+' 项合计'+(rest.some(r=>r.kind==='unknown')?'（含未识别差额）':'');
    const group={...subtotal(rest),name,color:'#8c98a2',pick:'more'};
    return {items:[...rows.slice(0,chartLimit-1),group],rest};
  }
  function sourceRows(group){
    const ids=new Set(group.lines.map(l=>l.container).filter(Boolean));
    return group.lines.slice().sort(sourceOrder).map(line=>ids.size>1&&line.container?
      {...line,name:short(line.container)+' · '+line.name}:line);
  }
  function splitSources(group){
    if(group.pick==null||!group.lines?.length||group.allocated!==subtotal(group.lines).allocated)return group;
    return {...group,sources:chartItems(sourceRows(group)).items};
  }
  function coverageIssues({pending,gaps,gap_reasons,missing,unavailable}){
    const labels={mount:'挂载不可用',access:'权限不足',path:'路径或类型变化',read:'读取失败',changed:'挂载待更新'};
    const counts=Object.entries(labels).filter(([key])=>gap_reasons?.[key]).map(([key,label])=>label+' '+gap_reasons[key].toLocaleString());
    if(unavailable?.length)counts.push(unavailable.slice(0,3).join('、')+(unavailable.length>3?' 等':''));
    return [
      pending?`${pending.toLocaleString()} 个目录待统计`:'',
      gaps?`${gaps.toLocaleString()} 处无法完整核验`+(counts.length?'（'+counts.join('，')+'）':''):'',
      missing?`已停止容器的 ${missing.toLocaleString()} 个挂载源已不存在，未计入`:''
    ].filter(Boolean).join(' · ');
  }
  const bytes=value=>Number.isSafeInteger(value)?value+' B':'—';
  function clearMeasures(root){
    root.querySelector('.usage-difference').open=false;
    for(const el of root.querySelectorAll('.usage-measures [data-slot]'))el.replaceChildren();
  }
  function overview(root,admin,targets,showSource){
    const canOpen=g=>admin||g.kind==='owner'&&g.lines.some(line=>targets().some(t=>t.id===line.container));
    const chart=root.querySelector('[data-slot=distribution]'),tip=root.querySelector('[data-slot=breakdown]');
    const heading=root.querySelector('[data-slot=heading]'),note=root.querySelector('[data-slot=limits]');
    const nav=root.querySelector('[data-slot=partitions]'),back=root.querySelector('[data-action=all]');
    const modes=root.querySelector('.usage-modes');
    const ranks=ranking(root,query=>{view.rank={query,page:0};update(data);});
    const metric=key=>root.querySelector(`[data-slot="${key}"]`);
    const accounting=root.querySelector('.usage-accounting');
    const share=root.querySelector('[data-slot=share]');
    const {fmt,percentLabel}=DiskCapacity;
    let data,part,view,parent,picks=[],remainder=[];
    function reset(mount=null){
      part=mount;
      clearMeasures(root);
      parent=null;
      view={levels:[]};
      picks=[];
      remainder=[];
    }
    function update(newData){
      data=newData;
      const disk=data.disks.find(d=>d.mount===part)||data.disks[0];
      if(!disk){
        reset();
        ranks.clear();
        nav.replaceChildren();
        chart.replaceChildren();
        chart.hidden=modes.hidden=back.hidden=true;
        metric('issues').textContent='';
        metric('measures').hidden=metric('selected').hidden=true;
        ranks.configure([],false,false);
        share.textContent=note.textContent=tip.textContent='';
        heading.textContent='没有可用分区';
        return;
      }
      if(part!==disk.mount)reset(disk.mount);
      Usage.sync(nav,data.disks,partition,(el,d,i)=>{
        el.dataset.part=i;
        el.setAttribute('aria-pressed',d===disk);
        el.dataset.pressure=DiskCapacity.pressure(d);
        const reserved=DiskCapacity.reserve(d);
        el.title=`${d.mount} · 已用 ${fmt(d.used)} / ${fmt(d.total)} · 可用 ${fmt(d.available)}`+(reserved?' · 保留 '+fmt(reserved):'');
        Usage.text(el.querySelector('strong'),d.mount);
        Usage.text(el.querySelector('small'),d.fs);
        Usage.text(el.querySelector('span'),percentLabel(d.used,d.total)+' 已用');
        el.querySelector('u').style.width=DiskCapacity.percent(d.used,d.total)+'%';
        el.querySelector('b').style.width=DiskCapacity.percent(reserved,d.total)+'%';
        Usage.text(el.lastElementChild,'可用 '+fmt(d.available)+' · 共 '+fmt(d.total)+(reserved?' · 保留 '+fmt(reserved):''));
      },d=>d.mount);
      const groups=disk.groups.map(g=>({...g,color:g.kind==='host'?'#485e5b':g.kind==='shared'?'#b98740':null}));
      if(disk.difference>0)groups.push({
        name:'未识别差额',allocated:disk.difference,kind:'unknown',color:'#949284',lines:[]
      });
      groups.sort((a,b)=>b.allocated-a.allocated||a.name.localeCompare(b.name));
      const group=groups.find(g=>canOpen(g)&&view.group===g.kind+'/'+g.name);
      coverage(disk);
      if(group)detail(group);
      else{
        if(view.group)backToGroups();
        summary(groups,disk);
      }
    }
    function coverage(disk){
      const {used,difference,vanished_directories:gone}=disk;
      const measured=used-difference;
      metric('measures').hidden=metric('selected').hidden=false;
      const reserved=DiskCapacity.reserve(disk);
      Usage.text(metric('selected'),`${disk.mount} · ${disk.fs} · 共 ${fmt(disk.total)} · 可用 ${fmt(disk.available)}`+(reserved?' · 保留 '+fmt(reserved):''));
      Usage.text(metric('measured'),fmt(measured));
      Usage.text(metric('fraction'),used>0&&difference>=0?`占已用 ${percentLabel(measured,used)}`:'');
      Usage.text(metric('gapLabel'),difference<0?'已识别量超出当前已用':'未识别差额');
      Usage.text(metric('gapValue'),fmt(Math.abs(difference)));
      Usage.text(metric('usedBytes'),bytes(used));
      Usage.text(metric('measuredBytes'),Number.isSafeInteger(used)&&Number.isSafeInteger(difference)?bytes(measured):'—');
      Usage.text(metric('gapBytes'),bytes(difference));
      accounting.dataset.gap=difference<0?'over':difference?'positive':'none';
      Usage.text(metric('issues'),coverageIssues(disk));
      const changes=gone?` · 本轮 ${gone.toLocaleString()} 个目录在扫描前已消失，已扣除旧记录`:'';
      Usage.text(note,'按实际分配块去重，后台定期复查'+(data.updated?' · 归属变更于 '+Usage.time(data.updated):'')+changes);
    }
    function configureModes(rows){
      modes.hidden=!rows.length||(!admin&&rows.length<=chartLimit);
      if(modes.hidden)view.rank=null;
      ranks.configure(rows,!!view.group,!!view.rank||!!admin&&!!rows.length);
      for(const button of modes.children)button.setAttribute('aria-pressed',button.dataset.mode===(view.rank?'rank':'chart'));
    }
    function render(name,title,total,rows,description){
      configureModes(rows);
      const visible=view.rank?rows:chartRows(rows,view.levels).slice();
      if(!admin&&!view.rank&&!view.group&&visible.length>chartLimit){
        const mine=visible.findIndex(row=>row.pick!=null);
        if(mine>=chartLimit-1)visible.splice(chartLimit-2,0,...visible.splice(mine,1));
      }
      const nested=!view.rank&&view.levels.length>0;
      back.hidden=!nested&&!view.group;
      const fromLevel=parent?.levels.length&&!parent.rank;
      back.textContent=nested||fromLevel?'← 上一级':'← 全部归属';
      const label=nested?'其余 '+visible.length+' 项':name?'用量明细':'按归属查看';
      heading.textContent=name?name+' · '+label:label;
      tip.textContent=description;
      chart.hidden=!!view.rank;
      if(view.rank){
        share.textContent='';
        chart.replaceChildren();
        ranks.show(rows,total,view.rank,!!view.group);
        return;
      }
      ranks.clear();
      const sum=nested||view.group?subtotal(visible):{allocated:total};
      share.textContent=nested?'占'+(view.group?'该归属':title)+' '+percentLabel(sum.allocated,total):'';
      const {items,rest}=chartItems(visible);
      remainder=rest;
      Usage.drawChart(chart,{...sum,items:items.map(splitSources),caption:nested?'本组合计':title});
    }
    function summary(groups,disk){
      picks=groups.map(g=>canOpen(g)?()=>{
        parent=view;
        view={group:g.kind+'/'+g.name,levels:[]};
        const query=parent.rank?.query.trim().toLowerCase();
        if(matchingLines(g,query).length)view.rank={query:parent.rank.query,page:0};
        update(data);
      }:null);
      const colors=['#bc5532','#6a8159','#936d62','#81968a','#aa804f','#87647f','#b69d5a'];
      let index=0;
      const rows=groups.map((g,i)=>({...g,pick:picks[i]?i:null,color:g.color||colors[index++%colors.length]}));
      const total=Math.max(disk.used,disk.used-disk.difference);
      let tip='点击自己的用户名查看明细。其他用户和容器仅显示占用总量。';
      if(admin)tip=view.rank?'选择归属查看来源。':'点按名称查看明细。';
      render('',disk.difference<0?'已识别合计':'分区已用',total,rows,tip+'同一份数据只计一次。统计归属不授予访问权。');
    }
    function detail(group){
      picks=[];
      const rows=sourceRows(group).map(line=>{
        const pick=line.source>=0&&line.container?picks.push(()=>showSource(line.container,line.source))-1:null;
        return {...line,pick};
      });
      const tips={
        host:'Host 包括 Docker 镜像与基础层，以及节点明确配置的系统来源。仅显示用量。',
        group:'节点配置的统计分组。只能进入已有的容器来源，宿主路径仅显示用量。',
        shared:'同一份数据由多个归属共同引用，整盘只计算一次。',
        unknown:'分区已用减去已识别量。包括待统计或未覆盖的文件、文件系统开销、已删除仍打开的文件及采样时差。'
      };
      if(!rows.length)rows.push({name:group.name,allocated:group.allocated,color:group.color});
      render(group.name,group.kind==='unknown'?'未识别差额':'已识别占用',group.allocated,rows,tips[group.kind]||'点击可写层或业务挂载进入目录。日志、已停止实例和额外统计来源仅显示用量。');
    }
    function backToGroups(){
      view=parent;parent=null;
    }
    function choose(key){
      if(key.part!=null){
        reset(data.disks[Number(key.part)].mount);
        update(data);
      }else if(key.mode){
        if(key.mode==='rank'&&view.rank)return;
        view.rank=key.mode==='rank'?{query:'',page:0}:null;
        update(data);
      }else if(key.pick==='more'){
        view.levels.push(new Set(remainder.map(Usage.identity)));
        update(data);
        back.focus({preventScroll:true});
        back.scrollIntoView({block:'nearest'});
      }else if(key.pick!=null){
        const active=chart.querySelector('[data-branch].linked');
        const source=key.sourceIndex??(active?.dataset.pick===key.pick?active.dataset.sourceIndex:null);
        picks[Number(key.pick)]?.();
        if(source!=null&&view.group){
          const row=chart.querySelector(`[data-item="${source}"]`);
          row?.focus({preventScroll:true});
          row?.scrollIntoView({block:'nearest'});
        }
      }
    }
    back.onclick=()=>{
      if(!view.rank&&view.levels.length)view.levels.pop();
      else backToGroups();
      update(data);
    };
    return {update,choose,clear:ranks.clear,reset};
  }

  function create(root,{active,request,admin}){
    let task,timer,session,tuning,target,source=0,path=[],offset=0,rows=[],usage,revision;
    root.classList.add('online-browser');
    root.innerHTML=markup(admin);
    const view=Object.fromEntries([...root.querySelectorAll('[data-slot]')].map(el=>[el.dataset.slot,el]));
    const controls=Object.fromEntries([...root.querySelectorAll('[data-action]')].map(el=>[el.dataset.action,el]));
    const action=name=>controls[name];
    const current=()=>target.sources[source];
    Usage.interactions(root);
    const summary=overview(root,admin,()=>session.targets,(id,index)=>{
      const choice=session.targets.find(t=>t.id===id);
      if(choice?.sources[index])select(choice,choice.sources[index].destination);
    });
    const stop=()=>{
      clearTimeout(timer);
      task?.abort();
      task=null;
    };
    function reset(placeholder='未连接'){
      stop();
      tuning?.close();
      tuning=null;
      session=target=usage=null;
      rows=[];path=[];
      view.browser.hidden=view.overview.hidden=action('home').hidden=true;
      action('connect').textContent=action('connect').title='重新连接';
      if(admin){
        document.getElementById('nodeDisks').hidden=false;
        action('connect').removeAttribute('aria-label');
        view.target.replaceChildren(new Option(placeholder,''));
        view.target.disabled=true;
        view.target.removeAttribute('title');
      }else{
        view.diskTitle.hidden=action('mine').hidden=false;
        action('mine').disabled=true;
      }
      summary.clear();
      for(const key of ['distribution','breakdown','heading','limits','partitions','selected','issues'])view[key].replaceChildren();
      clearMeasures(root);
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

      if(!active())return reset();
      reset('正在连接…');
      const controller=task=new AbortController();
      view.notice.classList.remove('live-error');
      view.notice.textContent='正在连接只读目录…';
      try{
        const data=await request({action:'open'},controller.signal);
        if(controller.signal.aborted || !active())return;
        if(!data.usage){
          if(admin||data.targets.length||!Array.isArray(data.filesystems))throw Error('节点返回的磁盘信息无效，请检查节点版本。');
          view.volumes.innerHTML=DiskCapacity.cards(data.filesystems);
          view.notice.textContent='没有可浏览的运行中容器。';
          return;
        }
        if(admin)document.getElementById('nodeDisks').hidden=true;
        session=data;
        if(admin){
          const refresh=action('connect');
          refresh.textContent=refresh.title='刷新容器列表';
          refresh.setAttribute('aria-label',refresh.title);
        }
        if(data.changed)admin?.mountChange(view.mounts,session);
        if(admin&&data.usage?.poll)tuning=admin.pollControl(view.poll,session);
        const choices=data.targets.filter(t=>t.sources.length);
        if(admin){
          const prompt=choices.length?'选择使用者':'暂无可浏览目录';
          view.target.replaceChildren(new Option(prompt,''),...choices.map(t=>new Option(ownerLabel(t,choices),t.id)));
          view.target.disabled=!choices.length;
        }else action('mine').disabled=!choices.length;
        const keep=choices.find(t=>t.id===previous);
        if(keep)select(keep,previousSource,previousPath);
        else home();
      }catch(error){
        if(controller.signal.aborted)return;
        reset('连接失败');
        fail(error);
      }
    }
    function home(){
      stop();
      target=null;revision=null;
      view.browser.hidden=action('home').hidden=true;
      view.chart.replaceChildren();
      view.overview.hidden=false;
      if(admin){
        view.target.value='';
        view.target.removeAttribute('title');
      }else view.diskTitle.hidden=action('mine').hidden=false;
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
        summary.update(data);
        timer=setTimeout(watchDisk,1100);
      }catch(error){
        if(controller.signal.aborted)return;
        if(error.status===409){timer=setTimeout(()=>open(),1200);return;}
        if(error.status===401||error.status===403)reset('读取失败');
        fail(error);
      }
    }
    function select(t,destination,parts=[]){
      if(!t)return home();
      view.overview.hidden=true;
      view.distribution.replaceChildren();
      view.breakdown.replaceChildren();
      summary.clear();
      action('home').hidden=false;
      target=t;
      if(admin){
        view.target.value=t.id;
        view.target.title=view.target.selectedOptions[0].text;
        view.fullName.textContent=view.target.title.length>10?view.target.title:'';
      }else view.diskTitle.hidden=action('mine').hidden=true;
      admin?.ownerControl(view.owner,t);
      view.browser.hidden=false;
      const found=t.sources.findIndex(s=>s.destination===destination);
      navigate(found<0?0:found,found<0?[]:parts);
    }
    function navigate(index,parts){
      stop();
      source=index;path=parts;offset=0;revision=null;
      rows=[];usage=null;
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
        Usage.drawChart(view.chart,usage);
      }else{
        usage=null;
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
        reset('读取失败');
        fail(error);
      }finally{
        if(task===controller)action('reload').disabled=false;
      }
    }
    const actions={home,connect:()=>open(),reload:()=>read(false,offset,null,true),expand:()=>read(true),prev:()=>read(false,offset-100),next:()=>read(false,offset+100)};
    if(admin)view.target.onchange=()=>select(session.targets.find(t=>t.id===view.target.value));
    else action('mine').onclick=()=>select(session.targets[0],'/workspace');
    function onClick(e){
      const key=e.target.closest('button,[data-dir],[data-pick]')?.dataset;
      if(!key)return;
      if(key.action)actions[key.action]?.();
      if(key.part!=null||key.pick!=null||key.mode)summary.choose(key);
      if(key.dir!==undefined)navigate(source,[...path,key.dir]);
      if(key.source!==undefined)navigate(Number(key.source),[]);
      if(key.crumb!==undefined)navigate(source,path.slice(0,Number(key.crumb)));
    }
    root.addEventListener('click',onClick);
    if(admin){
      admin.tools.append(root.querySelector('.live-top'));
      admin.tools.addEventListener('click',onClick);
    }
    function resume(){
      if(!active())return;
      if(!target)return open();
      return read();
    }
    return {open,reset,leave:reset,pause:stop,resume};
  }
  return {create};
})();
