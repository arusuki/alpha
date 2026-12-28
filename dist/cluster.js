'use strict';
(()=>{
const state={data:null,refreshFailed:false,epoch:0,pending:null,editing:null,removing:null,busy:false,unavailableTarget:null,filter:'all',nodesHTML:'',expandedNodes:new Set(),shareSequence:0,reconnecting:new Set(),reconnectErrors:new Map()};
const admin=()=>platform.user?.role==='admin';
const nodeAvailable=n=>n.online&&(n.kind==='registry'||!!n.inventory);
const allocations=directoryPager('allocation',renderAllocations,$('allocationRows'));
const menu=$('controlMenu');
function collapseMenu(){menu.setAttribute('aria-expanded','false');}
menu.addEventListener('click',()=>menu.setAttribute('aria-expanded',String(menu.getAttribute('aria-expanded')!=='true')));
$('platformNav').addEventListener('click',e=>{if(e.target.closest('[data-page]'))collapseMenu();});
$('platformNav').addEventListener('keydown',e=>{
  if(e.key==='Escape'&&menu.getAttribute('aria-expanded')==='true'){collapseMenu();menu.focus();}
});
function configure(back){
  const central=!platform.nodeID;
  if(central&&back?.account===platform.user.id&&back?.role===platform.user.role&&window.location.hash==='#allocations'){
    allocations.reset(back);
    state.returnToMember=back;
  }
  document.body.classList.toggle('control-room',central);
  document.querySelectorAll('[data-control-only]').forEach(e=>e.hidden=!central);
  document.querySelectorAll('.platform-nav [data-page]').forEach(e=>{
    const nodePage=['dashboard','overview','containers','services','processes','gpus'].includes(e.dataset.page);
    e.hidden=(e.hasAttribute('data-control-only')?!central:nodePage?central:!!platform.nodeID)||(e.hasAttribute('data-admin')&&!admin());
  });
  document.querySelectorAll('[data-page="members"],[data-page="bastion"],[data-page="interconnect"]').forEach(e=>e.hidden=!!platform.nodeID||!admin());
  $('nodeContext').hidden=!platform.nodeID;
  $('newContainerOwner').required=true;
  $('workspaceDate').textContent=new Date().toLocaleDateString('zh-CN',{year:'numeric',month:'long',day:'numeric',weekday:'long'});
  if(platform.nodeID){
    const epoch=state.epoch;
    $('nodeContextName').textContent='正在读取节点…';
    api(`/api/cluster/nodes/${platform.nodeID}`).then(n=>{if(epoch===state.epoch)$('nodeContextName').textContent=n.name;}).catch(e=>{if(epoch===state.epoch)$('nodeContextStatus').textContent=e.message;});
    if(admin())api('/api/members').then(data=>{if(epoch===state.epoch)$('clusterMemberOptions').innerHTML=data.members.map(m=>`<option value="${esc(m.username)}"></option>`).join('');}).catch(e=>{if(epoch===state.epoch)$('nodeContextStatus').textContent='使用者列表读取失败：'+e.message;});
  }
}
function reportCoverage(data){
  $('clusterCountLabel').textContent=data.partial?'已读取容器':'容器总数';
  $('clusterPartial').hidden=!data.partial;
  if(!data.partial)return;
  const workers=data.nodes.filter(n=>n.kind==='worker');
  const missing=workers.filter(n=>!nodeAvailable(n)||n.inventory.docker_error);
  const affected=missing.slice(0,3).map(n=>n.name).join('、')+(missing.length>3?' 等':'');
  const scope=`已完整读取 ${workers.length-missing.length} / ${workers.length} 台计算节点`;
  $('clusterPartial').textContent=`${scope}。${affected} 统计不完整，仅计入本次读到的记录。`;
}
function render(){
  const data=state.data;if(!data)return;
  $('clusterInvite').hidden=!admin()||!data.nodes.some(n=>n.kind==='registry');
  $('clusterOnline').textContent=`${data.online} / ${data.nodes.length}`;
  $('clusterContainers').textContent=data.container_count;
  const owners=data.members.filter(m=>m.count&&m.username).length;
  const unassigned=data.members.find(m=>!m.username)?.count||0;
  const unavailable=data.nodes.filter(n=>!nodeAvailable(n)).length;
  $('clusterOwners').textContent=owners;
  $('clusterUnassigned').textContent=unassigned;
  $('clusterHealth').textContent=!data.nodes.length?'等待第一个节点接入':unavailable?`${unavailable} 个节点暂时不可用`:'所有节点连接正常';
  $('clusterHealth').parentElement.dataset.state=!data.nodes.length?'empty':unavailable?'partial':'online';
  $('clusterChecked').textContent=data.checked_at?new Date(data.checked_at*1000).toLocaleTimeString('zh-CN'):'';
  reportCoverage(data);
  renderNodes();
  $('allocationContainerCount').textContent=data.container_count;
  $('allocationOwnerCount').textContent=owners;
  $('allocationUnassignedCount').textContent=unassigned;
  $('allocationNodeCount').textContent=data.nodes.filter(n=>n.kind==='worker'&&nodeAvailable(n)).length;
  $('allocationStatus').dataset.state=data.partial?'partial':'ready';
  const coverage=data.partial?'统计不完整，部分节点清单缺失':'计算节点统计完整';
  const stamp=data.checked_at?new Date(data.checked_at*1000).toLocaleString('zh-CN',{
    month:'2-digit',day:'2-digit',hour:'2-digit',minute:'2-digit',second:'2-digit',hour12:false
  }):'—';
  $('allocationStatus').textContent=`${coverage} · ${stamp}`;
  $('allocationStatus').title=dateTime(data.checked_at);
  $('allocationAssigned').textContent=data.container_count-unassigned;
  renderAllocations();
}
function nodeLink(n,page,body,label){
  const id=esc(n.id);
  return `<a data-open-node="${id}" href="/nodes/${id}/#${page}" aria-label="${esc(label+' · '+n.name)}">${body}</a>`;
}
function knownDisk(d){
  return Number.isFinite(d.total)&&d.total>0&&Number.isFinite(d.used)&&d.used>=0&&d.used<=d.total;
}
function diskPressure(d){
  return knownDisk(d)?DiskCapacity.pressure(d):'normal';
}
function availableDisk(d){
  return Number.isFinite(d.available)&&d.available>=0&&d.available<=d.total?`可用 ${fmt(d.available)}`:'';
}
function diskUsage(d){
  if(!knownDisk(d))return '容量未知';
  return [`已用 ${fmt(d.used)} / ${fmt(d.total)}`,availableDisk(d)].filter(Boolean).join(' · ');
}
function nodeDisk(d){
  const mount=esc(d.mount);
  if(!knownDisk(d))return `<span class="node-disk"><code>${mount}</code><small>容量未知</small></span>`;
  const percent=DiskCapacity.roundedPercent(d.used,d.total).toFixed(1),pressure=diskPressure(d);
  const available=availableDisk(d);
  const usage=diskUsage(d);
  return `<span class="node-disk" title="${mount} · ${usage}" data-pressure="${pressure}">
    <code>${mount}</code>
    <span class="node-disk-track" role="meter" aria-label="${mount} 磁盘占用"
      aria-valuemin="0" aria-valuemax="100" aria-valuenow="${percent}" aria-valuetext="${usage}">
      <i style="width:${DiskCapacity.percent(d.used,d.total)}%"></i>
    </span>
    <b>${pressure==='high'?'! ':''}${DiskCapacity.percentLabel(d.used,d.total,true)}</b>
    ${pressure!=='normal'&&available?`<small class="node-free">${available}</small>`:''}
  </span>`;
}
function renderNodeDisks(n,disks){
  if(!disks.length)return '<span class="node-missing">分区未知</span>';
  const primary=disks.filter(d=>!/^\/boot(?:\/|$)/.test(d.mount)||diskPressure(d)!=='normal');
  const shown=primary.length?primary:[...disks];
  const priority={normal:0,elevated:1,high:2};
  shown.sort((a,b)=>priority[diskPressure(b)]-priority[diskPressure(a)]);
  const rows=shown.slice(0,3).map(nodeDisk).join('');
  const more=shown.length>3?`<small>另有 ${disks.length-3} 个分区</small>`:'';
  return `<section class="node-disks" aria-label="当前磁盘占用">
    <span class="node-mobile-label">磁盘已用</span>${nodeLink(n,'overview',rows+more,'在线容量')}
  </section>`;
}
function nodeGpuCard(node,d,unknown){
  const state=unknown?'unknown':d.state;
  const status={idle:'无进程使用',busy:'有进程使用',unknown:'状态未知'}[state];
  const owners=state==='busy'?` · ${d.process_count} 个进程 · ${d.owners.map(GPUUI.ownerLabel).join('、')}`:'';
  const title=esc(`GPU ${d.index} · ${d.name} · ${status}${owners}`);
  const valid=n=>Number.isFinite(n)&&n>=0;
  const used=d.memory_used_mib,total=d.memory_total_mib;
  const known=state!=='unknown'&&valid(used)&&valid(total)&&used<=total&&total>0;
  const memory=known?`${fmt(used*1048576)} / ${fmt(total*1048576)}`:'未知';
  const ratio=known?(total-used)/total:0;
  const left=known?((total-used)/1024).toFixed(1):'—';
  const id=esc(node.id),key=esc(node.id+':'+d.uuid);
  const href=`data-open-node="${id}" href="/nodes/${id}/?gpu=${esc(d.index)}#gpus"`;
  return `<span class="node-gpu-cell">
    <a class="node-gpu-icon gpu-occupancy" data-node-gpu="${key}" data-state="${esc(state)}"
      ${href} aria-label="${title}" aria-describedby="gpu-memory-${key}"><span class="port-id">${esc(d.index)}</span>
      <span class="port-meter" aria-hidden="true" data-unknown="${!known}"><i style="--free:${ratio*100}%"></i></span>
      <span class="port-value">${left}</span><i class="port-led" aria-hidden="true"></i>
    </a>
    <span class="node-gpu-info">
      <strong>GPU ${esc(d.index)} · ${esc(d.name)}</strong>
      <span>${esc(status+owners)}</span>
      <span id="gpu-memory-${key}">显存 ${memory}${known?' · 剩余 '+left+' GiB':''}</span>
      <a ${href} data-node-gpu-more="${key}">查看 GPU ${esc(d.index)} ↗</a>
    </span>
  </span>`;
}
function renderNodeGPUs(n){
  const {devices,unavailable:unknown,note}=GPUUI.view(n.inventory.gpu,state.refreshFailed?'刷新失败，状态待确认':!n.online?'节点离线':'');
  const busy=devices.filter(d=>d.state==='busy').length;
  const summary=unknown||devices.some(d=>d.state==='unknown')?'状态未知':devices.length?`${busy} / ${devices.length} 使用中`:'未检测到 GPU';
  const icons=devices.map(d=>nodeGpuCard(n,d,unknown)).join('');
  const names=new Set(devices.map(d=>d.name.replace(/^NVIDIA /,'')));
  const model=names.size===1?[...names][0]:names.size?'多种型号':'';
  return `<section class="node-gpus" aria-label="GPU 使用情况">
    <span class="device-model">${esc(model)}</span><span class="node-gpu-total">${summary}</span>
    <span class="node-gpu-icons">${icons}</span>${note?`<small>${esc(note)}</small>`:''}
  </section>`;
}
function nodeServices(n){
  const unavailable=state.refreshFailed?'刷新失败，状态待确认':!n.online?'节点离线，状态未知':!n.inventory?'节点详情不可用':'';
  const services=n.inventory?.services||[];
  const names={tetragon:'Tetragon','dram-bw':'DRAM 带宽','rootless-docker':'Rootless Docker'};
  const labels={...containerStates,missing:'未部署'};
  let running=0,unknown=0;
  const details=Object.entries(names).map(([key,name])=>{
    const service=services.find(s=>s.name===key);
    const status=unavailable?'unknown':service?.state||'unknown';
    if(status==='running')running++;
    if(status==='unknown')unknown++;
    const detail=unavailable||service?.detail||'';
    return `<div class="node-service" data-service="${key}" data-state="${esc(status)}">
      <strong>${name}</strong><span>${esc(labels[status]||status)}</span>
      ${detail?`<p>${esc(detail)}</p>`:''}
      ${service?.checked_at?`<small>检查于 ${esc(dateTime(service.checked_at))}</small>`:''}
    </div>`;
  }).join('');
  const total=Object.keys(names).length;
  const health=unknown===total?'unknown':running===total?'ready':'partial';
  const count=unknown===total?'状态未知':unknown?`${running} 运行 · ${unknown} 未知`:`${running} / ${total} 运行`;
  const label=`<span class="node-service-status" data-health="${health}">${count}</span>`;
  return {
    summary:`<div class="node-service-health"><span class="node-mobile-label">服务</span>${admin()?nodeLink(n,'services',label,'管理服务'):label}</div>`,
    details:`<section class="node-services" aria-label="节点服务状态"><h4>节点服务</h4>${details}</section>`
  };
}
function nodeTools(n){
  const open=state.expandedNodes.has(n.id),id=esc(n.id);
  return `<div class="node-tools">${reconnectButton(n)}
    <button class="node-toggle" data-toggle-node="${id}" aria-expanded="${open}" aria-controls="node-extra-${id}" aria-label="${esc(n.name)} 详情">
      <span aria-hidden="true">›</span>
    </button>
  </div>`;
}
function nodeDetails(n,info,services=''){
  const id=esc(n.id),name=esc(n.name);
  return `<div class="fold-clip" id="node-extra-${id}" ${state.expandedNodes.has(n.id)?'':'hidden'}>
    <div class="node-extra">
    <dl class="node-details"><div><dt>服务地址</dt><dd>${esc(n.url)}</dd></div>${info}</dl>
    ${services}
    ${admin()?`<div class="node-actions">
      ${n.kind==='worker'?`${nodeLink(n,'overview','在线容量 ↗','在线容量')}${nodeLink(n,'services','管理服务 ↗','管理服务')}<button data-page="update-settings" data-node-update="${id}">更新设置</button>`:''}
      <button data-edit-node="${id}" aria-label="编辑节点 ${name}">编辑</button>
      <button class="danger" data-remove-node="${id}" aria-label="移除节点 ${name}">移除</button>
    </div>`:''}
    </div>
  </div>`;
}
function workerNode(n){
  const v=n.inventory,disks=DiskCapacity.filesystems(v?.filesystems||[]);
  const services=nodeServices(n),owners=v?new Set(v.containers.map(c=>c.owner).filter(Boolean)).size:0;
  const observed=v?.observed_at?new Date(v.observed_at).toLocaleString('zh-CN'):'尚未获取节点状态';
  const status=state.refreshFailed?'状态未知':!n.online?'离线':!v?'详情不可用':'在线';
  const failure=state.reconnectErrors.get(n.id)||n.error||v?.docker_error;
  const details=`<div><dt>内网 IP</dt><dd>${esc(n.internal_ip||'—')}</dd></div>
    <div><dt>主机</dt><dd>${esc(v?.host||'尚未获取')}</dd></div>
    <div><dt>未关联成员的容器</dt><dd>${v?v.containers.filter(c=>!c.owner).length:'—'}</dd></div>
    <div><dt>最近读取</dt><dd>${esc(observed)}</dd></div>
    ${disks.map(d=>`<div><dt>${esc(d.mount)}</dt><dd>${diskUsage(d)}</dd></div>`).join('')}`;
  return `<article data-flow="${esc(n.id)}" class="node-card ${nodeAvailable(n)&&!state.refreshFailed?'':'node-offline'}">
    <div class="node-summary worker-grid">
      <div class="node-identity">
        <a class="node-open" data-open-node="${esc(n.id)}" href="/nodes/${esc(n.id)}/" aria-label="进入节点 ${esc(n.name)}">
          <h3>${esc(n.name)}</h3><span aria-hidden="true">↗</span>
        </a>
        <span class="node-status">${status}</span>
      </div>
      <div class="node-metrics"><span><strong>${v?v.containers.length:'—'}</strong> 个容器</span>
        <span><strong>${v?owners:'—'}</strong> 人</span></div>
      ${v?renderNodeGPUs(n)+renderNodeDisks(n,disks):'<span class="node-missing" data-empty>暂时无法读取资源</span>'}
      ${services.summary}${nodeTools(n)}
    </div>
    ${failure?`<p class="node-unavailable">${esc(failure)}</p>`:''}
    ${nodeDetails(n,details,services.details)}
  </article>`;
}
function registryNode(n){
  const connection=n.connection;
  const error=state.reconnectErrors.get(n.id)||n.error;
  const status=n.online?'已连接':({connecting:'连接中',reconnecting:'重连中',disconnected:'未连接'}[connection?.state]||'未连接');
  const details=`<div><dt>连接令牌</dt><dd>•••••• · 已保存</dd></div>
    <div><dt>最近连接</dt><dd>${connection?.connected_at?esc(dateTime(connection.connected_at)):'等待连接'}</dd></div>`;
  return `<article data-flow="${esc(n.id)}" class="node-card registry-node ${nodeAvailable(n)&&!state.refreshFailed?'':'node-offline'}">
    <div class="node-summary registry-grid">
      <div class="node-identity"><h3>${esc(n.name)}</h3><span class="node-status">${state.refreshFailed?'状态未知':status}</span></div>
      <div class="registry-address"><span>注册入口 · REGISTRY</span><small>${esc(n.url)}</small></div>
      <span class="registry-seen">${connection?.last_seen?'最近通信 · '+esc(dateTime(connection.last_seen)):'正在等待连接确认'}</span>
      ${admin()?`<button class="registry-invite" data-share-registry="${esc(n.id)}" aria-label="为${esc(n.name)}创建邀请链接">邀请链接 ↗</button>`:''}
      ${nodeTools(n)}
    </div>
    ${error?`<p class="node-unavailable">${esc(error)}</p>`:''}
    ${nodeDetails(n,details)}
  </article>`;
}
function nodeDirectory(nodes){
  const workers=nodes.filter(n=>n.kind!=='registry');
  const registries=nodes.filter(n=>n.kind==='registry');
  return (workers.length?`<section class="node-directory hardware" data-flow-group="worker" aria-label="计算节点">
      <svg class="flow-canvas" fill="none" aria-hidden="true"></svg>
      <div class="flow-targets"></div>${workers.map(workerNode).join('')}</section>`:'')+
    (registries.length?`<section class="node-directory" data-flow-group="registry" aria-label="注册入口">${registries.map(registryNode).join('')}</section>`:'');
}
function connectCards(root){
  const titles={idle:'空闲',busy:'使用中',unknown:'未知'};
  let observer,selected='',targets=[],entered=false;
  const wires=new WeakMap();
  function trace(){
    const slot=root.querySelector('.node-gpu-icon:focus-visible')||root.querySelector('.node-gpu-cell:hover .node-gpu-icon')||root.querySelector('.node-gpu-cell:focus-within .node-gpu-icon');
    root.querySelector('.flow-canvas .linked')?.classList.remove('linked');
    wires.get(slot)?.classList.add('linked');
  }
  function draw(){
    const canvas=root.querySelector('.flow-canvas');
    if(!canvas?.clientWidth)return;
    const {width,top}=canvas.getBoundingClientRect();
    const mid=el=>{const r=el.getBoundingClientRect();return r.top-top+r.height/2;};
    const grouped=getComputedStyle(canvas).getPropertyValue('--grouped').trim()==='1';
    const paths=targets.flatMap(({button,ports,bundles},index)=>{
      const lanes=grouped?bundles:ports;
      const gap=Math.min(14,(button.offsetHeight-4)/lanes.length);
      const center=mid(button),offset=grouped?(index-(targets.length-1)/2)*14:0;
      return lanes.map(({slot,route,members},i)=>{
        for(const member of members||[slot])wires.set(member,route);
        const y=mid(slot)+offset,end=center+(i-(lanes.length-1)/2)*gap;
        return {route,d:`M0 ${y}C${width*.42} ${y} ${width*.55} ${end} ${width} ${end}`};
      });
    });
    for(const {route,d} of paths)for(const path of route.children)path.setAttribute('d',d);
    trace();
  }
  function signal(){
    const target=targets.find(t=>t.key===selected);
    if(!target)selected='';
    root.dataset.signal=selected;
    $('clusterGPUKey').hidden=!targets.length;
    $('gpuClear').hidden=!target;
    for(const t of targets)t.button.setAttribute('aria-pressed',String(t===target));
    $('gpuSelection').textContent=target?target.summary:'';
  }
  function makeTarget(map,key,ports){
    const hosts=new Map();
    for(const {slot,route} of ports){
      const host=slot.closest('.node-card');
      if(!hosts.has(host)){
        route.classList.add('bundle');
        hosts.set(host,{slot:slot.closest('.node-gpu-icons'),route,members:[],labels:[]});
      }
      const group=hosts.get(host);
      group.members.push(slot);
      group.labels.push('#'+slot.querySelector('.port-id').textContent);
    }
    const bundles=[...hosts.values()];
    for(const group of bundles)group.route.style.setProperty('--count',group.members.length);
    const label=titles[key];
    const summary=label+' · '+[...hosts].map(([host,{labels}])=>host.querySelector('h3').textContent+' '+labels.join(' ')).join(' · ');
    const button=document.createElement('button');
    button.className='flow-total gpu-occupancy';
    button.dataset.state=key;
    button.dataset.highlight=key;
    button.style.setProperty('--cards',ports.length);
    button.setAttribute('aria-label',`高亮${label} GPU，共 ${ports.length} 张，分布在 ${hosts.size} 台节点`);
    button.setAttribute('aria-controls','gpuSelection');
    if(key==='idle')button.setAttribute('aria-describedby','gpuIdleRule');
    button.title=`高亮${label} GPU`;
    button.innerHTML=`<strong>${ports.length}</strong><span>${label}<span> GPU</span></span><small>${hosts.size} 台节点</small>`;
    button.addEventListener('click',()=>{
      selected=selected===key?'':key;
      signal();
      if(selected)Motion.arrive($('gpuSelection'));
    });
    map.querySelector('.flow-targets').append(button);
    return {key,ports,button,summary,bundles};
  }
  function attach(animated){
    observer?.disconnect();
    targets=[];
    const map=root.querySelector('.hardware');
    const cards=[...root.querySelectorAll('.node-gpu-icon')];
    if(!map||!cards.length)return signal();
    const canvas=map.querySelector('.flow-canvas');
    canvas.innerHTML=cards.map(a=>`<g data-state="${esc(a.dataset.state)}" class="gpu-occupancy"><path/><path class="wire"/></g>`).join('');
    const ports=cards.map((slot,i)=>{
      const route=canvas.children[i];
      for(const event of ['mouseenter','mouseleave','focusin','focusout'])slot.parentElement.addEventListener(event,trace);
      return {slot,route};
    });
    for(const key of Object.keys(titles)){
      const group=ports.filter(p=>p.slot.dataset.state===key);
      if(group.length)targets.push(makeTarget(map,key,group));
    }
    signal();
    observer??=new ResizeObserver(draw);
    observer.observe(map);
    for(const node of map.querySelectorAll('.node-card,.worker-grid,.flow-total'))observer.observe(node);
    draw();
    if(!entered||animated)map.classList.add('map-arrival');
    entered=true;
  }
  $('gpuClear').addEventListener('click',()=>{
    targets.find(t=>t.key===selected)?.button.focus({preventScroll:true});
    selected='';
    signal();
  });
  function reset(){observer?.disconnect();selected='';targets=[];entered=false;signal();}
  return {attach,reset,trace};
}
const gpuMap=connectCards($('clusterNodes'));
function replaceNodes(container,html){
  const gpu=container.querySelector('.node-gpu-info:hover [data-node-gpu-more]')?.dataset.nodeGpuMore;
  container.innerHTML=html;
  if(!gpu)return;
  const panel=container.querySelector(`[data-node-gpu-more="${CSS.escape(gpu)}"]`)?.parentElement;
  if(!panel)return;
  // Wait for the replacement to pick up the stationary pointer. Bound the
  // handoff in case the panel moved away from the pointer during the poll.
  panel.setAttribute('data-retain','');
  const deadline=performance.now()+200;
  function release(now){
    if(!panel.isConnected)return;
    if(now<deadline&&!panel.matches(':hover'))return requestAnimationFrame(release);
    panel.removeAttribute('data-retain');
    gpuMap.trace();
  }
  requestAnimationFrame(release);
}
function renderNodes(animated=false){
  const data=state.data;if(!data)return;
  for(const n of data.nodes)if(nodeAvailable(n))state.reconnectErrors.delete(n.id);
  const query=$('clusterSearch').value.trim().toLowerCase();
  const nodes=data.nodes.filter(n=>(state.filter==='all'||nodeAvailable(n)===(state.filter==='online'))&&(!query||[n.name,n.url,n.internal_ip,n.kind,n.inventory?.host].join(' ').toLowerCase().includes(query)));
  const filtered=query||state.filter!=='all';
  $('clusterNodeCount').textContent=filtered?`${nodes.length} / ${data.nodes.length}`:data.nodes.length;
  document.querySelectorAll('[data-node-filter]').forEach(button=>button.setAttribute('aria-pressed',String(button.dataset.nodeFilter===state.filter)));
  const html=nodeDirectory(nodes)||(!data.nodes.length?
    `<div class="cluster-empty"><h3>${admin()?'添加首个节点':'等待节点接入'}</h3><p>${admin()?'准备好节点地址和连接令牌。添加计算节点还需要内网 IP。':'管理员添加节点后即可查看。'}</p>${admin()?'<button class="primary" data-add-node>添加节点 ↗</button>':''}</div>`:
    '<div class="cluster-empty"><h3>没有匹配的节点</h3><p>试试其他名称、主机地址或连接状态。</p><button data-clear-nodes>清除筛选</button></div>');
  const container=$('clusterNodes');
  if(state.nodesHTML===html)return;
  const active=document.activeElement;
  const keys=['data-highlight','data-node-gpu','data-node-gpu-more','data-toggle-node','data-node-update','href','data-share-registry','data-reconnect-node','data-edit-node','data-remove-node','data-clear-nodes','data-add-node'];
  const focus=container.contains(active)&&keys.find(attr=>active.hasAttribute(attr));
  replaceNodes(container,html);
  gpuMap.attach(animated);
  state.nodesHTML=html;
  if(focus){
    const target=[...container.querySelectorAll(`[${focus}]`)].find(el=>el.getAttribute(focus)===active.getAttribute(focus));
    if(focus==='data-node-gpu-more')target?.closest('.node-gpu-cell').querySelector('.node-gpu-icon').focus({preventScroll:true});
    (target||$('clusterSearch')).focus({preventScroll:true});
  }
}
function reconnectButton(n){
  if(!admin()||(nodeAvailable(n)&&!state.reconnecting.has(n.id)))return '';
  const pending=state.reconnecting.has(n.id);
  return `<button data-reconnect-node="${n.id}" aria-label="重连节点 ${esc(n.name)}" ${pending?'disabled aria-busy="true"':''}>${pending?'正在重连…':'重连'}</button>`;
}
async function reconnectNode(id){
  if(!admin()||state.reconnecting.has(id)||!state.data?.nodes.some(n=>n.id===id))return;
  const epoch=state.epoch;state.reconnecting.add(id);state.reconnectErrors.delete(id);renderNodes();
  try{
    await api(`/api/cluster/nodes/${id}/reconnect`,{method:'POST',body:'{}',signal:AbortSignal.timeout(12000)});
    if(epoch!==state.epoch)return;
    if(state.pending)await state.pending;
    if(epoch===state.epoch)await refresh();
  }catch(error){if(epoch===state.epoch)state.reconnectErrors.set(id,error.name==='TimeoutError'?'节点重连超时，请稍后重试。':error.message);}
  finally{if(epoch===state.epoch){state.reconnecting.delete(id);renderNodes();}}
}
function nodeKindControls(){
  const registry=$('nodeKind').value==='registry';
  $('nodeInternalIPLabel').hidden=registry;$('nodeInternalIP').required=!registry;
  $('nodeURL').placeholder=registry?'https://register.example.com':'http://10.0.0.11:8766';
  $('nodeKindHint').textContent=registry?'总控主动连接公网注册入口。公网地址须用 HTTPS。':'填写总控能访问的计算节点根地址。';
}
function clearShareResult(){
  $('registryShareURL').value='';$('registryShareResult').hidden=true;
  $('registryShareRetry').hidden=true;
  $('registryShareCopy').disabled=true;$('registryShareStatus').textContent='';$('registryShareError').textContent='';
}
function shareMode(creating){
  $('registrySharePicker').hidden=creating;
  $('registryShareCopy').hidden=creating;
  $('registryShareClose').hidden=creating;
  $('registryShareForm').hidden=!creating;
  $('registryShareBack').hidden=!creating;
  $('registryShareSubmit').hidden=!creating;
  $('registryShareTitle').textContent=creating?'新建邀请码':'创建邀请链接';
}
function shareBusy(busy){
  $('registryShareSubmit').disabled=busy;
  $('registryShareBack').disabled=busy;
  $('registryShareCreate').disabled=busy;
}
function resetShare(){
  state.shareSequence++;
  clearShareResult();
  shareMode(false);
  shareBusy(false);
  $('registryShareForm').reset();
  $('shareNodeChoices').replaceChildren();
  $('registryShareTarget').replaceChildren();
  $('registryShareCreate').classList.remove('primary');
  $('registryShareHint').textContent='';
  $('registryShareInvitation').replaceChildren();
  $('registryShareInvitation').disabled=true;
}
function shareOptions(options){
  const select=$('registryShareInvitation');
  select.innerHTML=options;
  select.disabled=select.options.length<2;
  $('registryShareCreate').classList.toggle('primary',select.disabled);
  $('registryShareHint').textContent=select.disabled?'暂无可用邀请码，请先新建邀请码。':'选择邀请码后自动生成链接，仅分享给受邀人。';
}
async function shareRegistry(id){
  if(!admin()||!state.data)return;
  const nodes=state.data.nodes.filter(n=>n.kind==='registry');
  const target=id||nodes.find(n=>n.online)?.id||nodes[0]?.id;
  if(!target)return;
  resetShare();
  const sequence=state.shareSequence;
  const select=$('registryShareTarget');
  for(const n of nodes)select.add(new Option(`${n.name} · ${n.url}`,n.id));
  select.value=target;
  select.disabled=nodes.length===1;
  $('registryShareInvitation').add(new Option('正在读取邀请码…',''));
  $('registryShareDialog').showModal();
  try{
    const options=await window.MembersUI.invitationOptions();
    if(sequence===state.shareSequence)shareOptions(options);
  }catch(error){
    if(sequence!==state.shareSequence)return;
    $('registryShareInvitation').replaceChildren(new Option('读取邀请码失败',''));
    $('registryShareError').textContent=error.message;
  }
}
async function createShare(event){
  event.preventDefault();
  if(!admin()||$('registryShareSubmit').disabled||event.target.hidden)return;
  const sequence=++state.shareSequence;
  shareBusy(true);
  $('registryShareError').textContent='';
  $('registryShareStatus').textContent='正在创建邀请码…';
  try{
    const options=await window.MembersUI.invitationOptions(event.target);
    if(sequence!==state.shareSequence)return;
    shareOptions(options);
    shareMode(false);
    if(!$('registryShareInvitation').value){
      shareBusy(false);
      $('registryShareStatus').textContent='';
      $('registryShareError').textContent='新建的邀请码已不可用，请重新选择。';
      return;
    }
    await generateShare();
    if($('registryShareDialog').open&&!$('registryShareCopy').disabled)$('registryShareCopy').focus();
  }catch(error){
    if(sequence!==state.shareSequence)return;
    $('registryShareStatus').textContent='';
    $('registryShareError').textContent=error.message;
    shareBusy(false);
  }
}
async function generateShare(){
  clearShareResult();
  const id=$('registryShareTarget').value,invitationID=$('registryShareInvitation').value;
  if(!id||!invitationID||!admin()){shareBusy(false);return;}
  const sequence=++state.shareSequence;
  shareBusy(true);
  $('registryShareInvitation').disabled=true;$('registryShareStatus').textContent='正在生成注册链接…';
  try{
    const result=await api(`/api/cluster/nodes/${id}/registration-link`,{method:'POST',body:JSON.stringify({invitation_id:invitationID})});
    if(sequence!==state.shareSequence)return;
    $('registryShareURL').value=result.url;$('registryShareResult').hidden=false;$('registryShareCopy').disabled=false;
    $('registryShareStatus').textContent='链接已生成，可复制并发给使用者。';
  }catch(error){
    if(sequence!==state.shareSequence)return;
    $('registryShareStatus').textContent='';
    $('registryShareError').textContent=error.message;
    $('registryShareRetry').hidden=false;
  }
  finally{if(sequence===state.shareSequence){
    $('registryShareInvitation').disabled=false;
    shareBusy(false);
  }}
}
function matchingAllocations(member,query){
  if([member.username||'未关联成员的容器 未归属',member.id].join(' ').toLowerCase().includes(query))return [member];
  const nodes=member.nodes.flatMap(n=>{
    if(n.name.toLowerCase().includes(query))return [n];
    const containers=n.containers.filter(c=>[c.name,c.id].join(' ').toLowerCase().includes(query));
    return containers.length?[{...n,containers}]:[];
  });
  return nodes.length?[{...member,nodes,count:nodes.reduce((sum,n)=>sum+n.containers.length,0)}]:[];
}
function observedTime(stamp){
  if(!stamp)return '';
  const time=new Date(stamp);
  return Number.isFinite(time.getTime())?
    `<time datetime="${esc(stamp)}">采集 ${esc(time.toLocaleString('zh-CN'))}</time>`:'';
}
function allocationNode(node,index,commonName,current){
  const {items,page,pages}=directoryPage(node.containers,index);
  const id=esc(node.id),name=esc(node.name),stamp=items[0]?.observed_at;
  const multiple=node.containers.length>1;
  const shared=multiple&&stamp&&node.containers.every(c=>c.observed_at===stamp);
  const direct=!multiple&&items[0]?.managed;
  const query=direct?`?container=${encodeURIComponent(items[0].id)}`:'';
  const hint=direct?'查看此容器':'查看节点全部已接管容器';
  const link=`<th scope="rowgroup" rowspan="${items.length}">
    <a data-open-node="${id}" href="/nodes/${id}/${query}#containers" title="${hint}">${name} <span aria-hidden="true">↗</span></a>
    <small>${node.containers.length} 个容器</small>${shared?observedTime(stamp):''}</th>`;
  return `<tbody class="allocation-node${multiple?' multiple':''}" data-node="${id}" data-page-index="${page}" ${current?'data-current':''}>
    ${items.map((c,i)=>`<tr>${i===0?link:''}
      <td>${commonName?'':`<strong>${esc(c.name)}</strong>`}${containerIdentifier(c.id)}</td>
      <td>${c.managed?'已接管':'Docker · 未接管'}</td>
      <td>${containerStatus(c.state)}${shared?'':observedTime(c.observed_at)}</td>
    </tr>`).join('')}
    ${pages===1?'':`<tr class="allocation-pagination"><td colspan="4">
      <nav class="directory-pager" aria-label="${name} 容器分页">
        <button data-container-page="${page-1}" ${page===0?'disabled':''}>上一页</button>
        <span role="status">第 ${page+1} / ${pages} 页</span>
        <button data-container-page="${page+1}" ${page===pages-1?'disabled':''}>下一页</button>
      </nav></td></tr>`}
  </tbody>`;
}
function siteSelector(nodes,current){
  if(nodes.length<2||nodes.length<=3&&nodes.every(n=>n.containers.length===1))return '';
  return `<label class="site-choice">节点
    <select aria-label="切换明细节点">${nodes.map(n=>`
      <option value="${esc(n.id)}" ${n.id===current?'selected':''}>${esc(n.name)} · ${n.containers.length} 个容器</option>`).join('')}</select>
  </label>`;
}
function allocationState(records){
  if(!records.length)return state.data.partial?'尚未确认':'无容器';
  const running=records.filter(c=>c.state==='running').length;
  if(records.every(c=>c.state===records[0].state))return containerStatus(records[0].state);
  return `<span class="container-state" data-state="mixed">${running} / ${records.length} 运行中</span>`;
}
const smallMap=window.matchMedia?.('(max-width:540px)');
smallMap?.addEventListener('change',renderAllocations);
function allocationAxes(members){
  const sites=state.data.nodes.filter(n=>n.kind==='worker');
  const matches=$('allocationSearch').value.trim()&&new Set(members.flatMap(m=>m.nodes.map(n=>n.id)));
  const candidates=matches?sites.filter(n=>matches.has(n.id)):sites;
  const size=smallMap?.matches?3:4;
  const list=$('allocationRows'),length=candidates.length;
  const index=Math.min(Number(list.dataset.siteIndex||0),Math.max(length-1,0));
  const start=index-index%size,end=Math.min(length,start+size);
  list.dataset.siteIndex=start;
  const controls=length>size?`<nav class="site-nav" aria-label="切换节点列">
    <button data-sites="-1" aria-label="上一组节点" ${start?'':'disabled'}>‹</button>
    <span role="status">节点 ${start+1===end?end:`${start+1}–${end}`} / ${length}</span>
    <button data-sites="1" aria-label="下一组节点" ${end===length?'disabled':''}>›</button>
  </nav>`:'';
  return {sites:candidates.slice(start,end),controls};
}
function siteNotice(n){
  return !nodeAvailable(n)?'不可用':n.inventory.docker_error?'清单不全':'';
}
function siteHeading(n){
  const notice=siteNotice(n);
  return `<span class="site-title" title="${esc(n.name)}"><b>${esc(n.name)}</b>${notice?`<small>${notice}</small>`:''}</span>`;
}
function allocationSlot(member,site){
  const records=member.nodes.find(n=>n.id===site.id)?.containers;
  if(!records?.length){
    const notice=siteNotice(site);
    const label=`${esc(site.name)} · ${notice}，容器待确认`;
    return `<span class="site-slot">${notice?`<span class="site-unknown" role="img" aria-label="${label}" title="${label}">?</span>`:''}</span>`;
  }
  const mode=records.every(c=>c.state===records[0].state)?records[0].state:'mixed';
  const label=`${esc(site.name)} · ${records.length} 个容器`;
  return `<span class="site-slot" data-site="${esc(site.id)}" title="${label}">
    <span class="sr-only">${label} ${allocationState(records)}</span>
    <span class="site-pin" aria-hidden="true"><i class="status-mark" data-state="${esc(mode)}"></i>${records.length>1?records.length:''}</span>
  </span>`;
}
function allocationMap(members,previous,expand,visible){
  if(members.length===1)return allocationRow(members[0],previous.get(members[0].username),expand,null);
  const {sites,controls}=allocationAxes(visible);
  return `${controls}<div class="allocation-grid site-axis" aria-hidden="true">
      <span>使用者<small class="tap-hint">点按展开</small></span><span title="所有节点合计的容器数">总计</span>${sites.map(siteHeading).join('')}
    </div>
    ${members.map((m,i)=>allocationRow(m,previous.get(m.username),expand&&i===0,sites)).join('')}
    ${sites.length?`<div class="site-key">
      <span><i class="status-mark" data-state="running"></i>运行中</span>
      <span><i class="status-mark" data-state="exited"></i>已停止</span>
      <span><i class="status-mark"></i>其他或混合</span>
      <span>空白无匹配</span>
    </div>`:''}`;
}
function allocationLabel(member,sites,status){
  if(!member.count)return `<span class="owner-empty">${status}</span>`;
  const count=`${member.count} 个容器 · ${member.nodes.length} 个节点`;
  if(!sites)return `<span>${count}</span>${status}`;
  return `<span class="allocation-counts" aria-hidden="true">${member.count}</span><span class="sr-only">${count}</span>
    ${sites.map(site=>allocationSlot(member,site)).join('')}`;
}
function allocationRow(member,previous,expand,axes){
  const name=member.username||'未关联成员';
  const actions=admin()&&member.registered&&member.id;
  const records=member.nodes.flatMap(n=>n.containers);
  const commonName=records.length>1&&records.every(c=>c.name===records[0].name)?records[0].name:'';
  const status=allocationState(records);
  const current=member.nodes.find(n=>n.id===previous?.current)?.id||member.nodes[0]?.id;
  return `<details class="allocation-user" name="allocations" data-owner="${esc(member.username)}"
    ${previous?.preview?'data-preview':''} ${(previous?.open??expand)?'open':''}>
    <summary class="allocation-grid" data-flow="${esc(member.username)}">
      <strong class="record-title" title="${esc(name)}">${esc(name)}</strong>
      ${allocationLabel(member,axes,status)}
    </summary>
    <div class="fold-clip"><div class="allocation-content">
      <div class="inspector-name"><strong>${esc(name)}</strong>${status}</div>
      ${siteSelector(member.nodes,current)}
      ${member.nodes.length?`<table aria-label="${esc(name)}的节点明细">
        ${commonName?`<caption>容器名 <code>${esc(commonName)}</code></caption>`:''}
        <thead><tr><th scope="col">节点</th><th scope="col">${commonName?'容器 ID':'容器名与 ID'}</th><th scope="col">来源</th><th scope="col">状态与采集时间</th></tr></thead>
        ${member.nodes.map(n=>allocationNode(n,previous?.pages.get(n.id)||0,commonName,n.id===current)).join('')}
      </table>`:`<p class="empty">${state.data.partial?'已读取的节点中暂无该使用者的容器记录，其他节点尚未确认。':'暂无该使用者的容器记录。'}</p>`}
      ${actions?`<div class="allocation-account-actions">
        <button data-reset-member="${esc(member.id)}">重置密码</button>
        <button class="danger" data-delete-member="${esc(member.id)}">删除使用者</button>
      </div>`:''}
    </div></div></details>`;
}
function allocationFocus(list){
  const active=document.activeElement;
  if(!list.contains(active))return null;
  const row=active.closest('details');
  if(!row)return `[data-sites="${active.dataset.sites}"]:not(:disabled)`;
  let target=`details[data-owner="${CSS.escape(row.dataset.owner)}"] `;
  const node=active.closest('[data-node]');
  if(node)target+=`[data-node="${CSS.escape(node.dataset.node)}"] `;
  const key=['data-copy-id','data-reset-member','data-delete-member','data-container-page'].find(attr=>active.hasAttribute(attr));
  return target+(key?`[${key}="${CSS.escape(active.getAttribute(key))}"]`:active.localName);
}
function allocationResult(visible,filter,query,all){
  const members=visible.filter(m=>m.username).length;
  const unassigned=visible.find(m=>!m.username);
  const total=all.filter(m=>m.username).length;
  const count=query?`${members} / ${total}`:members;
  const results=[];
  if(filter!=='unassigned'&&(members||!unassigned))results.push(`${count} 名使用者`);
  if(filter==='unassigned'||(unassigned&&query))results.push(`${members?'未关联 ':''}${unassigned?.count||0} 个容器`);
  $('allocationResultCount').hidden=!query&&filter==='all';
  $('allocationResultCount').textContent=results.join(' · ');
}
function allocationDetails(row){
  const pages=new Map([...row.querySelectorAll('[data-page-index]')].map(n=>[n.dataset.node,Number(n.dataset.pageIndex)]));
  return {
    open:row.open&&!row.lastElementChild.inert,preview:row.hasAttribute('data-preview'),pages,
    current:row.querySelector('.site-choice select')?.value,scroll:row.lastElementChild.scrollTop
  };
}
function saveAllocationReturn(href){
  if(platform.page!=='allocations'||!platform.user.id)return;
  const list=$('allocationRows');
  const source=[...list.querySelectorAll('details[open] [data-open-node]')].find(link=>link.href===href);
  if(!source)return;
  const row=source.closest('details');
  const alphaAllocation={
    account:platform.user.id,role:platform.user.role,query:$('allocationSearch').value,
    filter:allocations.filter,page:allocations.page,siteIndex:list.dataset.siteIndex||0,
    owner:row.dataset.owner,details:allocationDetails(row)
  };
  window.history.replaceState({alphaAllocation,previous:window.history.state},'');
}
function renderAllocations(){
  const data=state.data;if(!data)return;
  const query=$('allocationSearch').value.trim().toLowerCase(),filter=allocations.filter;
  const previous=new Map(),container=$('allocationRows');
  const scope=filter+':'+query,focus=allocationFocus(container);
  const back=state.returnToMember;
  state.returnToMember=null;
  if(back&&platform.page==='allocations'&&filter===back.filter&&$('allocationSearch').value===back.query){
    previous.set(back.owner,back.details);
    container.dataset.siteIndex=back.siteIndex;
  }else if(container.dataset.scope===scope){
    for(const row of container.querySelectorAll('details[data-owner]'))previous.set(row.dataset.owner,allocationDetails(row));
  }else container.dataset.siteIndex=0;
  container.dataset.scope=scope;
  const rows=query?data.members.flatMap(m=>matchingAllocations(m,query)):data.members;
  const regular=rows.filter(m=>m.username),unassigned=rows.filter(m=>!m.username);
  const visible=filter==='members'?regular:filter==='unassigned'?unassigned:[...regular,...unassigned];
  allocationResult(visible,filter,query,data.members);
  const empty=query?'没有匹配的使用者或容器':filter==='unassigned'?'当前没有未关联成员的容器':'暂无使用者容器记录';
  const expand=!back&&(!!query||filter==='unassigned');
  const page=allocations.slice(visible);
  container.innerHTML=page.length?allocationMap(page,previous,expand,visible):
    `<p class="empty">${empty}</p>`;
  const chosen=container.querySelector('details[open]');
  const scroll=previous.get(chosen?.dataset.owner)?.scroll;
  if(scroll)chosen.lastElementChild.scrollTop=scroll;
  if(back&&chosen?.dataset.owner===back.owner)chosen.querySelector('summary').scrollIntoView({block:'nearest'});
  if(focus)(container.querySelector(focus)||container.querySelector('[data-sites]:enabled')||$('allocationSearch')).focus({preventScroll:true});
}
async function refresh(){
  if(!platform.user||platform.nodeID)return;
  if(state.pending)return state.pending;
  const epoch=state.epoch;
  const pending=(async()=>{try{
    const data=await api('/api/cluster/overview',{signal:AbortSignal.timeout(12000)});if(epoch!==state.epoch)return;
    state.data=data;state.refreshFailed=false;$('clusterError').textContent='';render();
  }catch(e){if(epoch===state.epoch){
    state.refreshFailed=true;
    renderNodes();
    $('clusterError').textContent=(state.data?'刷新失败，以下保留上次结果：':'无法读取节点：')+e.message;
    $('clusterHealth').textContent='集群状态更新失败';
    $('clusterHealth').parentElement.dataset.state='partial';
    if(!state.data)$('clusterNodes').innerHTML='<div class="cluster-empty"><h3>暂时无法读取节点</h3><p>请使用「刷新状态」重新连接。</p></div>';
    $('allocationStatus').dataset.state='partial';
    $('allocationStatus').title='';
    $('allocationStatus').textContent=(state.data?'刷新失败，以下为上次结果：':'无法读取统计：')+e.message;
  }}
  finally{if(epoch===state.epoch){state.pending=null;$('clusterNodes').setAttribute('aria-busy','false');$('clusterRefresh').disabled=false;$('allocationsRefresh').disabled=false;}}})();
  state.pending=pending;$('clusterNodes').setAttribute('aria-busy','true');$('clusterRefresh').disabled=true;$('allocationsRefresh').disabled=true;return pending;
}
function edit(id=null){
  if(!admin()||state.busy)return;
  const n=state.data?.nodes.find(n=>n.id===id);state.editing=id;
  $('nodeForm').reset();$('nodeName').value=n?.name||'';$('nodeURL').value=n?.url||'';$('nodeInternalIP').value=n?.internal_ip||'';
  $('nodeKind').value=n?.kind||'worker';$('nodeKind').disabled=!!id;nodeKindControls();
  $('nodeToken').required=!id;$('nodeDialogTitle').textContent=id?'编辑节点':'添加节点';
  $('nodeTokenHint').textContent=id?'留空保留原令牌。新地址必须指向同一节点。':'从启动日志提示的文件读取令牌，或使用自行指定的令牌。';
  $('nodeFormError').textContent='';$('nodeDialog').showModal();
}
function busy(value){state.busy=value;for(const id of ['nodeSave','nodeCancel','nodeRemoveConfirm','nodeRemoveCancel'])$(id).disabled=value;}
function unavailable(error,name='当前节点',target=null){
  state.unavailableTarget=target;
  $('nodeUnavailableDescription').textContent=`${name} 暂时不可用，请检查节点连接后重试。`;
  $('nodeUnavailableError').textContent=error||'';
  $('nodeUnavailableHome').hidden=!platform.nodeID;
  if(!$('nodeUnavailableDialog').open)$('nodeUnavailableDialog').showModal();
}
function connected(){
  $('nodeContextStatus').textContent='';
  if($('nodeUnavailableDialog').open)$('nodeUnavailableDialog').close();
  state.unavailableTarget=null;
}
let probe;
function cancelProbe(){
  if(!probe)return;
  probe.abort();
  probe=null;
  $('nodeUnavailableRetry').disabled=false;
}
async function connectNode(node,href){
  cancelProbe();
  const controller=new AbortController();
  probe=controller;
  $('nodeUnavailableRetry').disabled=true;
  try{
    // Offline status is only the last observation; always probe again on demand.
    const signal=AbortSignal.any([controller.signal,AbortSignal.timeout(12000)]);
    await api(`/api/cluster/nodes/${node.id}/api/state`,{signal});
    if(probe!==controller)return;
    saveAllocationReturn(href);
    window.location.href=href;
  }catch(error){
    if(probe===controller)unavailable(error.name==='TimeoutError'?'节点连接超时，请稍后重试。':error.message,node.name,{node,href});
  }finally{
    if(probe===controller){probe=null;$('nodeUnavailableRetry').disabled=false;}
  }
}
async function openNode(event){
  const link=event.target.closest('[data-open-node]');if(!link)return;
  event.preventDefault();
  if(link.hasAttribute('aria-busy'))return;
  if(link.hasAttribute('data-node-gpu')&&event.detail&&matchMedia('(pointer:coarse), (max-width:850px)').matches){
    link.focus({preventScroll:true});
    return;
  }
  const node=state.data?.nodes.find(n=>n.id===link.dataset.openNode);if(!node)return;
  link.setAttribute('aria-busy','true');
  try{await connectNode(node,link.href);}finally{link.removeAttribute('aria-busy');}
}
async function retryNode(){
  if($('nodeUnavailableRetry').disabled)return;
  if(!platform.nodeID){
    const target=state.unavailableTarget;
    if(target)await connectNode(target.node,target.href);
    return;
  }
  const epoch=state.epoch;$('nodeUnavailableRetry').disabled=true;
  try{await syncState();if(epoch===state.epoch)showPage(platform.page,false);}
  catch(error){if(epoch===state.epoch&&platform.user)unavailable(error.message);}
  finally{if(epoch===state.epoch)$('nodeUnavailableRetry').disabled=false;}
}
window.ClusterUI={configure,refresh,unavailable,connected,
 open(){cancelProbe();return refresh();},
 leave:cancelProbe,
 reset(){
  state.epoch++;
  cancelProbe();
  state.unavailableTarget=null;
  $('nodeUnavailableRetry').disabled=false;
  state.data=null;
  state.refreshFailed=false;
  state.pending=null;
  state.editing=null;
  state.removing=null;
  state.filter='all';
  state.nodesHTML='';
  busy(false);
  state.reconnecting.clear();state.reconnectErrors.clear();state.expandedNodes.clear();
  document.body.classList.remove('control-room');
  gpuMap.reset();collapseMenu();allocations.reset();$('clusterInvite').hidden=true;
  $('clusterSearch').value='';$('clusterError').textContent='';$('clusterPartial').hidden=true;$('clusterNodeCount').textContent='';
  for(const id of ['clusterOnline','clusterContainers','clusterOwners','clusterUnassigned','allocationContainerCount','allocationAssigned','allocationOwnerCount','allocationUnassignedCount','allocationNodeCount'])$(id).textContent='—';
  $('allocationResultCount').textContent='';$('allocationStatus').textContent='';$('allocationStatus').title='';delete $('allocationStatus').dataset.state;
  $('clusterHealth').textContent='正在连接集群…';$('clusterHealth').parentElement.dataset.state='empty';$('clusterChecked').textContent='';
  document.querySelectorAll('[data-node-filter]').forEach(button=>button.setAttribute('aria-pressed',String(button.dataset.nodeFilter==='all')));
  resetShare();
  for(const id of ['nodeDialog','nodeRemoveDialog','nodeUnavailableDialog','registryShareDialog'])if($(id).open)$(id).close();
  $('nodeToken').value='';$('clusterMemberOptions').innerHTML='';
  state.returnToMember=null;$('allocationRows').innerHTML='';delete $('allocationRows').dataset.siteIndex;
  $('clusterNodes').innerHTML='<p class="cluster-empty">正在读取节点…</p>';$('nodeContextStatus').textContent='';
}};
$('nodeUnavailableRetry').addEventListener('click',retryNode);
$('nodeUnavailableDialog').addEventListener('cancel',cancelProbe);
$('nodeUnavailableClose').addEventListener('click',()=>{cancelProbe();$('nodeUnavailableDialog').close();});
$('clusterNodes').addEventListener('click',openNode);
$('allocationUnassignedJump').addEventListener('click',()=>{
  $('allocationSearch').value='';
  const filter=$('allocationFilter').querySelector('[value=unassigned]');
  if(filter.checked)$('allocationSearch').dispatchEvent(new Event('input'));
  else filter.click();
  const row=$('allocationRows').querySelector('details');
  if(!row)return;
  row.open=true;
  row.querySelector('summary').focus({preventScroll:true});
});
$('allocationRows').addEventListener('click',event=>{
  const button=event.target.closest('[data-sites]');
  if(!button)return;
  const list=$('allocationRows');
  list.dataset.siteIndex=Number(list.dataset.siteIndex)+Number(button.dataset.sites)*(smallMap?.matches?3:4);
  renderAllocations();
  Motion.arrive(list.querySelector('.site-axis'));
});
$('allocationRows').addEventListener('click',event=>{
  const slot=event.target.closest('[data-site]');
  const select=slot?.closest('details').querySelector('.site-choice select');
  if(!select||select.value===slot.dataset.site)return;
  select.value=slot.dataset.site;
  select.dispatchEvent(new Event('change',{bubbles:true}));
});
$('allocationRows').addEventListener('change',event=>{
  if(!event.target.matches('.site-choice select'))return;
  const content=event.target.closest('.allocation-content');
  for(const node of content.querySelectorAll('[data-node]')){
    const selected=node.dataset.node===event.target.value;
    node.toggleAttribute('data-current',selected);
    if(selected)Motion.arrive(node);
  }
});
$('allocationRows').addEventListener('click',openNode);
$('allocationRows').addEventListener('click',copyContainerText);
$('allocationRows').addEventListener('click',event=>{
  const page=event.target.closest('[data-container-page]');
  if(page){
    const section=page.closest('.allocation-node');
    section.dataset.pageIndex=page.dataset.containerPage;
    const owner=section.closest('details').dataset.owner;
    renderAllocations();
    const group=[...$('allocationRows').children].find(el=>el.dataset.owner===owner);
    group.querySelector(`[data-node="${section.dataset.node}"] a`).focus();
    return;
  }
  const reset=event.target.closest('[data-reset-member]');
  if(reset&&admin()){event.preventDefault();event.stopPropagation();const member=state.data?.members.find(m=>m.id===reset.dataset.resetMember);if(member)window.MembersUI.resetPassword(member.id,member.username);return;}
  const button=event.target.closest('[data-delete-member]');if(!button||!admin())return;
  event.preventDefault();event.stopPropagation();
  const member=state.data?.members.find(m=>m.id===button.dataset.deleteMember);if(!member)return;
  window.MembersUI.confirmDelete(member.id,member.username,async()=>{if(state.pending)await state.pending;await refresh();});
});
$('clusterRefresh').addEventListener('click',refresh);$('allocationsRefresh').addEventListener('click',refresh);
function filterNodes(){
  Motion.reflow($('clusterNodes'),()=>renderNodes(true));
  Motion.select($('page-cluster').querySelector('.cluster-filters'));
}
Motion.select($('page-cluster').querySelector('.cluster-filters'));
$('clusterSearch').addEventListener('input',filterNodes);
document.querySelectorAll('[data-node-filter]').forEach(button=>button.addEventListener('click',()=>{state.filter=button.dataset.nodeFilter;filterNodes();}));
$('clusterAdd').addEventListener('click',()=>edit());
$('nodeKind').addEventListener('change',nodeKindControls);
$('nodeCancel').addEventListener('click',()=>$('nodeDialog').close());
$('nodeDialog').addEventListener('close',()=>{$('nodeToken').value='';});
for(const id of ['nodeDialog','nodeRemoveDialog'])$(id).addEventListener('cancel',e=>{if(state.busy)e.preventDefault();});
$('clusterNodes').addEventListener('click',e=>{
  const toggle=e.target.closest('[data-toggle-node]');
  if(toggle){
    const id=toggle.dataset.toggleNode;
    const open=!state.expandedNodes.has(id);
    if(open)state.expandedNodes.add(id);
    else state.expandedNodes.delete(id);
    toggle.setAttribute('aria-expanded',String(open));
    Motion.fold($(toggle.getAttribute('aria-controls')),open);
    state.nodesHTML='';
    return;
  }
  if(e.target.closest('[data-add-node]')){edit();return;}
  if(e.target.closest('[data-clear-nodes]')){state.filter='all';$('clusterSearch').value='';filterNodes();$('clusterSearch').focus();return;}
  const share=e.target.closest('[data-share-registry]');if(share){shareRegistry(share.dataset.shareRegistry);return;}
  const reconnect=e.target.closest('[data-reconnect-node]');if(reconnect){reconnectNode(reconnect.dataset.reconnectNode);return;}
  const editButton=e.target.closest('[data-edit-node]');if(editButton){edit(editButton.dataset.editNode);return;}
  const remove=e.target.closest('[data-remove-node]');if(!remove||!admin()||state.busy)return;
  state.removing=state.data.nodes.find(n=>n.id===remove.dataset.removeNode);if(!state.removing)return;
  $('nodeRemoveDescription').textContent=state.removing.kind==='registry'?`移除 ${state.removing.name} 并断开注册连接？此入口将无法办理注册；registry 保存的总控绑定与会话仍会保留。`:`从总控移除 ${state.removing.name}？`;$('nodeRemoveError').textContent='';$('nodeRemoveDialog').showModal();
});
$('clusterInvite').addEventListener('click',()=>shareRegistry());
$('registryShareInvitation').addEventListener('change',generateShare);
$('registryShareRetry').addEventListener('click',generateShare);
$('registryShareTarget').addEventListener('change',()=>{if($('registryShareForm').hidden)generateShare();});
$('registryShareClose').addEventListener('click',()=>{resetShare();$('registryShareDialog').close();});
$('registryShareDialog').addEventListener('cancel',resetShare);
$('registryShareDialog').addEventListener('close',()=>{if(!$('registryShareDialog').open)resetShare();});
$('registryShareCreate').addEventListener('click',()=>{
  clearShareResult();
  window.MembersUI.prepareShare(state.data.nodes);
  shareMode(true);
  $('registryShareForm').elements.label.focus();
});
$('registryShareBack').addEventListener('click',()=>{
  shareMode(false);
  $('registryShareCreate').focus();
  generateShare();
});
$('registryShareForm').addEventListener('submit',createShare);
$('registryShareCopy').addEventListener('click',async()=>{
  const url=$('registryShareURL').value,sequence=state.shareSequence;if(!url)return;
  try{await AlphaClipboard.writeText(url);if(sequence===state.shareSequence)$('registryShareStatus').textContent='链接已复制。';}
  catch(_){if(sequence===state.shareSequence){$('registryShareURL').select();$('registryShareStatus').textContent='请手动复制所选链接。';}}
});
$('nodeForm').addEventListener('submit',async e=>{
  e.preventDefault();if(state.busy||!admin())return;
  const epoch=state.epoch,id=state.editing;busy(true);$('nodeFormError').textContent='';
  const body=JSON.stringify({kind:$('nodeKind').value,name:$('nodeName').value,url:$('nodeURL').value,internal_ip:$('nodeKind').value==='worker'?$('nodeInternalIP').value.trim():'',token:$('nodeToken').value});$('nodeToken').value='';
  try{await api('/api/cluster/nodes'+(id?'/'+id:''),{method:id?'PUT':'POST',body});if(epoch!==state.epoch)return;$('nodeDialog').close();if(state.pending)await state.pending;await refresh();}
  catch(error){if(epoch===state.epoch)$('nodeFormError').textContent=error.message;}
  finally{if(epoch===state.epoch)busy(false);}
});
$('nodeRemoveCancel').addEventListener('click',()=>$('nodeRemoveDialog').close());
$('nodeRemoveForm').addEventListener('submit',async e=>{
  e.preventDefault();if(state.busy||!admin()||!state.removing)return;
  const epoch=state.epoch;busy(true);
  try{await api(`/api/cluster/nodes/${state.removing.id}`,{method:'DELETE'});if(epoch!==state.epoch)return;$('nodeRemoveDialog').close();if(state.pending)await state.pending;await refresh();}
  catch(error){if(epoch===state.epoch)$('nodeRemoveError').textContent=error.message;}
  finally{if(epoch===state.epoch)busy(false);}
});
})();
