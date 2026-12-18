'use strict';
// Explicit reload replaces the list. A poll refreshes its head only.
// Appending an older page and refreshing the head may finish in either order.
let historyEpoch=0, historyHead=0, historyTail=0;
function resetHistory() {
  historyEpoch++;
  platform.deleteTarget=null;
  platform.deleting=false;
  platform.history=[];
  platform.historyExhausted=false;
}
function removeHistory(ids) {
  platform.history=platform.history.filter(row=>!ids.has(row.id));
}
async function refreshHistory() {
  const first=platform.recent[0], shown=platform.history[0];
  if(!shown && !platform.historyExhausted)return;
  if(first?.id===shown?.id && first?.status===shown?.status && first?.snapshot_revision===shown?.snapshot_revision)return;
  await loadHistory('poll');
}
async function loadHistory(mode='reset') {
  if(mode==='reset')historyEpoch++;
  const generation=platform.generation, epoch=historyEpoch;
  const last=mode==='more' && platform.history.at(-1);
  const request=last?++historyTail:++historyHead;
  const {jobs}=await api(last?`/api/jobs?before=${last.created_at}`:'/api/jobs');
  if(generation!==platform.generation || epoch!==historyEpoch || request!==(last?historyTail:historyHead))return;
  const visible=jobs.filter(row=>!platform.deletedIDs.has(row.id));
  if(last) {
    const known=new Set(platform.history.map(row=>row.id));
    platform.history.push(...visible.filter(row=>!known.has(row.id)));
    platform.historyExhausted=jobs.length<50;
  } else if(mode==='poll' && jobs.length===50) {
    const head=new Set(jobs.map(row=>row.id)), boundary=jobs.at(-1).created_at;
    const tail=platform.history.filter(row=>row.created_at<=boundary && !head.has(row.id));
    if(!tail.length)platform.historyExhausted=false;
    platform.history=visible.concat(tail);
  } else {
    platform.history=visible;
    platform.historyExhausted=jobs.length<50;
  }
  renderHistory();
}
function renderHistory() {
  $('jobsBody').innerHTML=platform.history.map(j=>`<tr class="${j.id===platform.loaded?'history-selected':''}">
      <td>${esc(dateTime(j.created_at))}<span class="sub">${esc(j.created_by)} · ${esc(triggerNames[j.trigger]||j.trigger)} · ${esc(j.id.slice(0,8))}${j.snapshot_revision ? ` · 明细版本 ${j.snapshot_revision}` : ''}</span></td>
      <td>
      <span class="pill status-${esc(j.status)}">${esc(statusNames[j.status]||j.status)}</span>${j.warnings?`<span class="sub">${j.warnings} 条扫描提示</span>`:''}</td>
      <td class="amount">${fmt(j.allocated)}</td>
      <td>${j.status==='completed'?`<button data-open-job="${esc(j.id)}">查看结果</button> `:''}<button data-job-detail="${esc(j.id)}">详情</button>${platform.user && platform.user.role==='admin'?` <button class="danger" data-delete-job="${esc(j.id)}" ${['queued','running','cancelling'].includes(j.status)?'disabled title="扫描结束后可删除"':''}>删除</button>`:''}</td></tr>`).join('') ||
    '<tr><td colspan="4" class="empty">还没有扫描记录。任务开始后会自动保存在这里。</td></tr>';
  $('moreHistory').hidden=platform.historyExhausted || !platform.history.length;
}
function openDeleteJob(id) {
  if(!platform.user || platform.user.role!=='admin' || platform.deleting)return;
  const job=platform.history.find(j=>j.id===id);
  if(!job || ['queued','running','cancelling'].includes(job.status))return;
  platform.deleteTarget=id;
  $('deleteJobSummary').textContent=`${dateTime(job.created_at)} · ${statusNames[job.status] || job.status} · ${id.slice(0,8)}`;
  $('deleteJobHint').textContent='将永久删除该记录、关联的目录扫描任务及结果文件，无法恢复。';
  $('deleteJobError').textContent='';$('confirmDeleteJob').disabled=false;
  $('deleteJobDialog').showModal();
}
async function deleteJob() {
  if(!platform.user || platform.user.role!=='admin' || !platform.deleteTarget || platform.deleting)return;
  const id=platform.deleteTarget,generation=platform.generation;
  platform.deleting=true;$('confirmDeleteJob').disabled=true;$('deleteJobError').textContent='';
  try {
    const result=await api(`/api/jobs/${encodeURIComponent(id)}`,{method:'DELETE'});
    if(generation!==platform.generation)return;
    const deleted=new Set(result.deleted_ids);
    discardRecords(deleted);
    $('jobDetails').hidden=true;$('jobDetails').innerHTML='';
    $('deleteJobDialog').close();platform.deleteTarget=null;controls();
    const note=result.cleanup_pending?'记录已删除，但部分结果文件清理失败，请检查服务日志。':`已删除 ${deleted.size} 条扫描记录。`;
    try{await syncState();message(note);}catch(error){message(note+' 刷新失败：'+error.message);}
  } catch(error) {
    if(generation===platform.generation)$('deleteJobError').textContent=error.message;
  } finally {
    if(generation===platform.generation){platform.deleting=false;$('confirmDeleteJob').disabled=false;}
  }
}
$('confirmDeleteJob').addEventListener('click',deleteJob);
$('closeDeleteJob').addEventListener('click',()=>{if(!platform.deleting){$('deleteJobDialog').close();platform.deleteTarget=null;}});
$('deleteJobDialog').addEventListener('cancel',e=>{if(platform.deleting)e.preventDefault();else platform.deleteTarget=null;});
async function jobDetails(id) {
  const generation=platform.generation;
  const j=await api(`/api/jobs/${encodeURIComponent(id)}`);
  if(generation!==platform.generation || platform.deletedIDs.has(id))return;
  $('jobDetails').hidden=false;$('jobDetails').innerHTML=`<h2>任务 ${esc(j.id.slice(0,8))} · ${esc(statusNames[j.status])}</h2><p>开始：${esc(dateTime(j.started_at))} / 结束：${esc(dateTime(j.finished_at))}</p>${j.error?`<p class="error-text">${esc(j.error)}</p>`:''}<h3>任务创建时的配置</h3><pre>${esc(JSON.stringify(j.config,null,2))}</pre><h3>最后进度</h3><pre>${esc(JSON.stringify(j.progress,null,2))}</pre>`;
}
$('reloadHistory').addEventListener('click',()=>act(()=>loadHistory(),$('reloadHistory')));
$('moreHistory').addEventListener('click',()=>act(()=>loadHistory('more'),$('moreHistory')));
