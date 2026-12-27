'use strict';
// Shared filesystem capacity presentation for control and member views.
const DiskCapacity = (() => {
  const esc = value => String(value == null ? '' : value).replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
  const fmt = value => {
    if (value == null || !Number.isFinite(value)) return '未知';
    const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'];
    let n = value, i = 0;
    while (n >= 1024 && i < units.length-1) { n /= 1024; i++; }
    return `${n.toLocaleString('zh-CN', {maximumFractionDigits:i ? 2 : 0})} ${units[i]}`;
  };
  const virtualFilesystemTypes = new Set('proc sysfs devtmpfs devpts tmpfs cgroup cgroup2 securityfs debugfs tracefs pstore mqueue hugetlbfs configfs fusectl autofs binfmt_misc rpc_pipefs nsfs overlay squashfs'.split(' '));
  const filesystems = filesystems => filesystems.filter(d => d.mount==='/' || !virtualFilesystemTypes.has(d.fs));
  const percent = (value,total) => Number.isFinite(value) && total > 0 ? Math.max(0,Math.min(100,value/total*100)) : 0;
  const roundedPercent = (value,total) => Math.round(value*1000/total)/10;
  function percentLabel(value,total,fixed=false){
    if(!Number.isFinite(value)||!Number.isFinite(total)||total<=0)return '—';
    if(value>0&&value/total<.001)return '<0.1%';
    const rounded=roundedPercent(value,total);
    if(rounded===100&&value!==total)return value<total?'>99.9%':'>100%';
    return (fixed?rounded.toFixed(1):rounded)+'%';
  }
  function reserve(d){
    return [d.total,d.used,d.available].every(Number.isFinite)?Math.max(0,d.total-d.used-d.available):0;
  }
  function pressure(d){
    // The meter's warning uses the same tenth of a percent as its label.
    const used=d.total>0?roundedPercent(d.used,d.total):0;
    return used>=90?'high':used>=80?'elevated':'normal';
  }
  function cards(disks){
    return disks.map(d=>{
      const used=percent(d.used,d.total),reserved=reserve(d);
      return `<article class="volume" data-pressure="${pressure(d)}">
        <div><strong>${esc(d.mount)}</strong> <small>${esc(d.fs)}</small><b>${percentLabel(d.used,d.total)} 已用</b></div>
        <div class="volume-bar" role="meter" aria-label="${esc(d.mount)} 已用" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${used.toFixed(1)}">
          <i style="width:${used}%"></i><i style="width:${percent(reserved,d.total)}%"></i>
        </div>
        <div><span>已用 ${fmt(d.used)} / ${fmt(d.total)}</span>${reserved?'<span>保留 '+fmt(reserved)+'</span>':''}<b>可用 ${fmt(d.available)}</b></div>
      </article>`;
    }).join('')||'<p>暂时无法读取分区容量</p>';
  }
  return {esc,fmt,filesystems,cards,pressure,reserve,percent,percentLabel,roundedPercent};
})();
