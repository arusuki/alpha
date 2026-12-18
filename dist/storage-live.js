'use strict';
window.StorageWorkspace = (() => {
  const dialog = $('liveStorage'), route = '/api/storage/workspace';
  const kinds = {directory:'目录',file:'文件',symlink:'符号链接',other:'特殊文件',unavailable:'无法读取'};
  const interval = 5*60*1000;
  let session, generation=0, timer, pending=false, source=0, parts=[], offset=0, last, usageAt=0;
  let rows=[], measured=new Map(), selectedTarget, target, checkAt=0, listAt=0;
  const current = () => target.sources[source];
  const alias = () => [current().alias,...parts].join('/');
  const post = body => api(route,{method:'POST',body:JSON.stringify(body)});
  const visible = () => dialog.open && !document.hidden && platform.page==='overview';
  const setError = text => { $('liveError').textContent=text; };
  function reset() {
    generation++;
    clearTimeout(timer);
    session=null;
    target=null;
    $('livePlan').textContent='正在核对节点上的业务容器…';
    $('liveBrowser').hidden=true;
    pending=false;
    $('liveSession').removeAttribute('aria-busy');
    $('liveChoose').hidden=false;
    $('liveFiles').replaceChildren();
    $('liveMap').replaceChildren();
    rows=[];last=null;measured.clear();
    $('liveSession').hidden=true;
    $('liveTitle').textContent='运维工作区';
    $('liveTarget').innerHTML='';
    $('liveStart').disabled=true;
    setError('');
  }
  function hide() {
    if(dialog.open)dialog.close();
    reset();
  }
  async function show(preferred=null) {
    if(platform.user?.role!=='admin')return;
    reset();
    selectedTarget=preferred;
    if(!dialog.open)dialog.showModal();
    const token=generation;
    try {
      const data=await api(route);
      if(generation!==token)return;
      if(data.workspace) {
        activate(data.workspace);
        return;
      }
      const count=data.available;
      $('livePlan').textContent=count ? `运行中 ${data.total} 个业务容器，${count} 个可挂载。启动后可直接切换目录。` : '当前节点没有可挂载的业务容器。';
      $('liveStart').disabled=!count;
    } catch(error) {
      if(generation===token){$('livePlan').textContent='';setError(error.message);}
    }
  }
  function showChanges(changed) {
    $('liveChanges').hidden=!changed;
    $('liveChanges').textContent=changed?'业务容器或挂载已变化。更新挂载会重建节点运维容器，断开所有正在使用它的终端。':'';
    $('liveSync').textContent=changed?'更新节点挂载':'检查挂载';
    $('liveSync').classList.toggle('changed',changed);
    session.changed=changed;
    checkAt=Date.now()+60000;
  }
  function activate(data) {
    session=data;
    $('liveChoose').hidden=true;
    $('liveSession').hidden=false;
    $('liveTitle').textContent='节点运维容器';
    $('liveExpiry').textContent='共享只读 · '+data.session.slice(0,12)+' · '+dateTime(data.expires)+' 自动移除';
    $('liveStop').disabled=false;
    $('liveSync').disabled=false;
    $('liveRootCopy').textContent='复制进入 /mnt 的命令';
    showChanges(data.changed);
    const targets=data.targets || [];
    const options=targets.map(t=>{
      const item=new Option(t.name+' · '+t.id.slice(0,12)+(t.sources.length?'':' · 无可用挂载'),t.id);
      item.disabled=!t.sources.length;
      return item;
    });
    $('liveTarget').replaceChildren(...options);
    $('liveTarget').disabled=!options.length;
    const first=targets.find(t=>t.sources.length);
    selectTarget(selectedTarget || {id:first?.id});
  }
  function selectTarget(preferred) {
    generation++;
    clearTimeout(timer);
    pending=false;
    target=session.targets?.find(t=>t.id===preferred.id && t.sources.length);
    $('liveBrowser').hidden=!target;
    $('liveTarget').value=target?.id || '';
    setError('');
    if(!target) {
      if(!session.changed)setError('原业务容器已停止、被替换或没有可用挂载，请重新选择。');
      return;
    }
    const wanted=target.sources.findIndex(s=>s.destination===(preferred.destination || '/workspace'));
    navigate(wanted<0?0:wanted,wanted<0?[]:preferred.parts || []);
  }
  $('liveTarget').addEventListener('change',e=>selectTarget({id:e.target.value}));
  async function checkMounts(token) {
    const data=await api(route);
    if(generation!==token)return false;
    if(data.workspace?.session!==session.session) {
      show({id:target?.id});
      return false;
    }
    showChanges(data.workspace.changed);
    return true;
  }
  function navigate(index,path) {
    if(pending)return;
    source=index;parts=path;offset=0;last=null;usageAt=0;rows=[];measured=new Map();
    $('liveFiles').replaceChildren();
    $('liveMap').hidden=true;
    $('liveSize').textContent='目录占用';
    $('livePage').textContent='';
    $('liveTime').textContent='';
    $('liveDisk').textContent='';
    $('liveNote').textContent='正在读取当前目录…';
    $('liveAlias').textContent=alias();
    $('liveCopy').textContent='复制进入当前目录的命令';
    $('liveSources').innerHTML=target.sources.map((s,i)=>
      `<button data-live-source="${i}" aria-pressed="${i===source}">${s.destination==='/'?'根文件系统 · 合并视图':esc(s.destination)}</button>`).join('');
    $('liveCrumbs').innerHTML=[current().destination,...parts].map((name,i)=>
      `<button data-live-crumb="${i}">${esc(name)}</button>`).join('<span>›</span>');
    refresh(false);
  }
  function schedule(delay,measuring=false) {
    clearTimeout(timer);
    if(visible() && session)timer=setTimeout(()=>{
      const due=!measuring && $('liveAuto').checked && !platform.active && Date.now()-usageAt>=interval;
      refresh(due,offset,measuring && Date.now()<listAt);
    },delay);
  }
  async function refresh(measure, page=offset,usageOnly=false) {
    if(!target || pending || !visible())return;
    clearTimeout(timer);
    pending=true;
    const token=generation;
    const area=$('liveSession');
    area.setAttribute('aria-busy','true');
    setError('');
    try {
      if(Date.now()>=checkAt && !await checkMounts(token))return;
      const location={action:'list',session:session.session,container:target.id,source,path:parts.join('/')};
      const data=await post(usageOnly?{...location,usage_only:true}:{...location,offset:page,refresh_usage:measure});
      if(token!==generation)return;
      if(!usageOnly){offset=page;listAt=Date.now()+20000;}
      render(data);
      const needs=!data.busy && $('liveAuto').checked && !usageAt && !platform.active;
      schedule(data.measuring?3000:needs?1500:20000,data.measuring);
    } catch(error) {
      if(token!==generation)return;
      setError(error.message);
      $('liveNote').textContent='更新暂停。请重试或返回上级目录。';
      if(Date.now()/1000>=session.expires)show({id:target.id});
      else if(!session.changed)await checkMounts(token).catch(()=>{});
    } finally {
      if(token===generation) {
        pending=false;
        area.setAttribute('aria-busy','false');
      }
    }
  }
  function render(data) {
    if(data.entries) $('liveTime').textContent='文件更新于 '+dateTime(data.observed_at);
    if(data.entries) $('liveDisk').textContent=`分区已用 ${fmt(data.used)} / ${fmt(data.total)} · ${percentLabel(data.used,data.total)}　可用 ${fmt(data.available)}`;
    if(data.measurement && data.measurement.observed_at!==last?.observed_at) {
      last=data.measurement;
      usageAt=Date.now();
      drawMap(last);
    }
    if(data.measurement_error)usageAt=Date.now();
    $('liveMeasure').disabled=!!data.measuring || !!platform.active;
    $('liveMeasure').textContent=data.measuring?'正在统计…':'重算占比';
    const status=data.busy?'节点正在统计其他目录，稍后重试':data.measuring?'后台统计中，完成后更新占比':data.measurement_error ||
      (platform.active?'节点正在扫盘，暂停自动统计':last?'占比更新于 '+dateTime(last.observed_at):'目录占比待统计');
    const scope=current().destination==='/'?'合并视图含镜像层，业务挂载请单独查看。':'按本目录实际分配空间计算，未核算项显示为 —。';
    $('liveNote').textContent=status+'。'+(target.warning?target.warning+'。':'')+scope+(last?.errors?' 部分路径无法读取。':'');
    if(data.entries)rows=data.entries.sort((a,b)=>Number(b.kind==='directory')-Number(a.kind==='directory') || a.name.localeCompare(b.name));
    const html=rows.map((r,i)=>fileRow(r,i)).join('') || '<tr><td colspan="4">当前页没有文件</td></tr>';
    if($('liveFiles').innerHTML!==html)$('liveFiles').innerHTML=html;
    if(!data.entries)return;
    $('livePrev').disabled=!offset;
    $('liveNext').disabled=!data.more;
    $('livePage').textContent=`第 ${offset/100+1} 页 · 本页 ${rows.length} 项`;
  }
  function fileRow(row,index) {
    const value=measured.get(row.name);
    const name=row.kind==='directory'?`<button data-live-row="${index}">${esc(row.name)}/</button>`:esc(row.name);
    const label=['directory','file'].includes(row.kind)?'':` <small>${esc(kinds[row.kind])}</small>`;
    const size=row.kind==='file'?fmt(row.size):'—';
    const share=value && !value.errors && value.kind===row.kind ? percentLabel(value.allocated,last.allocated):'—';
    return `<tr><td>${name}${label}</td><td>${size}</td><td>${esc(share)}</td><td>${dateTime(row.mtime)}</td></tr>`;
  }
  function drawMap(summary) {
    measured=new Map(summary.entries.map(row=>[row.name,row]));
    $('liveSize').textContent='目录占用 '+fmt(summary.allocated);
    const items=summary.entries.map((e,index)=>({...e,index,bytes:e.allocated})).sort((a,b)=>b.bytes-a.bytes);
    const rest=summary.allocated-items.reduce((sum,e)=>sum+e.bytes,0);
    if(rest>0)items.push({name:'目录自身及未列项',kind:'other',bytes:rest});
    const map=$('liveMap');
    map.hidden=!summary.allocated;
    const h=100*map.clientHeight/Math.max(map.clientWidth,1);
    const tiles=Usage.treemap(Usage.mapEntries(items,20),100,h || 40);
    map.innerHTML=tiles.map(t=>{
      const dir=t.kind==='directory';
      const tag=dir?'button':'div';
      const share=percentLabel(t.bytes,summary.allocated);
      const title=esc(t.name+' · '+fmt(t.bytes)+' · '+share);
      const style=`left:${t.x}%;top:${t.y/h*100}%;width:${t.w}%;height:${t.h/h*100}%;--tile:${colorFor(t.name)}`;
      return `<${tag} class="live-tile primary" ${dir?'data-live-tile="'+t.index+'"':''} style="${style}" title="${title}" aria-label="${title}">
        <span>${esc(t.name)}${dir?'/':''}</span><strong>${esc(share)}</strong><span>${fmt(t.bytes)}</span></${tag}>`;
    }).join('');
  }
  $('liveChoose').addEventListener('submit',async e=>{
    e.preventDefault();
    const token=generation;
    $('liveStart').disabled=true;
    setError('');
    try {
      const data=await post({action:'open'});
      if(token===generation)activate(data);
    } catch(error) {
      if(token===generation){setError(error.message);$('liveStart').disabled=false;}
    }
  });
  async function manage(action) {
    if(!session)return;
    const verb=action==='close'?'结束':'重建';
    if(!window.confirm(verb+'节点运维容器将断开所有管理员和 Agent 的终端，并清空容器临时文件。继续吗？'))return;
    const token=++generation;
    const preferred=target?{id:target.id,destination:current().destination,parts}:selectedTarget;
    clearTimeout(timer);
    pending=true;
    $('liveStop').disabled=$('liveSync').disabled=$('liveTarget').disabled=true;
    try {
      const data=await post({action,session:session.session});
      if(token!==generation)return;
      if(action==='close')return show();
      selectedTarget=preferred;
      activate(data);
    } catch(error) {
      if(token!==generation)return;
      await show(preferred);
      setError(error.message);
    }
  }
  $('liveStop').addEventListener('click',()=>manage('close'));
  $('liveSync').addEventListener('click',async()=>{
    if(session.changed)return manage('sync');
    const token=generation;
    $('liveSync').disabled=true;
    try {
      if(await checkMounts(token) && !session.changed)$('liveSync').textContent='挂载已是最新';
    } catch(error) { if(token===generation)setError(error.message); }
    finally { if(session)$('liveSync').disabled=false; }
  });
  async function copyCommand(button,directory) {
    const path=directory.replaceAll("'","'\\''");
    const command="docker --host unix:///var/run/docker.sock exec -it -w '"+path+"' "+session.session+" /bin/sh";
    try {await AlphaClipboard.writeText(command);button.textContent='已复制，在节点执行';}
    catch {setError(command);}
  }
  $('liveCopy').addEventListener('click',e=>copyCommand(e.currentTarget,alias()));
  $('liveRootCopy').addEventListener('click',e=>copyCommand(e.currentTarget,'/mnt'));
  $('liveSession').addEventListener('click',event=>{
    const btn=event.target.closest('button');
    if(!btn || pending || !session)return;
    const d=btn.dataset;
    if(d.liveSource!==undefined)navigate(Number(d.liveSource),[]);
    if(d.liveCrumb!==undefined)navigate(source,parts.slice(0,Number(d.liveCrumb)));
    if(d.liveRow!==undefined)navigate(source,[...parts,rows[Number(d.liveRow)].name]);
    if(d.liveTile!==undefined)navigate(source,[...parts,last.entries[Number(d.liveTile)].name]);
  });
  $('liveHide').addEventListener('click',hide);
  dialog.addEventListener('close',()=>{if(!dialog.open)reset();});
  $('liveReload').addEventListener('click',()=>refresh(false));
  $('liveMeasure').addEventListener('click',()=>refresh(true));
  $('livePrev').addEventListener('click',()=>refresh(false,Math.max(0,offset-100)));
  $('liveNext').addEventListener('click',()=>refresh(false,offset+100));
  $('liveAuto').addEventListener('change',()=>schedule(1000));
  document.addEventListener('visibilitychange',()=>{if(visible())refresh(false);else clearTimeout(timer);});
  $('openLiveStorage').addEventListener('click',()=>show());
  $('detail').addEventListener('click',e=>{
    if(!e.target.closest('[data-live-container]'))return;
    const src=explorerSources()[explorer.source];
    const destination=src.type==='logs'?'/':src.destination;
    const path=explorer.trail.at(-1)?.path;
    const parts=path && path.startsWith(src.path+'/') && src.type!=='logs'?path.slice(src.path.length+1).split('/'):[];
    show({id:selected.id,destination,parts});
  });
  return {hide,visible};
})();
