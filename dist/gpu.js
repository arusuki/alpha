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
  <section class="gpu-monitor" aria-label="当前 GPU 与历史利用率">
      <header class="gpu-update">
        <p id="gpuStatus" role="status"></p>
        <button id="gpuRefresh" type="button"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M20 10a8 8 0 1 0-.6 6M20 4v6h-6"/></svg>刷新 GPU</button>
      </header>
    <header><h2 id="gpuTrendWindow">负载趋势</h2><span id="gpuResolution" class="gpu-meta"></span></header>
    <div class="gpu-chart-controls">
      <div id="gpuRanges" class="gpu-segments" role="group" aria-label="时间范围">
        <button data-gpu-hours="1">1h</button><button data-gpu-hours="6" aria-pressed="true">6h</button>
        <button data-gpu-hours="24">24h</button><button data-gpu-hours="72">72h</button>
      </div>
      <div class="gpu-zoom"><button id="gpuZoomIn" aria-label="放大时间线">＋</button><button id="gpuZoomOut" aria-label="缩小时间线">−</button><span id="gpuWindow"></span></div>
      <label class="gpu-step">采样
        <select id="gpuStep">
          <option value="0">自动</option><option value="15">15 秒</option><option value="60">1 分钟</option>
          <option value="300">5 分钟</option><option value="900">15 分钟</option><option value="3600">1 小时</option>
        </select>
      </label>
      <button id="gpuLive" aria-pressed="true">● <span>跟随</span>实时</button>
      <div class="gpu-pan"><span>72h 前</span><div class="gpu-pan-track"><input id="gpuPan" type="range" min="0" max="66" step="0.25" value="66" aria-label="在最近 72 小时内平移时间窗口"></div><span>现在</span></div>
    </div>
    <div id="gpuEmpty" class="gpu-empty" hidden><h2>尚未检测到 GPU</h2><p>节点检测到 NVIDIA GPU 后会自动显示设备和进程。</p></div>
    <div class="gpu-axis">
      <span>当前显存</span><span id="gpuTicks"></span><span>当前负载</span>
    </div>
    <div id="gpuCards" class="gpu-cards"><div id="gpuCharts"></div><div class="gpu-ruler" hidden><span></span></div></div>
    <p id="gpuReading" role="status"></p>
    <div id="gpuLegend" class="gpu-legend"></div>
    <p class="gpu-footnote">曲线表示整卡利用率，灰底表示缺测。<span class="gpu-key-tip">点姓名突出色带，聚焦 GPU 后按左右键逐点比较。</span><span class="gpu-touch-tip">点 GPU 查看进程，点姓名突出色带。</span></p>
  </section>
    <section class="gpu-summary" aria-label="节点概览">
      <div class="gpu-stat" title="存在活动进程的 GPU 数量 / 检测到的物理卡数量">
        <span>使用中 GPU</span>
        <div class="gpu-number"><b id="gpuBusy">—</b><small>/ <span id="gpuCount">—</span> 张</small></div>
      </div>
      <div class="gpu-stat" title="当前节点全部 GPU 的已用显存与总显存之和">
        <span>已用显存 <small>GiB</small></span>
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

  <aside class="gpu-inspector">
    <section id="gpuProcesses" class="gpu-panel" tabindex="-1" hidden>
      <header>
        <h2 id="gpuProcessTitle"></h2><span id="gpuProcessCount" class="gpu-count"></span>
        <details id="gpuIdentity">
          <summary>设备 ID</summary>
          <div><code id="gpuUUID"></code><button id="gpuCopy" type="button">复制 ID</button><span role="status"></span></div>
        </details>
      </header>
      <div id="gpuDevice"></div>
      <ul id="gpuProcessRows"></ul>
      <button type="button" id="gpuBack">↑ 返回时间轴</button>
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

  </aside>
</div>`;
if(toolbar)toolbar.append(root.querySelector('.gpu-update'));
const $=id=>root.querySelector('#'+id)||toolbar?.querySelector('#'+id);
const {esc}=DiskCapacity;
const state={data:null,error:'',selected:null,hours:6,step:0,end:null,timer:null,timeout:null,controller:null,epoch:0};
const palette=['#456d8e','#a04f6c','#706098','#98732b','#33797b','#855577','#5c699d','#745c57'];
const colors=new Map();
function color(owner){
 if(!colors.has(owner)){
  const i=colors.size;
  colors.set(owner,palette[i]||`hsl(${184+i*97%160} 33% 42%)`);
 }
 return colors.get(owner);
}
const value=(n,d=0)=>n==null?'—':Number(n).toLocaleString('zh-CN',{maximumFractionDigits:d});
const timestamp=(t,seconds=false)=>new Date(t*1000).toLocaleString('zh-CN',{
 month:'2-digit',day:'2-digit',hour:'2-digit',minute:'2-digit',second:seconds?'2-digit':undefined,hour12:false
});
function duration(s){if(s==null)return '未知';s=Math.max(0,s);if(s<60)return `${Math.floor(s)} 秒`;if(s<3600)return `${Math.floor(s/60)} 分钟`;return `${Math.floor(s/3600)} 小时 ${Math.floor(s%3600/60)} 分钟`;}
const dot=name=>`<i style="background:${color(name)}"></i>`;
function replace(id,html){const el=$(id);if(el.innerHTML!==html)el.innerHTML=html;}
function controls(){
 root.querySelectorAll('[data-gpu-hours]').forEach(b=>b.setAttribute('aria-pressed',Number(b.dataset.gpuHours)===state.hours));
 motion?.select($('gpuRanges'));
 $('gpuWindow').textContent=[1,6,24,72].includes(state.hours)?'':`${value(state.hours,2)}h`;$('gpuLive').setAttribute('aria-pressed',state.end===null);
 $('gpuZoomIn').disabled=state.hours<=.25;$('gpuZoomOut').disabled=state.hours>=72;
 const pan=$('gpuPan'),max=72-state.hours;
 pan.disabled=!state.data||max<=0;
 if(!state.data){
  pan.removeAttribute('aria-valuetext');
  pan.removeAttribute('title');
  return;
 }
 const offset=state.end===null?0:Math.max(0,(state.data.now-state.end)/3600);
 // At fine zoom the right edge may fall between quarter-hour ticks.
 let step=.25;
 while(max%step)step/=2;
 pan.step=String(step);
 pan.max=String(max);
 pan.value=String(Math.max(0,max-offset));
 showWindow(pan);
}
function windowRange(from,to){
 const seconds=(to-from)%60!==0;
 return timestamp(from,seconds)+' — '+timestamp(to,seconds);
}
function panEnd(pan){
 return state.data.now-(Number(pan.max)-Number(pan.value))*3600;
}
function showWindow(pan){
 if(!state.data)return;
 const start=Number(pan.value),end=panEnd(pan);
 const range=windowRange(end-state.hours*3600,end);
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
 replace('gpuCapacity',memoryKnown?'/ '+gib(capacity)+'<span> GiB</span>':'');
 $('gpuStatus').dataset.error=String(stale);
 const sampled=current?.at?new Date(current.at*1000).toLocaleTimeString('zh-CN',{hour12:false}):'';
 $('gpuStatus').textContent=stale?[note,sampled&&'上次采集 '+timestamp(current.at)].filter(Boolean).join(' · '):
   [note,'最近采集 '+sampled].filter(Boolean).join(' · ');
 $('gpuEmpty').hidden=devices.length>0||!current?.at||stale;
}
function deviceStatus(d,stale){
 if(stale||d.state==='unknown')return '状态未知';
 if(d.compute_mode==='Prohibited')return '计算已禁用';
 if(d.mig)return 'MIG 已启用';
 return d.state==='busy'?'使用中':'空闲';
}
const loadLabel=d=>hasLoad(d)?value(d.utilization)+'%':'—';
const heat=d=>Number.isFinite(d.temperature)?value(d.temperature)+' °C':'—';
function memory(d){
 if(!hasMemory(d))return '—';
 const used=d.memory_used_mib;
 return (used>0&&used<51.2?value(used)+' MiB':gib(used))+' / '+gib(d.memory_total_mib)+' GiB';
}
function current(d,stale){
 const owners=stale?[]:d.owners;
 const status=deviceStatus(d,stale),load=stale?'—':loadLabel(d);
 const vram=stale?'—':memory(d),temp=stale?'—':heat(d);
 const names=owners.map(ownerLabel).join('、')||(stale?'':d.process_count?'归属待识别':'无占用者');
 const process=stale?'—':d.process_count;
 const previous=stale?`上次采样 · 利用率 ${loadLabel(d)} · 显存 ${memory(d)} · ${heat(d)}`:'';
 const label=[gpuName(d),d.name,status,'显存 '+vram,'利用率 '+load,temp,names,process+' 个进程',previous].filter(Boolean).join(' · ');
 return `<button type="button" class="gpu-card gpu-occupancy" data-gpu-select="${esc(d.uuid)}" data-state="${esc(d.state)}"
   aria-pressed="${state.selected===d.uuid}" aria-controls="gpuProcesses" aria-label="${esc(label)}">
   <span class="gpu-now" title="${esc(label)}">
     <span class="gpu-id"><b>${gpuName(d)}</b><span class="gpu-state">${status}</span></span>
     <span class="gpu-vram">${esc(vram)}</span>
     <span class="gpu-meter" ${stale||!hasMemory(d)?'data-unknown':''}>${!stale&&hasMemory(d)?`<i style="width:${100*d.memory_used_mib/d.memory_total_mib}%"></i>`:''}</span>
     <span class="gpu-names">${owners.map(name=>`<span>${dot(name)}<span>${esc(ownerLabel(name))}</span></span>`).join('')}</span>
   </span>
   <span class="gpu-core"><b>${load}</b><span class="gpu-heat">${temp}</span><span class="gpu-tasks">${process} 个进程</span></span>
 </button>${previous?`<span class="gpu-previous">${esc(previous)}</span>`:''}`;
}
function processOwner(p){
 return p.owner==='未归属容器'&&p.container?p.owner+' · '+p.container:p.owner||'未识别';
}
function renderProcesses(device,stale,at){
 $('gpuProcesses').hidden=!device;
 const uuid=device?.uuid||'';
 if($('gpuUUID').textContent!==uuid){
   $('gpuIdentity').open=false;
   $('gpuCopy').nextElementSibling.textContent='';
   $('gpuUUID').textContent=uuid;
 }
 $('gpuProcessTitle').textContent=device?gpuName(device)+(stale?' · 上次采集的进程':' · 当前进程'):'';
 $('gpuProcessCount').textContent=device?.process_count??'';
 if(!device){$('gpuProcessRows').replaceChildren();$('gpuDevice').replaceChildren();return;}
 const bars=hasMemory(device)&&device.processes.every(p=>p.memory_mib!=null)&&
   device.processes.reduce((sum,p)=>sum+p.memory_mib,0)<=device.memory_used_mib;
 const segments=bars?device.processes.map(p=>
   `<i style="width:${p.memory_mib/device.memory_total_mib*100}%;background:${color(processOwner(p))}" title="${esc(ownerLabel(processOwner(p)))} · ${value(p.memory_mib)} MiB"></i>`).join(''):'';
 const meter=hasMemory(device)?`<div class="gpu-graduation" aria-hidden="true" style="--used:${device.memory_used_mib/device.memory_total_mib*100}%">${segments}</div>`:'';
 replace('gpuDevice',`<span>${esc(device.name)} · ${heat(device)}</span>
   <div class="gpu-memory-label">显存 <b>${esc(memory(device))}</b></div>${meter}`);
 const rows=device.processes.map(p=>`<li>
   <div><span class="gpu-owner">${dot(processOwner(p))}${esc(ownerLabel(p.owner))}</span>
     <b>${p.memory_mib==null?'—':value(p.memory_mib)+' MiB'}</b></div>
   <span title="${esc(p.container_id)}">${esc(p.container||(p.owner.startsWith('host:')?'宿主机':'归属待识别'))}</span>
   <code>${esc(p.name)} · ${esc(p.kind)}</code>
   <small>PID ${esc(p.pid)} · 已运行 ${duration(p.started_at==null?null:at-p.started_at)}</small>
 </li>`).join('');
 replace('gpuProcessRows',rows||'<li class="gpu-no-data">当前没有观测到 GPU 进程</li>');
}
function render(){
 controls();
 const snapshot=state.data?.current,{devices,unavailable:stale,note}=view(snapshot,state.error);
 renderSummary(devices,stale,snapshot,note);
 const selected=devices.find(d=>d.uuid===state.selected)||devices.find(d=>String(d.index)===initialCard)||
   devices.find(d=>d.state==='busy')||devices[0];
 state.selected=selected?.uuid||null;
 const history=state.data?.history;
 const hasHistory=history&&(history.since!=null||history.series.length||history.users.length);
 root.classList.toggle('gpu-no-history',!devices.length&&!hasHistory&&state.end===null);
 $('gpuProcesses').parentElement.hidden=!selected&&!history?.users.length;
 const {gpuSelect,trace}=document.activeElement?.dataset||{},previous=probe;
 renderHistory(devices,stale);
 if(gpuSelect||trace!=null)Array.from(root.querySelectorAll('[data-gpu-select],[data-trace]')).find(b=>
   gpuSelect?b.dataset.gpuSelect===gpuSelect:b.dataset.trace===trace)?.focus({preventScroll:true});
 motion?.select(board);
 renderProcesses(selected,stale,snapshot?.at);
 if(previous)showProbe(previous.uuid,previous.ratio);
}
function renderHistory(devices,stale){
 const h=state.data?.history;
 if(!h){
  clearProbe();
  for(const id of ['gpuResolution','gpuLegend','gpuCharts','gpuTicks','gpuRanking','gpuCoverage'])$(id).replaceChildren();
  $('gpuTrendWindow').textContent='负载趋势';
  return;
 }
 $('gpuTrendWindow').textContent='负载趋势 · '+value((h.to-h.from)/3600,2)+'h';
 const merged=state.data.requestedStep>0&&h.step>state.data.requestedStep;
 const interval=h.step%60?value(h.step)+' 秒':duration(h.step);
 $('gpuResolution').textContent=`${windowRange(h.from,h.to)} · ${merged?'已合并为 ':''}${interval} / 点`;
 const byID=new Map(h.series.map(s=>[s.uuid,s]));
 const charts=devices.map(d=>chart(byID.get(d.uuid)||{uuid:d.uuid,name:d.name,points:[]},h,d,stale));
 h.series.filter(s=>!devices.some(d=>d.uuid===s.uuid)).forEach(s=>charts.push(chart(s,h)));
 replace('gpuCharts',charts.join('')||'<p class="gpu-no-data">此时间段没有 GPU 历史记录。</p>');
 $('gpuTicks').classList.toggle('with-date',h.to-h.from>=86400);
 const stamp=t=>h.to-h.from>=86400?timestamp(t):new Date(t*1000).toLocaleTimeString('zh-CN',{hour:'2-digit',minute:'2-digit',hour12:false});
 replace('gpuTicks',Array.from({length:5},(_,i)=>`<time>${stamp(h.from+(h.to-h.from)*i/4)}</time>`).join(''));
 const legend=new Set(h.series.flatMap(s=>s.points.flatMap(p=>Object.keys(p.owners))));
 replace('gpuLegend',[...legend].sort().map(name=>`<button type="button" data-trace="${esc(name)}" title="突出此人的占用色带"><span>${dot(name)}${esc(ownerLabel(name))}</span></button>`).join('')+
   '<span><i style="background:#505760"></i>共享或归属不唯一</span>');
 traceOwner(legend.has(traced)?traced:null);
 const max=h.users[0]?.seconds||1;
 replace('gpuRanking',h.users.map(u=>`<div class="gpu-rank-row">
   <span class="gpu-owner">${dot(u.owner)}${esc(ownerLabel(u.owner))}</span>
   <div class="gpu-rank-track" role="img" aria-label="${esc(ownerLabel(u.owner))}，${value(u.seconds/3600,2)} GPU 小时">
    <i style="width:${u.seconds/max*100}%;background:${color(u.owner)}"></i>
   </div>
   <strong>${value(u.seconds/3600,2)}</strong></div>`).join('')||'<p class="gpu-no-data">最近 72 小时尚无已记录的用户占用。</p>');
 $('gpuCoverage').textContent=h.since?`统计窗口 ${timestamp(state.data.now-72*3600)} — ${timestamp(state.data.now)} · 最早有效采样 ${timestamp(h.since)}`:'服务开始采集后逐步积累，采集空档不计时。';
}
let traced=null;
function traceOwner(name){
 traced=name;
 board.parentElement.toggleAttribute('data-tracing',name!=null);
 $('gpuLegend').querySelectorAll('button').forEach(b=>b.setAttribute('aria-pressed',b.dataset.trace===name));
 board.querySelectorAll('[data-lane]').forEach(lane=>lane.classList.toggle('gpu-traced',lane.dataset.lane===name));
}
$('gpuLegend').addEventListener('click',e=>{
 const button=e.target.closest('button');
 if(button)traceOwner(button.dataset.trace===traced?null:button.dataset.trace);
});
function signal(points,h){
 const x=t=>Number((Math.min(1,Math.max(0,(t-h.from)/(h.to-h.from||1)))*1000).toFixed(3));
 let end=h.from,line='',fill='',gaps='',lanes='',start=0,trace='',ink='',name='';
 const occupancy=new Map();
 function gap(t){
  if(x(t)>x(end))gaps+=`<rect class="gpu-gap" x="${x(end)}" width="${x(t)-x(end)}" height="100"><title>${timestamp(end,true)} — ${timestamp(t,true)} · 缺少利用率采样</title></rect>`;
 }
 function close(){
  if(!trace)return;
  fill+=`<path d="${trace} V100 H${start}Z" fill="${ink}" />`;
  line+=`<path class="gpu-line" d="${trace}" stroke="${ink}"><title>${esc(name)}</title></path>`;
  trace='';
 }
 for(const p of points){
  const owners=Object.keys(p.owners),next=Math.min(h.to,p.at+h.step);
  for(const owner of owners){
   if(!(p.owners[owner]>0))continue;
   if(!occupancy.has(owner))occupancy.set(owner,[]);
   const runs=occupancy.get(owner),last=runs.at(-1);
   if(last&&last.end===p.at&&last.seconds===p.owners[owner])last.end=next;
   else runs.push({at:p.at,end:next,seconds:p.owners[owner]});
  }
  if(!hasLoad(p))continue;
  const stroke=owners.length===1?color(owners[0]):'#505760';
  const label=owners.map(ownerLabel).join('、')||'未观测到用户进程';
  const y=Number((100-p.utilization).toFixed(2)),adjacent=Math.abs(p.at-end)<.001;
  if(trace&&adjacent)trace+='V'+y;
  if(!adjacent||ink!==stroke||label!==name)close();
  if(!trace){
   start=x(p.at);
   trace=`M${start} ${y}`;
   ink=stroke;
   name=label;
  }
  gap(p.at);
  end=next;
  trace+='H'+x(end);
 }
 close();
 gap(h.to);
 for(const [owner,runs] of occupancy){
  const label=esc(ownerLabel(owner));
  lanes+=`<span class="gpu-lane" data-lane="${esc(owner)}"><span>${label}</span>
   <svg viewBox="0 0 1000 5" preserveAspectRatio="none" role="img" aria-label="${label}的占用时间带" fill="${color(owner)}">
   ${runs.map(r=>`<rect x="${x(r.at)}" width="${x(r.end)-x(r.at)}" height="5" opacity="${.5+.5*Math.min(1,r.seconds/h.step)}"/>`).join('')}
   </svg></span>`;
 }
 const empty=line?'':`<span class="gpu-missing">${points.length?'设备未提供利用率':'此时间段暂无采集数据'}</span>`;
 return `<svg class="gpu-plot" viewBox="0 0 1000 100" preserveAspectRatio="none" role="img" aria-label="${windowRange(h.from,h.to)} 利用率">
    ${gaps}<g class="gpu-area">${fill}</g>${line}</svg>
    ${empty}<span class="gpu-lanes">${lanes}</span><span class="gpu-reading"></span>`;
}
function chart(s,h,d,stale){
 const label=d?current(d,stale):`<span class="gpu-past" tabindex="0">历史设备<br>${esc(s.name)}</span>`;
 return `<article class="gpu-chart" data-device="${esc(s.uuid)}">
   ${label}<div class="gpu-trend">${signal(s.points,h)}</div>
 </article>`;
}
const ruler=root.querySelector('.gpu-ruler'),board=$('gpuCards');
let probe;
function clearProbe(){
 probe=null;
 ruler.hidden=true;
 ruler.firstElementChild.textContent='';
 board.classList.remove('gpu-probing');
 $('gpuReading').textContent='';
}
function sampleLabel(point){
 if(!point)return '无采样';
 const seconds=s=>value(s,1)+' 秒';
 const names=Object.entries(point.owners).map(([owner,s])=>ownerLabel(owner)+' '+seconds(s));
 const load=hasLoad(point)?'利用率 '+value(point.utilization,1)+'%':'利用率未知';
 return [load,'有效采样 '+seconds(point.observed_seconds),names.join('、')||'未观测到用户进程'].join(' · ');
}
function showProbe(uuid,ratio){
 const h=state.data?.history;
 if(!h||!(h.to>h.from))return;
 const at=h.from+Math.max(0,Math.min(h.to-h.from-.001,ratio*(h.to-h.from)));
 const interval=Math.floor((at-h.from)/h.step),time=h.from+interval*h.step;
 probe={uuid,interval,ratio};
 ruler.hidden=false;
 const start=timestamp(time,true),end=timestamp(Math.min(time+h.step,h.to),true);
 ruler.firstElementChild.textContent=start;
 board.classList.add('gpu-probing');
 board.classList.toggle('gpu-backwards',ratio>.5);
 board.style.setProperty('--probe',ratio*100+'%');
 let detail='';
 board.querySelectorAll('.gpu-chart').forEach(el=>{
  const series=h.series.find(s=>s.uuid===el.dataset.device);
  const point=series?.points.find(p=>Math.abs(p.at-time)<.001);
  const owners=point?Object.keys(point.owners).map(ownerLabel):[];
  const label=point?[hasLoad(point)?value(point.utilization,1)+'%':'—',...owners].join(' · '):'无采样';
  const reading=el.querySelector('.gpu-reading');
  if(reading.textContent!==label)reading.textContent=label;
  if(el.dataset.device!==uuid)return;
  const name=el.querySelector('.gpu-id b')?.textContent||series?.name;
  detail=`${name} · ${start} — ${end} · ${sampleLabel(point)}`;
 });
 if(!detail)return clearProbe();
 if($('gpuReading').textContent!==detail)$('gpuReading').textContent=detail;
}
function pointProbe(e){
 const row=e.target.closest('.gpu-chart'),plot=row?.querySelector('.gpu-trend');
 if(!plot)return clearProbe();
 const {left,width}=plot.getBoundingClientRect();
 if(e.clientX<left||e.clientX>left+width)return clearProbe();
 showProbe(row.dataset.device,(e.clientX-left)/width);
}
board.addEventListener('pointerdown',pointProbe);
board.addEventListener('pointermove',pointProbe);
board.addEventListener('pointerleave',e=>{if(e.pointerType!=='touch')clearProbe();});
board.addEventListener('focusout',clearProbe);
board.addEventListener('keydown',e=>{
 if(e.key==='Escape')return clearProbe();
 const h=state.data?.history;
 if(!h||!['ArrowLeft','ArrowRight','Home','End'].includes(e.key))return;
 e.preventDefault();
 const last=Math.ceil((h.to-h.from)/h.step)-1;
 const move=(probe?.interval??last)+(e.key==='ArrowLeft'?-1:1);
 const index=e.key==='Home'?0:e.key==='End'?last:Math.max(0,Math.min(last,move));
 showProbe(e.target.closest('.gpu-chart').dataset.device,Math.min(1,(index+.5)*h.step/(h.to-h.from)));
});
function stop(){
 clearTimeout(state.timer);
 clearTimeout(state.timeout);
 state.epoch++;
 state.controller?.abort();
 state.controller=null;
 $('gpuRefresh').disabled=false;
}
async function readWindow(query,signal){
 const read=()=>request('/api/gpu/overview?'+query,{signal});
 try{return await read();}
 catch(error){
  if(signal.aborted||error.status!==400||!query.has('end'))throw error;
  // If the server clock moved past the window, recover once in live mode.
  query.delete('end');
  return read();
 }
}
async function load(){
 if(!active()||state.controller)return;
 clearTimeout(state.timer);const epoch=state.epoch,controller=new AbortController();state.controller=controller;$('gpuRefresh').disabled=true;
 state.timeout=setTimeout(()=>controller.abort(),20000);
 const requestedStep=state.step;
 const query=new URLSearchParams({hours:state.hours,step:requestedStep||Math.max(15,Math.ceil(state.hours*3600/360/15)*15)});
 if(state.end!==null){
  const elapsed=Math.max(0,Date.now()-state.data.receivedAt)/1000;
  const oldestEnd=state.data.now+elapsed-(72-state.hours)*3600;
  query.set('end',Math.max(state.end,oldestEnd));
 }
 try{
  const data=await readWindow(query,controller.signal);
  if(epoch!==state.epoch)return;
  if(!Number.isFinite(data.now)||typeof data.current?.stale!=='boolean'||!Array.isArray(data.current.devices)||
    data.current.devices.some(d=>!['idle','busy','unknown'].includes(d.state)||!Array.isArray(d.owners)||!Number.isInteger(d.process_count)||!Array.isArray(d.processes))||
    !Array.isArray(data.history?.series)||!Array.isArray(data.history.users))throw Error('GPU 监控返回了无效数据');
  state.end=query.has('end')?data.history.to:null;
  state.data={...data,requestedStep,receivedAt:Date.now()};
  state.error='';
  render();
 }
 catch(e){if(epoch===state.epoch){state.error=e.name==='AbortError'?'GPU 数据读取超时，稍后自动重试':e.message;render();}}
 finally{
  if(epoch===state.epoch){
   clearTimeout(state.timeout);
   state.controller=null;
   $('gpuRefresh').disabled=false;
   if(active())state.timer=setTimeout(load,15000);
  }
 }
}
function reload(){stop();clearProbe();controls();load();}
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
 const button=event.target.closest('.gpu-chart')?.querySelector('[data-gpu-select]');
 if(!button)return;
 const current=state.data.current;
 const device=current.devices.find(d=>d.uuid===button.dataset.gpuSelect);
 if(!device)return;
 const changed=state.selected!==device.uuid;
 state.selected=device.uuid;
 for(const row of board.querySelectorAll('[data-gpu-select]'))row.setAttribute('aria-pressed',row===button);
 motion?.select(board);
 renderProcesses(device,current.stale||!!current.error||!!state.error,current.at);
 const panel=$('gpuProcesses');
 if(changed)motion?.arrive(panel);
 const rect=panel.getBoundingClientRect();
 if(rect.top>window.innerHeight-180||rect.bottom<100){
  panel.focus({preventScroll:true});
  panel.scrollIntoView({block:'nearest'});
 }
});
$('gpuBack').onclick=()=>{
 const selected=board.querySelector('[aria-pressed=true]');
 selected?.focus({preventScroll:true});
 selected?.scrollIntoView({block:'center'});
};
$('gpuRanges').addEventListener('click',e=>{const b=e.target.closest('[data-gpu-hours]');if(b)zoom(Number(b.dataset.gpuHours));});
$('gpuZoomIn').addEventListener('click',()=>zoom(state.hours/2));$('gpuZoomOut').addEventListener('click',()=>zoom(state.hours*2));
$('gpuStep').addEventListener('change',e=>{state.step=Number(e.target.value);reload();});
$('gpuLive').addEventListener('click',()=>{state.end=null;reload();});
$('gpuPan').addEventListener('input',e=>showWindow(e.target));
$('gpuPan').addEventListener('change',e=>{
 const pan=e.target;
 if(!active()||pan.disabled)return;
 state.end=Number(pan.value)===Number(pan.max)?null:panEnd(pan);
 reload();
});
return {
 open(){render();load();},
 leave:stop,
 close:stop,
 reset(){
  stop();
  Object.assign(state,{data:null,error:'',selected:null,hours:6,step:0,end:null});
  clearProbe();
  traceOwner(null);
  colors.clear();
  $('gpuStep').value='0';
  render();
 }
};
}
window.GPUUI={create,view,ownerLabel};
const root=document.getElementById('page-gpus');
if(root){
 const active=()=>!!platform.user&&platform.page==='gpus'&&!document.hidden;
 const adminGPU=create(root,{
  toolbar:document.getElementById('gpuTools'),motion:Motion,
  initialCard:new URLSearchParams(window.location.search).get('gpu'),
  request:(...args)=>api(...args),active
 });
 Object.assign(window.GPUUI,adminGPU);
 document.addEventListener('visibilitychange',()=>{
  if(document.hidden)adminGPU.leave();
  else if(active())adminGPU.open();
 });
}
})();
