'use strict';
function resetScanSettings() {
  platform.config=null;
  updateScanSchedule(null);
}
function updateScanSchedule(state) {
  platform.interval=state?.interval_minutes ?? 0;
  platform.schedule=state;
}
function scanScheduleLabel(interval) {
  const s=platform.schedule;
  if(s?.schedule_mode==='calendar')return `时间计划 · ${s.schedule_times.join('、')} · ${s.schedule_timezone}`;
  if(s?.schedule_mode==='off')return '手动扫描';
  return interval?`定时扫描 · ${interval} 分钟`:'手动扫描';
}
async function loadSettings() {
  const generation=platform.generation;
  const result=await api('/api/settings');if(generation!==platform.generation)return;platform.config=result;
  const c=result.value;
  $('cfgRoots').value=c.root.join('\n');$('cfgExcludes').value=c.exclude.join('\n');$('cfgDocker').checked=!c.no_docker;
  $('cfgScanBackend').value=c.scan_backend;$('cfgDockerRoot').checked=c.include_docker_root;$('cfgDepth').value=c.max_depth;$('cfgNodes').value=c.max_nodes;
  $('cfgScanMode').value=c.scan_mode;
  $('cfgTimeout').value=c.docker_timeout;$('cfgOwnerLabel').value=c.owner_label;$('cfgInterval').value=c.interval_minutes;
  $('cfgScheduleMode').value=c.schedule_mode;$('cfgRetainRecords').value=c.retain_records;
  $('cfgScheduleTimes').value=c.schedule_times.join('\n');$('cfgScheduleTimezone').value=c.schedule_timezone;
  for(let day=0;day<7;day++)$('cfgWeekday'+day).checked=c.schedule_weekdays.includes(day);
  scanScheduleControls();
  $('settingsStatus').textContent=`已保存配置 · 版本 ${result.revision}`;
}
function scanScheduleControls(){
  const mode=$('cfgScheduleMode').value;
  $('cfgIntervalFields').hidden=mode!=='interval';$('cfgInterval').disabled=mode!=='interval';
  $('cfgCalendarFields').hidden=mode!=='calendar';$('cfgScheduleTimezone').disabled=mode!=='calendar';
}
$('cfgScheduleMode').addEventListener('change',scanScheduleControls);
$('reloadSettings').addEventListener('click',()=>act(()=>loadSettings(),$('reloadSettings')));
$('settingsForm').addEventListener('submit',e=>{e.preventDefault();act(async()=>{
  if(!platform.config)throw Error('请先载入扫描配置');
  const lines=id=>$(id).value.split('\n').map(x=>x.trim()).filter(Boolean);
  const value={
    scan_backend:$('cfgScanBackend').value,
    scan_mode:$('cfgScanMode').value,
    root:lines('cfgRoots'),
    exclude:lines('cfgExcludes'),
    no_docker:!$('cfgDocker').checked,
    include_docker_root:$('cfgDockerRoot').checked,
    max_depth:Number($('cfgDepth').value),
    max_nodes:Number($('cfgNodes').value),
    docker_timeout:Number($('cfgTimeout').value),
    owner_label:$('cfgOwnerLabel').value.trim(),
    interval_minutes:Number($('cfgInterval').value),
    schedule_mode:$('cfgScheduleMode').value,
    schedule_times:lines('cfgScheduleTimes'),
    schedule_weekdays:[0,1,2,3,4,5,6].filter(day=>$('cfgWeekday'+day).checked),
    schedule_timezone:$('cfgScheduleTimezone').value.trim(),
    retain_records:Number($('cfgRetainRecords').value)
  };
  const generation=platform.generation;
  const result=await api('/api/settings',{method:'PUT',body:JSON.stringify({value,revision:platform.config.revision})});
  if(generation!==platform.generation)return;platform.config=result;
  $('settingsStatus').textContent=`保存成功 · 版本 ${platform.config.revision}`;message('扫描配置已保存，将应用于下一次任务。');await syncState();
},$('saveSettings'));});
