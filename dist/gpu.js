'use strict';
(()=>{
function ownerLabel(name){return name.startsWith('host:')?`宿主机 · ${name.slice(5)}`:name||'未识别';}
function view(snapshot,error=''){
 const unavailable=!snapshot||snapshot.stale||!!snapshot.error||!!error,devices=snapshot?.devices||[];
 const note=error||snapshot?.error||(!snapshot?.at?'GPU 状态待获取':snapshot.stale?'GPU 数据已过期':snapshot.warning);
 return {unavailable,note,devices:unavailable?devices.map(d=>({...d,state:'unknown'})):devices};
}
function create(root,{request,active,toolbar,initialCard,motion}){
root.classList.add('gpu-view');
root.innerHTML=`<div class="gpu-layout">
  <div class="gpu-live">
    <section class="gpu-monitor" aria-label="当前 GPU 用量">
      <header class="gpu-update">
        <p id="gpuStatus" role="status"></p>
        <button id="gpuRefresh" type="button"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M20 10a8 8 0 1 0-.6 6M20 4v6h-6"/></svg>刷新 GPU</button>
      </header>
      <div class="gpu-devices">
        <div class="gpu-columns" aria-hidden="true">
          <span>设备与状态</span><span>显存占用</span><span>利用率</span><span id="gpuTrendWindow" class="gpu-trend">负载趋势</span>
          <span>温度</span><span>占用者</span><span>进程</span>
        </div>
        <div id="gpuCards" class="gpu-cards"></div>
      </div>
      <div id="gpuEmpty" class="gpu-empty" hidden><h2>尚未检测到 GPU</h2><p>节点检测到 NVIDIA GPU 后会自动显示设备和进程。</p></div>
    </section>
    <section id="gpuProcesses" class="gpu-panel" hidden>
      <header>
        <h2 id="gpuProcessTitle"></h2><span id="gpuProcessCount" class="gpu-count"></span>
        <details id="gpuIdentity">
          <summary>设备 ID</summary>
          <div><code id="gpuUUID"></code><button id="gpuCopy" type="button">复制 ID</button><span role="status"></span></div>
        </details>
      </header>
      <div class="gpu-table-wrap">
        <table><thead><tr><th>使用者 / 容器</th><th>进程</th><th>PID</th><th>已用显存</th><th>运行时间</th></tr></thead><tbody id="gpuProcessRows"></tbody></table>
      </div>
    </section>
  </div>
  <div class="gpu-aside">
    <section class="gpu-summary" aria-label="节点概览">
      <div class="gpu-stat" title="存在活动进程的 GPU 数量 / 检测到的物理卡数量">
        <span>使用中 GPU</span>
        <div class="gpu-number"><b id="gpuBusy">—</b><small>/ <span id="gpuCount">—</span> 张</small></div>
      </div>
      <div class="gpu-stat" title="当前节点全部 GPU 的已用显存与总显存之和">
        <span>已用显存</span>
        <div class="gpu-number"><b id="gpuMemory">—</b><small id="gpuCapacity"></small></div>
      </div>
      <div class="gpu-stat" title="所有物理 GPU 当前利用率的算术平均值，含空闲卡">
        <span>平均利用率</span>
        <div class="gpu-number"><b id="gpuMean">—</b></div>
      </div>
      <div class="gpu-stat" title="按采样中的不同归属去重，包括宿主机用户与未归属容器">
        <span>当前占用者</span>
        <div class="gpu-number"><b id="gpuUsers">—</b><small>个</small></div>
      </div>
    </section>
    <section class="gpu-panel gpu-hours">
      <header><h2>全节点占用时长</h2><span class="gpu-meta">最近 72 小时 · GPU 小时</span></header>
      <div id="gpuRanking" class="gpu-ranking"></div>
      <details class="gpu-method">
        <summary>时长如何计算</summary>
        <p id="gpuCoverage" class="gpu-footnote"></p>
        <p class="gpu-footnote">此榜固定统计最近 72 小时，不受单卡选择和历史图视窗影响。同一用户在同卡上的进程按时间去重，多卡累加。多人共享时各自计时。进程运行时间从启动时算起，GPU 占用时长按采样记录计算。</p>
      </details>
    </section>
  </div>
  <section class="gpu-panel gpu-history">
    <header><h2>GPU 利用率历史</h2><span id="gpuResolution" class="gpu-meta"></span></header>
    <div class="gpu-chart-controls">
      <div id="gpuRanges" class="gpu-segments" role="group" aria-label="时间范围">
        <button data-gpu-hours="1">1h</button><button data-gpu-hours="6" aria-pressed="true">6h</button>
        <button data-gpu-hours="24">24h</button><button data-gpu-hours="72">72h</button>
      </div>
      <div class="gpu-zoom"><button id="gpuZoomIn" aria-label="放大时间线">＋</button><button id="gpuZoomOut" aria-label="缩小时间线">−</button><span id="gpuWindow"></span></div>
      <label class="gpu-step">采样口径
        <select id="gpuStep">
          <option value="0">自动</option><option value="15">15 秒</option><option value="60">1 分钟</option>
          <option value="300">5 分钟</option><option value="900">15 分钟</option><option value="3600">1 小时</option>
        </select>
      </label>
      <button id="gpuLive" aria-pressed="true">● 跟随实时</button>
    </div>
    <div class="gpu-pan"><span>72h 前</span><div class="gpu-pan-track"><input id="gpuPan" type="range" min="0" max="66" step="0.25" value="66" aria-label="在最近 72 小时内平移时间窗口"></div><span>现在</span></div>
    <div id="gpuLegend" class="gpu-legend"></div>
    <div id="gpuCharts"></div>
    <p class="gpu-footnote">曲线表示整卡利用率，下方色带表示每位用户的占用时间。灰色背景表示该段没有利用率采样。利用率为零时也可能有进程占用。</p>
  </section>
</div>`;
if(toolbar)toolbar.append(root.querySelector('.gpu-update'));
const $=id=>root.querySelector('#'+id)||toolbar?.querySelector('#'+id);
const esc=value=>String(value??'').replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
const state={data:null,error:'',selected:null,hours:6,step:0,end:null,timer:null,controller:null,epoch:0};
const palette=['#547286','#b65c38','#708355','#916682','#ae7926','#477c78','#7867a0','#99454c'];
const colors=new Map();
function color(owner){
 if(!colors.has(owner)){
  const i=colors.size;
  colors.set(owner,palette[i]||`hsl(${i*137.5%360} 44% 39%)`);
 }
 return colors.get(owner);
}
const value=(n,d=0)=>n==null?'—':Number(n).toLocaleString('zh-CN',{maximumFractionDigits:d});
const timestamp=t=>new Date(t*1000).toLocaleString('zh-CN',{month:'2-digit',day:'2-digit',hour:'2-digit',minute:'2-digit',hour12:false});
function duration(s){if(s==null)return '未知';s=Math.max(0,s);if(s<60)return `${Math.floor(s)} 秒`;if(s<3600)return `${Math.floor(s/60)} 分钟`;return `${Math.floor(s/3600)} 小时 ${Math.floor(s%3600/60)} 分钟`;}
const dot=name=>`<i style="background:${color(name)}"></i>`;
function replace(id,html){const el=$(id);if(el.innerHTML!==html)el.innerHTML=html;}
function controls(){
 root.querySelectorAll('[data-gpu-hours]').forEach(b=>b.setAttribute('aria-pressed',Number(b.dataset.gpuHours)===state.hours));
 motion?.select($('gpuRanges'));
 $('gpuWindow').textContent=[1,6,24,72].includes(state.hours)?'':`${value(state.hours,2)}h`;$('gpuLive').setAttribute('aria-pressed',state.end===null);
 $('gpuZoomIn').disabled=state.hours<=.25;$('gpuZoomOut').disabled=state.hours>=72;
 const max=72-state.hours,now=state.data?.now||Date.now()/1000,offset=state.end===null?0:Math.max(0,(now-state.end)/3600);
 const pan=$('gpuPan');
 pan.max=String(max);pan.value=String(Math.max(0,max-offset));pan.disabled=max<=0;
 showWindow(pan);
}
function showWindow(pan){
 const start=Number(pan.value),end=(state.data?.now||Date.now()/1000)-(72-start-state.hours)*3600;
 const range=timestamp(end-state.hours*3600)+' — '+timestamp(end);
 pan.setAttribute('aria-valuetext',range);
 pan.title=range;
 pan.parentElement.style.setProperty('--start',start/72*100+'%');
 pan.parentElement.style.setProperty('--length',state.hours/72*100+'%');
}
const gpuName=device=>'GPU '+String(device.index).padStart(2,'0');
const gib=mib=>mib>0&&mib<51.2?'<0.1':value(mib/1024,1);
function hasMemory(d){
 const used=d.memory_used_mib,total=d.memory_total_mib;
 return Number.isFinite(used)&&Number.isFinite(total)&&used>=0&&used<=total&&total>0;
}
const hasLoad=d=>Number.isFinite(d.utilization)&&d.utilization>=0&&d.utilization<=100;
function renderSummary(devices,stale,current,note){
 const busy=devices.filter(d=>d.state==='busy').length;
 const memoryKnown=!stale&&devices.length&&devices.every(hasMemory);
 const used=memoryKnown?devices.reduce((sum,d)=>sum+d.memory_used_mib,0):0;
 const capacity=memoryKnown?devices.reduce((sum,d)=>sum+d.memory_total_mib,0):0;
 $('gpuCount').textContent=current?.at?devices.length:'—';
 $('gpuBusy').textContent=stale?'—':busy;
 $('gpuUsers').textContent=stale?'—':new Set(devices.flatMap(d=>d.owners)).size;
 $('gpuMemory').textContent=memoryKnown?gib(used):'—';
 $('gpuMean').textContent=!stale&&devices.length&&devices.every(hasLoad)?
   value(devices.reduce((n,d)=>n+d.utilization,0)/devices.length,1)+'%':'—';
 $('gpuCapacity').textContent=memoryKnown?'/ '+gib(capacity)+' GiB':'';
 $('gpuStatus').dataset.error=String(stale);
 const sampled=current?.at?new Date(current.at*1000).toLocaleTimeString('zh-CN',{hour12:false}):'';
 $('gpuStatus').textContent=stale?[note,sampled&&'上次采集 '+timestamp(current.at)].filter(Boolean).join(' · '):
   [note,'最近采集 '+sampled].filter(Boolean).join(' · ');
 $('gpuEmpty').hidden=devices.length>0||!current?.at||stale;
}
function meter(share){
 if(share==null)return '<i class="gpu-meter" data-unknown aria-hidden="true"></i>';
 return `<i class="gpu-meter" aria-hidden="true"><i style="width:${share}%"></i></i>`;
}
function trend(series,history){
 if(!series||!history)return '—';
 const span=history.to-history.from;
 if(!(span>0))return '—';
 const x=t=>Math.max(0,Math.min(120,(t-history.from)/span*120)).toFixed(2);
 let path='',end;
 for(const point of series.points){
  if(!hasLoad(point))continue;
  const y=(30-point.utilization*.28).toFixed(1);
  if(end==null||Math.abs(point.at-end)>=1)path+=`M${x(point.at)} ${y}`;
  else path+='V'+y;
  end=point.at+history.step;
  path+='H'+x(end);
 }
 return path?`<svg aria-hidden="true" viewBox="0 0 120 32" preserveAspectRatio="none"><path d="${path}"/></svg>`:'暂无数据';
}
function deviceOwners(d,stale){
 if(stale)return '<span class="gpu-none">状态未知</span>';
 if(!d.owners.length)return `<span class="gpu-none">${d.process_count?'归属待识别':'—'}</span>`;
 return d.owners.map(owner=>`<span class="gpu-owner">${dot(owner)}${esc(ownerLabel(owner))}</span>`).join('');
}
function deviceStatus(d,stale){
 if(stale||d.state==='unknown')return '状态未知';
 if(d.compute_mode==='Prohibited')return '计算已禁用';
 if(d.mig)return 'MIG 已启用';
 return d.state==='busy'?'使用中':'空闲';
}
function trendPeriod(history){
 return history?value((history.to-history.from)/3600,2)+'h':'';
}
function previousSample(d){
 const values=[];
 if(hasLoad(d))values.push('利用率 '+value(d.utilization)+'%');
 if(hasMemory(d))values.push(`显存 ${gib(d.memory_used_mib)} / ${gib(d.memory_total_mib)} GiB`);
 if(Number.isFinite(d.temperature))values.push('温度 '+value(d.temperature)+' °C');
 return values.length?'上次采样 · '+values.join(' · '):'';
}
function deviceRow(d,stale,series){
 const status=deviceStatus(d,stale);
 const memory=!stale&&hasMemory(d);
 const used=memory?(d.memory_used_mib>0&&d.memory_used_mib<51.2?value(d.memory_used_mib)+' MiB':gib(d.memory_used_mib)):'—';
 const total=memory?`/ ${gib(d.memory_total_mib)} GiB`:'';
 const fraction=memory?d.memory_used_mib/d.memory_total_mib*100:null;
 const load=!stale&&hasLoad(d)?d.utilization:null;
 const heat=!stale&&Number.isFinite(d.temperature)?value(d.temperature)+' °C':'—';
 const count=stale?'—':d.process_count;
 const loadLabel=load==null?'—':value(load)+'%';
 const memoryLabel=memory?`显存 ${value(d.memory_used_mib)} / ${value(d.memory_total_mib)} MiB`:'显存未知';
 const previous=stale?previousSample(d):'';
 const description=stale?previous:d.owners.map(ownerLabel).join('、')||'无占用者';
 return `<button type="button" class="gpu-card gpu-occupancy" data-gpu-select="${esc(d.uuid)}"
   data-state="${esc(d.state)}" aria-pressed="${state.selected===d.uuid}" aria-controls="gpuProcesses"
   aria-label="${gpuName(d)} · ${esc(d.name)} · ${status} · ${memoryLabel} · 利用率 ${loadLabel} · ${heat} · ${esc(description)} · ${count} 个进程">
   <span class="gpu-id" title="${esc(d.uuid)}"><b>${gpuName(d)}</b>
     <span class="gpu-state">${status}</span><small>${esc(d.name).replace(/^NVIDIA /,'<span class="gpu-vendor">NVIDIA </span>')}</small>
   </span>
   <span class="gpu-vram" title="${memoryLabel}"><small>显存</small><b>${esc(used)}</b><em>${esc(total)}</em>${meter(fraction)}</span>
   <span class="gpu-core"><small>利用率</small><b>${loadLabel}</b>${meter(load)}</span>
   <span class="gpu-trend" title="${esc($('gpuTrendWindow').title)}"><small>${trendPeriod(state.data?.history)}</small>${trend(series,state.data?.history)}</span>
   <span class="gpu-heat">${heat}</span>
   <span class="gpu-names" title="${esc(description)}">${deviceOwners(d,stale)}</span>
   <span class="gpu-tasks">${count}<small> 个进程</small><svg viewBox="0 0 16 16" aria-hidden="true"><path d="m6 4 4 4-4 4"/></svg></span>
   ${previous?`<span class="gpu-previous">${esc(previous)}</span>`:''}
 </button>`;
}
function renderProcesses(device,stale,at){
 $('gpuProcesses').hidden=!device;
 const uuid=device?.uuid||'';
 if($('gpuUUID').textContent!==uuid){
   $('gpuIdentity').open=false;
   $('gpuCopy').nextElementSibling.textContent='';
   $('gpuUUID').textContent=uuid;
 }
 $('gpuProcessTitle').textContent=device?gpuName(device)+(stale?' · 上次采集的进程':' · 运行进程'):'';
 $('gpuProcessCount').textContent=device?.process_count??'';
 if(!device){$('gpuProcessRows').replaceChildren();return;}
 const rows=device.processes.map(p=>`<tr>
    <td><span class="gpu-owner">${dot(p.owner)}${esc(ownerLabel(p.owner))}</span>
      <small title="${esc(p.container_id)}">${esc(p.container||(p.owner.startsWith('host:')?'宿主机':'归属待识别'))}</small></td>
    <td>${esc(p.name)}<small>${esc(p.kind)}</small></td>
    <td class="mono">${esc(p.pid)}</td><td>${p.memory_mib==null?'—':value(p.memory_mib)+' MiB'}</td>
    <td>${duration(p.started_at==null?null:at-p.started_at)}</td>
   </tr>`).join('');
 replace('gpuProcessRows',rows||'<tr><td colspan="5">当前没有观测到 GPU 进程</td></tr>');
}
function render(){
 controls();
 const current=state.data?.current,{devices,unavailable:stale,note}=view(current,state.error);
 renderSummary(devices,stale,current,note);
 const selected=devices.find(d=>d.uuid===state.selected)||devices.find(d=>String(d.index)===initialCard)||
   devices.find(d=>d.state==='busy')||devices[0];
 state.selected=selected?.uuid||null;
 const focused=document.activeElement?.dataset?.gpuSelect;
 const history=state.data?.history;
 const series=new Map(history?.series.map(s=>[s.uuid,s]));
 $('gpuTrendWindow').textContent=history?`负载趋势 · ${trendPeriod(history)}`:'负载趋势';
 $('gpuTrendWindow').title=history?`${timestamp(history.from)} — ${timestamp(history.to)}`:'';
 replace('gpuCards',devices.map(d=>deviceRow(d,stale,series.get(d.uuid))).join(''));
 if(focused)Array.from($('gpuCards').children).find(b=>b.dataset.gpuSelect===focused)?.focus({preventScroll:true});
 renderProcesses(selected,stale,current?.at);
 renderHistory();
}
function renderHistory(){
 const h=state.data?.history;
 if(!h){
  for(const id of ['gpuResolution','gpuLegend','gpuCharts','gpuRanking','gpuCoverage'])$(id).replaceChildren();
  return;
 }
 $('gpuResolution').textContent=`${timestamp(h.from)} — ${timestamp(h.to)} · ${duration(h.step)} / 点`;
 const legend=new Set(h.series.flatMap(s=>s.points.flatMap(p=>Object.keys(p.owners))));
 replace('gpuLegend',[...legend].sort().map(name=>`<span>${dot(name)}${esc(ownerLabel(name))}</span>`).join('')+
   '<span><i style="background:#505760"></i>共享或归属不唯一</span>');
 const current=state.data.current.devices,byID=new Map(h.series.map(s=>[s.uuid,s]));
 const list=[...current.map(d=>byID.get(d.uuid)||{uuid:d.uuid,name:d.name,points:[]}),...h.series.filter(s=>!current.some(d=>d.uuid===s.uuid))];
 const charts=$('gpuCharts'),columns=list.length>1&&charts.clientWidth>=770?2:1;
 charts.style.setProperty('--columns',columns);
 const width=Math.max(240,(charts.clientWidth-(columns-1)*parseFloat(getComputedStyle(charts).columnGap))/columns);
 replace('gpuCharts',list.map(s=>chart(s,h,current,width)).join('')||'<p class="gpu-no-data">还没有 GPU 历史记录。</p>');
 const max=h.users[0]?.seconds||1;
 replace('gpuRanking',h.users.map(u=>`<div class="gpu-rank-row">
   <span class="gpu-owner">${dot(u.owner)}${esc(ownerLabel(u.owner))}</span>
   <div class="gpu-rank-track" role="img" aria-label="${esc(ownerLabel(u.owner))}，${value(u.seconds/3600,2)} GPU 小时">
    <i style="width:${u.seconds/max*100}%;background:${color(u.owner)}"></i>
   </div>
   <strong>${value(u.seconds/3600,2)}</strong></div>`).join('')||'<p class="gpu-no-data">最近 72 小时尚无已记录的用户占用。</p>');
 $('gpuCoverage').textContent=h.since?`统计窗口 ${timestamp(state.data.now-72*3600)} — ${timestamp(state.data.now)} · 最早有效采样 ${timestamp(h.since)}`:'服务开始采集后逐步积累，采集空档不计时。';
}
function missingSamples(points,h,x){
 let start=h.from,svg='';
 function shade(end){
  if(end-start<.01)return;
  svg+=`<rect class="gpu-gap" x="${x(start)}" y="13" width="${x(end)-x(start)}" height="93"><title>${timestamp(start)} — ${timestamp(end)} · 缺少利用率采样</title></rect>`;
 }
 for(const point of points){
  if(!hasLoad(point))continue;
  shade(point.at);
  start=Math.min(h.to,point.at+h.step);
 }
 shade(h.to);
 return svg;
}
function chart(s,h,current,width){
 const device=current.find(d=>d.uuid===s.uuid);
 const left=34,plot=width-left-10,span=h.to-h.from||1,x=t=>left+(t-h.from)/span*plot,y=v=>106-v*.93;
 let svg=missingSamples(s.points,h,x)+[0,50,100].map(v=>`<path class="gpu-grid" d="M${left} ${y(v)}H${width-10}"/><text x="0" y="${y(v)+4}">${v}%</text>`).join('');
 const days=span>=86400,ticks=days&&width<480?2:4;
 for(let i=0;i<=ticks;i++){
  const t=h.from+span*i/ticks;
  const label=days?timestamp(t):new Date(t*1000).toLocaleTimeString('zh-CN',{hour:'2-digit',minute:'2-digit',hour12:false});
  svg+=`<text x="${x(t)}" y="127" text-anchor="${i===0?'start':i===ticks?'end':'middle'}">${esc(label)}</text>`;
 }
 s.points.forEach((p,i)=>{
  if(p.utilization==null)return;
  const names=Object.keys(p.owners),stroke=names.length===1?color(names[0]):'#505760',end=Math.min(h.to,p.at+h.step),next=s.points[i+1];
  const title=`${timestamp(p.at)} · ${value(p.utilization,1)}% · ${names.map(ownerLabel).join('、')||'未观测到用户进程'} · 有效采集 ${duration(p.observed_seconds)}`;
  const contiguous=next&&Math.abs(next.at-end)<1&&next.utilization!=null;
  svg+=`<path d="M${x(p.at)} 106V${y(p.utilization)}H${x(end)}V106Z" fill="${stroke}" opacity=".13"/>
    <path class="gpu-line" d="M${x(p.at)} ${y(p.utilization)}H${x(end)}${contiguous?`V${y(next.utilization)}`:''}" stroke="${stroke}"><title>${esc(title)}</title></path>`;
 });
 if(!s.points.some(p=>p.utilization!=null))svg+=`<text x="${width/2}" y="60" text-anchor="middle">${s.points.length?'设备未提供利用率':'此时间段暂无采集数据'}</text>`;
 const names=[...new Set(s.points.flatMap(p=>Object.keys(p.owners)))].sort();
 const lanes=names.map(name=>`<div class="gpu-lane">
   <span title="${esc(ownerLabel(name))}">${esc(ownerLabel(name))}</span>
   <svg viewBox="0 0 ${width} 7" preserveAspectRatio="none" role="img" aria-label="${esc(ownerLabel(name))}的占用时间带">
    ${s.points.filter(p=>p.owners[name]>0).map(p=>`<rect x="${x(p.at)}" y="0" width="${Math.min(h.step,h.to-p.at)/span*plot}" height="7" fill="${color(name)}" opacity="${.6+.4*Math.min(1,p.owners[name]/h.step)}">
      <title>${esc(timestamp(p.at))} · ${esc(ownerLabel(name))} · 占用 ${duration(p.owners[name])}</title></rect>`).join('')}
   </svg></div>`).join('');
 return `<article class="gpu-chart">
    <h3>${device?gpuName(device):'历史设备'} · ${esc(s.name)}</h3>
    <svg class="gpu-plot" viewBox="0 0 ${width} 134" role="img" aria-label="${esc(s.name)}利用率，${esc(timestamp(h.from))}至${esc(timestamp(h.to))}" tabindex="0">${svg}</svg>
    <div class="gpu-lanes">${lanes}</div></article>`;
}
function stop(){clearTimeout(state.timer);clearTimeout(resizeTimer);state.epoch++;state.controller?.abort();state.controller=null;$('gpuRefresh').disabled=false;}
async function load(){
 if(!active()||state.controller)return;
 clearTimeout(state.timer);const epoch=state.epoch,controller=new AbortController();state.controller=controller;$('gpuRefresh').disabled=true;
 const timeout=setTimeout(()=>controller.abort(),20000);
 const query=new URLSearchParams({hours:state.hours,step:state.step||Math.max(15,Math.ceil(state.hours*3600/360/15)*15)});
 if(state.end!==null){state.end=Math.max(state.end,Date.now()/1000-72*3600+state.hours*3600);query.set('end',state.end);}
 try{
  const data=await request('/api/gpu/overview?'+query,{signal:controller.signal});
  if(epoch!==state.epoch)return;
  if(typeof data.current?.stale!=='boolean'||!Array.isArray(data.current.devices)||
    data.current.devices.some(d=>!['idle','busy','unknown'].includes(d.state)||!Array.isArray(d.owners)||!Number.isInteger(d.process_count)||!Array.isArray(d.processes))||
    !Array.isArray(data.history?.series)||!Array.isArray(data.history.users))throw Error('GPU 监控返回了无效数据');
  state.data=data;state.error='';render();
 }
 catch(e){if(epoch===state.epoch){state.error=e.name==='AbortError'?'GPU 数据读取超时，稍后自动重试':e.message;render();}}
 finally{clearTimeout(timeout);if(epoch===state.epoch){state.controller=null;$('gpuRefresh').disabled=false;if(active())state.timer=setTimeout(load,15000);}}
}
function reload(){stop();controls();load();}
function zoom(hours){state.hours=Math.max(.25,Math.min(72,hours));if(state.hours===72)state.end=null;reload();}
$('gpuRefresh').addEventListener('click',load);
$('gpuCopy').addEventListener('click',async()=>{
 const uuid=$('gpuUUID').textContent;
 if(!uuid)return;
 const feedback=$('gpuCopy').nextElementSibling;
 try{await AlphaClipboard.writeText(uuid);if($('gpuUUID').textContent===uuid)feedback.textContent='已复制';}
 catch{if($('gpuUUID').textContent===uuid)feedback.textContent='复制失败，请手动复制。';}
});
$('gpuCards').addEventListener('click',event=>{
 const button=event.target.closest('[data-gpu-select]');
 if(!button)return;
 const current=state.data.current;
 const device=current.devices.find(d=>d.uuid===button.dataset.gpuSelect);
 if(!device)return;
 const changed=state.selected!==device.uuid;
 state.selected=device.uuid;
 for(const row of $('gpuCards').children)row.setAttribute('aria-pressed',row===button);
 renderProcesses(device,current.stale||!!current.error||!!state.error,current.at);
 const panel=$('gpuProcesses');
 if(changed)motion?.arrive(panel);
 if(panel.getBoundingClientRect().top>window.innerHeight-80)panel.scrollIntoView({block:'nearest'});
});
$('gpuRanges').addEventListener('click',e=>{const b=e.target.closest('[data-gpu-hours]');if(b)zoom(Number(b.dataset.gpuHours));});
$('gpuZoomIn').addEventListener('click',()=>zoom(state.hours/2));$('gpuZoomOut').addEventListener('click',()=>zoom(state.hours*2));
$('gpuStep').addEventListener('change',e=>{state.step=Number(e.target.value);reload();});
$('gpuLive').addEventListener('click',()=>{state.end=null;reload();});
$('gpuPan').addEventListener('input',e=>showWindow(e.target));
$('gpuPan').addEventListener('change',e=>{const offset=Number(e.target.max)-Number(e.target.value);state.end=offset<=0?null:(state.data?.now||Date.now()/1000)-offset*3600;reload();});
let resizeTimer;window.addEventListener('resize',()=>{clearTimeout(resizeTimer);if(active())resizeTimer=setTimeout(renderHistory,150);});
return {
 open(){render();load();},
 close:stop,
 reset(){
  stop();
  Object.assign(state,{data:null,error:'',selected:null,hours:6,step:0,end:null});
  colors.clear();
  $('gpuStep').value='0';
  render();
 }
};
}
window.GPUUI={create,view,ownerLabel};
const root=document.getElementById('page-gpus');
if(root)Object.assign(window.GPUUI,create(root,{
 toolbar:document.getElementById('gpuTools'),motion:Motion,
 initialCard:new URLSearchParams(window.location.search).get('gpu'),
 request:(...args)=>api(...args),active:()=>!!platform.user&&platform.page==='gpus'
}));
})();
