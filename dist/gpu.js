'use strict';
(()=>{
function ownerLabel(name){return name.startsWith('host:')?`宿主机 · ${name.slice(5)}`:name||'未识别';}
function view(snapshot,error=''){
 const unavailable=!snapshot||snapshot.stale||!!error,devices=snapshot?.devices||[];
 const note=error||snapshot?.error||(!snapshot?.at?'GPU 状态待获取':snapshot.stale?'GPU 数据已过期':snapshot.warning);
 return {unavailable,note,devices:unavailable?devices.map(d=>({...d,state:'unknown'})):devices};
}
function create(root,{request,active}){
root.classList.add('gpu-view');
root.innerHTML=`<div class="gpu-layout">
  <div class="gpu-live">
    <section class="gpu-monitor" aria-label="当前 GPU 用量">
      <header class="gpu-update">
        <h2>设备状态</h2>
        <p id="gpuStatus" role="status"></p>
        <button id="gpuRefresh" type="button"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M20 10a8 8 0 1 0-.6 6M20 4v6h-6"/></svg>刷新 GPU</button>
      </header>
      <div class="gpu-devices">
        <div class="gpu-columns" aria-hidden="true"><span>设备</span><span>GPU 利用率</span><span>显存占用</span><span>温度</span><span>使用者</span><span>进程</span></div>
        <div id="gpuCards" class="gpu-cards"></div>
      </div>
      <div id="gpuEmpty" class="gpu-empty" hidden><h2>尚未检测到 GPU</h2><p>节点检测到 NVIDIA GPU 后会自动显示设备和进程。</p></div>
    </section>
    <section id="gpuProcesses" class="gpu-panel" hidden>
      <header>
        <h2 id="gpuProcessTitle"></h2><span id="gpuProcessCount" class="gpu-count"></span>
        <code id="gpuUUID" class="gpu-meta"></code>
      </header>
      <div class="gpu-table-wrap">
        <table><thead><tr><th>用户 / 容器</th><th>进程</th><th>PID</th><th>显存</th><th>进程已运行</th></tr></thead><tbody id="gpuProcessRows"></tbody></table>
      </div>
    </section>
  </div>
  <div class="gpu-aside">
    <section class="gpu-summary" aria-label="节点概览">
      <h2>节点概览</h2>
      <div class="gpu-stat" title="有活动进程的 GPU 数量 / 检测到的物理卡数量">
        <div class="gpu-stat-label">使用中的 GPU</div>
        <div class="gpu-number"><b id="gpuBusy">—</b><small>/ <span id="gpuCount">—</span> 张</small></div>
        <svg class="gpu-figure" viewBox="0 0 180 102" aria-hidden="true">
          <path d="M8 18v65m0-57H3m5 49H3m154-53v-8h9v8M35 83v8h57v-8" stroke-width="2.2"/>
          <rect x="14" y="22" width="155" height="61" rx="5" class="figure-paper"/>
          <path d="M22 30h139M22 76h139M24 15h22m-22-5h10" opacity=".52"/>
          <path d="M44 83v8m8-8v8m8-8v8m8-8v8m8-8v8m8-8v8" stroke-width="1.3"/>
          <rect x="114" y="36" width="41" height="30" rx="2" class="figure-tint"/>
          <path d="M121 42h27m-27 6h27m-27 6h27m-27 6h27"/>
          <circle cx="62" cy="52" r="24" class="figure-paper"/>
          <circle cx="62" cy="52" r="7" class="figure-tint"/>
          <path d="M62 45c-9-9-15-5-16-2m23 9c9-9 5-15 2-16m-9 23c9 9 15 5 16 2M55 52c-9 9-5 15-2 16M67 47c0-13-7-14-10-13m10 23c13 0 14-7 13-10M57 57c0 13 7 14 10 13M57 47c-13 0-14 7-13 10" stroke-width="1.5"/>
          <circle cx="159" cy="74" r="2" fill="currentColor"/>
        </svg>
      </div>
      <div class="gpu-stat">
        <div class="gpu-stat-label">已用显存</div>
        <div class="gpu-number"><b id="gpuMemory">—</b><small id="gpuCapacity"></small></div>
        <svg class="gpu-figure" viewBox="0 0 180 102" aria-hidden="true">
          <path d="M24 17h23m-23-5h11m102 78h20" opacity=".52"/>
          <path d="M11 26h158v18a5 5 0 0 0 0 10v19H11V54a5 5 0 0 0 0-10Z" class="figure-paper"/>
          <path d="M18 73v10h57V73m9 0v10h78V73"/>
          <path d="M24 78h46m20 0h68" stroke-width="8" stroke-dasharray="2 5" stroke-linecap="butt"/>
          <g class="figure-tint">
            <rect x="23" y="37" width="25" height="26" rx="2"/>
            <rect x="56" y="37" width="25" height="26" rx="2"/>
            <rect x="99" y="37" width="25" height="26" rx="2"/>
            <rect x="132" y="37" width="25" height="26" rx="2"/>
          </g>
          <path d="M28 44h8m25 0h8m35 0h8m25 0h8M88 35h4v10h-4zm0 19h4v10h-4z" stroke-width="1.5"/>
          <path d="M23 32h58m18 0h58M23 68h58m18 0h58" opacity=".55"/>
          <circle cx="14" cy="17" r="1.6" fill="currentColor"/>
        </svg>
      </div>
      <div class="gpu-stat">
        <div class="gpu-stat-label">活动用户</div>
        <div class="gpu-number"><b id="gpuUsers">—</b><small>人</small></div>
        <svg class="gpu-figure" viewBox="0 0 180 102" aria-hidden="true">
          <path d="M16 72h13m-6 7h9m101 9h23m-13-5h13" opacity=".52"/>
          <rect x="54" y="12" width="98" height="60" rx="6" class="figure-tint"/>
          <rect x="44" y="20" width="98" height="60" rx="6" class="figure-paper"/>
          <rect x="34" y="28" width="98" height="60" rx="6" class="figure-paper"/>
          <circle cx="60" cy="51" r="8.5" class="figure-tint"/>
          <path d="M44 73c2-16 30-16 32 0Z" class="figure-tint"/>
          <path d="M86 47h32M86 56h24M86 69h12m6 0h14"/>
          <path d="M81 41v34" opacity=".45"/>
          <circle cx="159" cy="24" r="1.7" fill="currentColor"/>
        </svg>
      </div>
    </section>
    <section class="gpu-panel gpu-hours">
      <header><h2>用户 GPU 占用时长</h2><span class="gpu-meta">最近 72 小时</span></header>
      <div id="gpuRanking" class="gpu-ranking"></div>
      <p id="gpuCoverage" class="gpu-footnote"></p>
      <p class="gpu-footnote">同一用户在同卡上的进程按时间去重，多卡累加。多人共享时各自计时。进程运行时间从启动时算起，GPU 占用时长按采样记录计算。</p>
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
    <div class="gpu-pan"><span>72h 前</span><input id="gpuPan" type="range" min="0" max="66" step="0.25" value="66" aria-label="在最近 72 小时内平移时间窗口"><span>现在</span></div>
    <div id="gpuLegend" class="gpu-legend"></div>
    <div id="gpuCharts"></div>
    <p class="gpu-footnote">曲线表示整卡利用率，下方色带表示每位用户的占用时间。缺测时留空，利用率为零时也可能有进程占用。</p>
  </section>
</div>`;
const $=id=>root.querySelector('#'+id);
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
 $('gpuWindow').textContent=`${value(state.hours,2)}h`;$('gpuLive').setAttribute('aria-pressed',state.end===null);
 $('gpuZoomIn').disabled=state.hours<=.25;$('gpuZoomOut').disabled=state.hours>=72;
 const max=72-state.hours,now=state.data?.now||Date.now()/1000,offset=state.end===null?0:Math.max(0,(now-state.end)/3600);
 $('gpuPan').max=String(max);$('gpuPan').value=String(Math.max(0,max-offset));$('gpuPan').disabled=max<=0;
}
const gpuName=device=>'GPU '+String(device.index).padStart(2,'0');
const gib=mib=>value(mib/1024,1);
function renderSummary(devices,stale,current,note){
 const busy=devices.filter(d=>d.state==='busy').length;
 const memoryKnown=!stale&&devices.length&&devices.every(d=>d.memory_used_mib!=null&&d.memory_total_mib>0);
 const used=memoryKnown?devices.reduce((sum,d)=>sum+d.memory_used_mib,0):0;
 const capacity=memoryKnown?devices.reduce((sum,d)=>sum+d.memory_total_mib,0):0;
 $('gpuCount').textContent=current?.at?devices.length:'—';
 $('gpuBusy').textContent=stale?'—':busy;
 $('gpuUsers').textContent=stale?'—':new Set(devices.flatMap(d=>d.owners)).size;
 $('gpuMemory').textContent=memoryKnown?gib(used):'—';
 $('gpuCapacity').textContent=memoryKnown?'/ '+gib(capacity)+' GiB':'';
 $('gpuStatus').dataset.error=String(stale);
 const sampled=current?.at?new Date(current.at*1000).toLocaleTimeString('zh-CN',{hour12:false}):'';
 $('gpuStatus').textContent=stale?[note,sampled&&'上次采集 '+timestamp(current.at)].filter(Boolean).join(' · '):
   [note,'最近采集 '+sampled].filter(Boolean).join(' · ');
 $('gpuEmpty').hidden=devices.length>0||!current?.at||stale;
}
function meter(share){
 const width=share==null?0:Math.max(0,Math.min(100,share));
 return `<i class="gpu-meter" aria-hidden="true"><i style="width:${width}%"></i></i>`;
}
function deviceRow(d,stale){
 const hostOnly=d.owners.length>1&&d.owners.every(name=>name.startsWith('host:'));
 const owners=hostOnly?'宿主机 · '+d.owners.map(name=>name.slice(5)).join('、'):
   d.owners.map(ownerLabel).join('、')||(d.process_count?'归属待识别':'无活动进程');
 const mode=d.compute_mode==='Prohibited'?'计算已禁用':d.mig?'MIG 已启用':d.state==='busy'?'使用中':'无进程';
 const used=d.memory_used_mib,total=d.memory_total_mib;
 const memory=used==null?'—':gib(used);
 const status=stale?'状态未知':mode;
 const utilization=d.utilization==null?'—':value(d.utilization)+'%';
 const heat=d.temperature==null?'—':value(d.temperature)+' °C';
 const fraction=used==null||!total?null:used/total*100;
 return `<button type="button" class="gpu-card gpu-occupancy" data-gpu-select="${esc(d.uuid)}"
   data-state="${d.state}" aria-pressed="${state.selected===d.uuid}" aria-controls="gpuProcesses"
   aria-label="${gpuName(d)} ${esc(d.name)} · ${status} · 利用率 ${utilization} · 显存 ${memory} GiB · ${heat} · ${esc(owners)} · ${d.process_count} 个进程">
   <span class="gpu-id" title="${esc(d.uuid)}"><b>${gpuName(d)}</b>
     <span class="gpu-state">${status}</span><small>${esc(d.name).replace(/^NVIDIA /,'<span class="gpu-vendor">NVIDIA </span>')}</small>
   </span>
   <span class="gpu-core"><small>利用率</small><b>${utilization}</b>${meter(d.utilization)}</span>
   <span class="gpu-vram"><small>显存</small><b>${memory}</b><em>${total?'/ '+gib(total):''} GiB</em>${meter(fraction)}</span>
   <span class="gpu-heat">${heat}</span>
   <span class="gpu-names" title="${esc(owners)}">${esc(owners)}</span>
   <span class="gpu-tasks">${d.process_count}<small> 个进程</small><svg viewBox="0 0 16 16" aria-hidden="true"><path d="m6 4 4 4-4 4"/></svg></span>
 </button>`;
}
function renderProcesses(device,stale,at){
 $('gpuProcesses').hidden=!device;
 $('gpuUUID').textContent=device?.uuid||'';
 $('gpuProcessTitle').textContent=device?gpuName(device)+(stale?' · 上次采集的进程':' · 运行进程'):'';
 $('gpuProcessCount').textContent=device?.process_count??'';
 if(!device){$('gpuProcessRows').replaceChildren();return;}
 const rows=device.processes.map(p=>`<tr>
    <td><span class="gpu-owner">${dot(p.owner)}${esc(ownerLabel(p.owner))}</span>
      <small title="${esc(p.container_id)}">${esc(p.container||(p.owner.startsWith('host:')?'宿主机':'归属待识别'))}</small></td>
    <td>${esc(p.name)}<small>${esc(p.kind)}</small></td>
    <td class="mono">${p.pid}</td><td>${value(p.memory_mib)} MiB</td>
    <td>${duration(p.started_at==null?null:at-p.started_at)}</td>
   </tr>`).join('');
 replace('gpuProcessRows',rows||'<tr><td colspan="5">当前没有观测到 GPU 进程</td></tr>');
}
function render(){
 controls();
 const current=state.data?.current,{devices,unavailable:stale,note}=view(current,state.error);
 renderSummary(devices,stale,current,note);
 const selected=devices.find(d=>d.uuid===state.selected)||devices[0];
 state.selected=selected?.uuid||null;
 const focused=document.activeElement?.dataset?.gpuSelect;
 replace('gpuCards',devices.map(d=>deviceRow(d,stale)).join(''));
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
   <strong>${value(u.seconds/3600,2)}<small>GPU·h</small></strong></div>`).join('')||'<p class="gpu-no-data">最近 72 小时尚无已记录的用户占用。</p>');
 $('gpuCoverage').textContent=h.since?`统计窗口 ${timestamp(state.data.now-72*3600)} — ${timestamp(state.data.now)} · 最早有效采样 ${timestamp(h.since)}`:'服务开始采集后逐步积累，采集空档不计时。';
}
function chart(s,h,current,width){
 const device=current.find(d=>d.uuid===s.uuid);
 const left=34,plot=width-left-10,span=h.to-h.from||1,x=t=>left+(t-h.from)/span*plot,y=v=>106-v*.93;
 let svg=[0,50,100].map(v=>`<path class="gpu-grid" d="M${left} ${y(v)}H${width-10}"/><text x="0" y="${y(v)+4}">${v}%</text>`).join('');
 for(let i=0;i<=4;i++){
  const t=h.from+span*i/4;
  svg+=`<text x="${x(t)}" y="127" text-anchor="${i===0?'start':i===4?'end':'middle'}">${esc(new Date(t*1000).toLocaleTimeString('zh-CN',{hour:'2-digit',minute:'2-digit',hour12:false}))}</text>`;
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
$('gpuCards').addEventListener('click',event=>{
 const button=event.target.closest('[data-gpu-select]');
 if(!button)return;
 const current=state.data.current;
 const device=current.devices.find(d=>d.uuid===button.dataset.gpuSelect);
 if(!device)return;
 state.selected=device.uuid;
 for(const row of $('gpuCards').children)row.setAttribute('aria-pressed',row===button);
 renderProcesses(device,current.stale||!!state.error,current.at);
});
$('gpuRanges').addEventListener('click',e=>{const b=e.target.closest('[data-gpu-hours]');if(b)zoom(Number(b.dataset.gpuHours));});
$('gpuZoomIn').addEventListener('click',()=>zoom(state.hours/2));$('gpuZoomOut').addEventListener('click',()=>zoom(state.hours*2));
$('gpuStep').addEventListener('change',e=>{state.step=Number(e.target.value);reload();});
$('gpuLive').addEventListener('click',()=>{state.end=null;reload();});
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
if(root)Object.assign(window.GPUUI,create(root,{request:(...args)=>api(...args),active:()=>!!platform.user&&platform.page==='gpus'}));
})();
