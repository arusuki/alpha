'use strict';
(()=>{
const processView={epoch:0,timer:null,timeout:null,controller:null,data:null,error:'',selected:null,collapsed:new Set(),query:'',host:false,sort:'count-desc'};
const processHTML=new Map();
function processGroups() {
  const forest=processView.data?.forest;
  const groups=forest?[...(forest.containers||[]),...(forest.host?[{...forest.host,id:'@host'}]:[])]:[];
  const [key,direction]=processView.sort.split('-'),sign=direction==='asc'?1:-1;
  const byName=(a,b)=>processGroupName(a).localeCompare(processGroupName(b),'zh-CN',{numeric:true,sensitivity:'base'})||a.id.localeCompare(b.id);
  return groups.sort((a,b)=>sign*(key==='count'?(a.process_count-b.process_count)||byName(a,b):byName(a,b)));
}
function processGroupName(group) { return group.id==='@host'?'宿主机':group.name||'未识别名称'; }
// Flatten iteratively so unusually deep process ancestry cannot overflow the stack.
function processRows(group) {
  const rows=[],stack=(group.roots||[]).slice().reverse().map(node=>({node,depth:0,parent:-1}));
  while(stack.length){
    const row=stack.pop(),index=rows.length;rows.push(row);
    for(let i=(row.node.children||[]).length-1;i>=0;i--)stack.push({node:row.node.children[i],depth:row.depth+1,parent:index});
  }
  const query=processView.query.toLocaleLowerCase(),all=!query||`${processGroupName(group)} ${group.id}`.toLocaleLowerCase().includes(query);
  const matches=new Set();
  rows.forEach((row,index)=>{if(all||`${row.node.pid} ${row.node.binary} ${row.node.command} ${row.node.cwd||''}`.toLocaleLowerCase().includes(query))matches.add(index);});
  // Search keeps ancestors visible to explain where a matching process belongs.
  for(let index=rows.length-1;index>=0;index--)if(matches.has(index)&&rows[index].parent>=0)matches.add(rows[index].parent);
  const hidden=new Set();
  return rows.filter((row,index)=>{
    if(!query&&row.parent>=0&&(hidden.has(row.parent)||processView.collapsed.has(rows[row.parent].node.exec_id)))hidden.add(index);
    return matches.has(index)&&!hidden.has(index);
  });
}
function updateProcessHTML(id,html) { if(processHTML.get(id)!==html){$(id).innerHTML=html;processHTML.set(id,html);} }
function processGroupButton({group}) {
  const host=group.id==='@host',id=esc(group.id);
  return `<button data-process-group="${id}" aria-pressed="${group.id===processView.selected}">
    <span class="process-group-symbol" aria-hidden="true">${host?'H':'C'}</span>
    <span><strong>${esc(processGroupName(group))}</strong>
      ${host?'':`<small class="process-container-id" title="${id}">${id}</small>`}
      <small>${group.process_count} 个活动进程</small>
    </span><span aria-hidden="true">›</span>
  </button>`;
}
function processRow({node,depth}) {
  const hasChildren=!!node.children?.length;
  const folded=!processView.query&&processView.collapsed.has(node.exec_id);
  const binary=node.binary.split('/').pop()||node.binary;
  return `<tr><td><div class="process-command" style="--depth:${Math.min(depth,8)}">
    <button class="process-toggle" data-process-toggle="${esc(node.exec_id)}"
      aria-label="${folded?'展开':'收起'} PID ${node.pid} 的子进程" aria-expanded="${!folded}"
      ${!hasChildren||processView.query?'disabled':''}>${hasChildren?(folded?'›':'⌄'):'·'}</button>
    <span><strong title="${esc(node.binary)}">${esc(binary)}</strong><code>${esc(node.command)}</code>${node.cwd?`<small>工作目录 ${esc(node.cwd)}</small>`:''}</span>
  </div></td>
  <td class="mono">${node.pid}</td><td class="mono">${node.uid}</td>
  <td>${node.started_at?esc(new Date(node.started_at).toLocaleString('zh-CN')):'—'}</td></tr>`;
}
function processConnectionText(status) {
  if(processView.error)return '连接不可用';
  if(!status?.connected)return status?.reconnects?'正在重连':'等待连接';
  if(status.bootstrapped)return '监控已连接';
  return status.last_observed_at?'进程同步不完整':'正在同步进程';
}
function processStatusHint(status) {
  if(processView.error)return processView.error;
  if(!status)return '正在读取进程监控状态…';
  if(!status.connected){
    const detail=status.error||'正在连接 Tetragon。';
    return detail+(status.last_observed_at?' 当前显示上次成功采集的数据。':' 尚未成功采集进程信息。');
  }
  if(!status.bootstrapped)return [status.error,'进程缓存尚未同步，实时事件可能无法覆盖所有进程。'].filter(Boolean).join(' ');
  const alignment=status.alignment;
  if(alignment?.error)return '最近一次进程校准失败。'+alignment.error;
  const hint='实时观测容器进程，退出的进程会自动移出列表。';
  return alignment?hint+` 最近校准一致率 ${Number(alignment.aligned_percent).toLocaleString('zh-CN',{maximumFractionDigits:1})}%（估计值）`:hint;
}
function renderProcessStatus(groups) {
  const data=processView.data,status=data?.status;
  const ready=!!status?.connected&&status.bootstrapped;
  $('processConnection').textContent=processConnectionText(status);
  $('processConnection').dataset.state=processView.error?'error':ready?'connected':'pending';
  $('processStatusHint').textContent=processStatusHint(status);
  const observed=status?.last_observed_at;
  $('processContainerCount').textContent=observed?String(data.forest.containers.length):'—';
  $('processTotalCount').textContent=observed?groups.reduce((sum,g)=>sum+g.process_count,0).toLocaleString('zh-CN'):'—';
  const captured=$('processCaptured');
  captured.textContent=observed?new Date(observed).toLocaleTimeString('zh-CN'):'—';
  const latest=observed?'最近成功采集 '+new Date(observed).toLocaleString('zh-CN'):'尚未成功采集';
  captured.title=data?latest+' · 快照生成 '+new Date(data.forest.captured_at).toLocaleString('zh-CN'):'';
  return ready;
}
function renderProcessEmpty(ready) {
  $('processRetry').hidden=!!processView.data&&!processView.error;
  $('processEmptyTitle').textContent=processView.error?'暂时无法读取进程':processView.query?'没有匹配的进程':!ready?'正在等待进程监控':'暂未观测到活动进程';
  $('processEmptyHint').textContent=processView.error?'页面会自动重试，也可手动重新连接。':processView.query?'试试进程名称、PID、命令中的关键词、容器名称或 ID。':!ready?'监控连接并完成同步后，进程关系会自动显示。':'新进程出现后会自动更新；也可以开启“包含宿主机”查看主机进程。';
}
function renderProcesses() {
  const groups=processGroups(),ready=renderProcessStatus(groups);
  const filtered=groups.map(group=>({group,rows:processRows(group)})).filter(item=>item.rows.length);
  const selected=filtered.find(item=>item.group.id===processView.selected)||filtered[0];
  processView.selected=selected?.group.id||null;
  $('processWorkspace').hidden=!selected;
  $('processEmpty').hidden=!!selected;
  $('processGroupCount').textContent=String(filtered.length);
  updateProcessHTML('processContainers',filtered.map(processGroupButton).join(''));
  if(!selected){
    renderProcessEmpty(ready);
    updateProcessHTML('processTree','');
    return;
  }
  $('processTreeTitle').textContent=processGroupName(selected.group);
  $('processTreeID').textContent=selected.group.id==='@host'?'':selected.group.id;
  $('processTreeHint').textContent=processView.error||!processView.data.status.connected?'上次采集的数据 · 连接恢复后更新':!ready?'实时事件更新中 · 等待进程缓存同步':processView.query?'搜索结果保留父进程，方便追踪关系。':'按父子关系排列 · 点击箭头收起分支';
  const limit=500,rows=selected.rows.slice(0,limit);
  updateProcessHTML('processTree',rows.map(processRow).join(''));
  $('processTreeFoot').textContent=`显示 ${rows.length} 个进程${selected.rows.length>limit?`（共 ${selected.rows.length} 个，请搜索缩小范围）`:''} · 进程数据来自实时观测，不保证覆盖所有系统进程。`;
}
const active=()=>!!platform.user&&platform.page==='processes'&&!document.hidden;
function scheduleProcessPoll() {
  clearTimeout(processView.timer);
  if(active())processView.timer=setTimeout(loadProcesses,3000);
}
async function loadProcesses() {
  if(!active()||processView.controller)return;
  clearTimeout(processView.timer);
  const epoch=processView.epoch,controller=new AbortController();processView.controller=controller;
  processView.timeout=setTimeout(()=>controller.abort(),15000);
  $('processRefresh').disabled=true;$('processRetry').disabled=true;
  try{
    const result=await api('/api/process/forest'+(processView.host?'?host=1':''),{signal:controller.signal});
    if(epoch!==processView.epoch)return;
    if(!result.status||!result.forest||!Array.isArray(result.forest.containers))throw Error('进程监控返回了无效数据');
    processView.data=result;processView.error='';renderProcesses();
  }catch(error){if(epoch===processView.epoch){processView.error=error.name==='AbortError'?'读取进程超时，请重试':error.message;renderProcesses();}}
  finally{
    if(epoch===processView.epoch){
      clearTimeout(processView.timeout);
      processView.controller=null;
      $('processRefresh').disabled=false;
      $('processRetry').disabled=false;
      scheduleProcessPoll();
    }
  }
}
function stopProcessPoll() {
  clearTimeout(processView.timer);
  clearTimeout(processView.timeout);
  processView.epoch++;
  processView.controller?.abort();
  processView.controller=null;
  $('processRefresh').disabled=false;
  $('processRetry').disabled=false;
}
document.addEventListener('visibilitychange',()=>{
  if(document.hidden)stopProcessPoll();
  else if(active())loadProcesses();
});
window.ProcessUI={
  open(){renderProcesses();loadProcesses();},
  leave:stopProcessPoll,
  reset(){
    stopProcessPoll();
    Object.assign(processView,{data:null,error:'',selected:null,collapsed:new Set(),query:'',host:false,sort:'count-desc'});
    $('processSearch').value='';
    $('processHost').checked=false;
    $('processSort').value=processView.sort;
    for(const id of ['processTreeTitle','processTreeID','processTreeHint','processTreeFoot'])$(id).textContent='';
    renderProcesses();
  }
};
$('processRefresh').addEventListener('click',loadProcesses);
$('processRetry').addEventListener('click',loadProcesses);
$('processSearch').addEventListener('input',event=>{processView.query=event.target.value.trim();renderProcesses();});
$('processSort').addEventListener('change',event=>{processView.sort=event.target.value;renderProcesses();});
$('processHost').addEventListener('change',event=>{stopProcessPoll();processView.host=event.target.checked;processView.data=null;renderProcesses();loadProcesses();});
$('processExpand').addEventListener('click',()=>{processView.collapsed.clear();renderProcesses();});
$('processContainers').addEventListener('click',event=>{const button=event.target.closest('[data-process-group]');if(button){processView.selected=button.dataset.processGroup;renderProcesses();}});
$('processTree').addEventListener('click',event=>{const button=event.target.closest('[data-process-toggle]');if(button&&!button.disabled){const key=button.dataset.processToggle;if(processView.collapsed.has(key))processView.collapsed.delete(key);else processView.collapsed.add(key);renderProcesses();Array.from($('processTree').querySelectorAll('[data-process-toggle]')).find(el=>el.dataset.processToggle===key)?.focus({preventScroll:true});}});
})();
