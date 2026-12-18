'use strict';
function pageModules() {
  return {
    settings:window.SettingsUI, 'update-settings':window.UpdatesUI, mihomo:window.MihomoUI,
    interconnect:window.InterconnectUI, processes:window.ProcessUI, gpus:window.GPUUI,
    containers:window.ContainersUI, services:window.ServicesUI, members:window.MembersUI,
    bastion:window.BastionUI, cluster:window.ClusterUI
  };
}
const headings={
    interconnect:['CLUSTER / NETWORK','容器互联','管理容器的专用 IPv4 地址和访问规则。'],
    services:['NODE / SERVICES','节点服务','启停服务，设置采集参数和容器挂载。'],
    mihomo:['CLUSTER / PROXY','代理管理','配置订阅、模板和各节点的代理出口。'],
    gpus:['GPU / MONITORING','GPU 管理','查看 GPU 状态、进程归属和最近 72 小时的使用记录。'],
    'update-settings':['SYSTEM / UPDATES','更新设置','选择更新目标，查看版本和安装结果。'],
    bastion:['CLUSTER / SHARE NODES','分享节点管理','查看成员的分享邀请和公钥状态。'],
    cluster:['CLUSTER OVERVIEW','集群总控','选择节点查看资源和运行状态。'],
    allocations:['CLUSTER / USER CONTAINERS','使用者容器','按使用者查看各节点的容器归属与数量。'],
    members:['CLUSTER / MEMBERS','集群使用者','管理注册表、邀请码和节点权限。'],
    containers:['CONTAINER MANAGEMENT','容器管理','创建、启停容器，查看 SSH 连接信息。'],
    dashboard:['WORKSPACE OVERVIEW','总面板','查看当前节点的资源和运行状态。'],
    overview:['STORAGE / SPACE USAGE','空间用量','查看分区、目录和容器的磁盘占用。'],
    history:['STORAGE / SCAN HISTORY','扫描记录','查看过去的磁盘用量。'],
    'scan-settings':['STORAGE / CONFIGURATION','扫描配置','设置扫描目录、时间和记录保留数量。'],
    processes:['PROCESS MANAGEMENT','进程管理','查看进程树和所属容器。'],
    settings:['WORKSPACE / SETTINGS','设置','管理工作台账号和权限。']
  };
function showPage(page,navigate=true) {
  if(!platform.user || !Object.hasOwn(headings,page))return;
  if(['services','scan-settings','update-settings','mihomo','bastion','interconnect','members'].includes(page) && platform.user.role!=='admin')return;
  const central=['cluster','allocations','bastion','interconnect','members','update-settings','mihomo','settings'].includes(page);
  if(platform.nodeID&&central){window.location.href='/#'+page;return;}
  if(!platform.nodeID&&!central)return;
  const changed=platform.page!==page;
  platform.page=page;
  if(page!=='overview')stopDirectorySync();
  $('console').dataset.page=page;
  const storage=['overview','history','scan-settings'].includes(page);
  $('pageEyebrow').textContent=headings[page][0];$('pageTitle').textContent=headings[page][1];
  $('pageDescription').textContent=headings[page][2];$('moduleCrumb').textContent=storage?'存储':headings[page][1];
  document.title=`project alpha · ${headings[page][1]}`;
  document.querySelectorAll('.platform-page').forEach(el=>el.hidden=el.id!==`page-${page}`);
  document.querySelectorAll('.platform-nav [data-page]').forEach(el=>{const active=el.dataset.page===(storage?'overview':page);el.classList.toggle('active',active);el.setAttribute('aria-current',active?'page':'false');});
  document.querySelectorAll('#storageNav [data-page]').forEach(el=>el.setAttribute('aria-current',el.dataset.page===page?'page':'false'));

  $('storageNav').hidden=!storage;$('storageMonitor').hidden=!['overview','history'].includes(page);
  $('scanActions').hidden=!['overview','history'].includes(page);$('hostInfo').hidden=!storage;$('dashboardRefresh').hidden=page!=='dashboard';
  if(navigate && changed){window.history?.pushState(null,'',`#${page}`);window.scrollTo?.({top:0,behavior:'instant'});$(page==='cluster'?'clusterTitle':page==='interconnect'?'linkTitle':'pageTitle').focus?.({preventScroll:true});}
  if(changed && ['overview','dashboard','history'].includes(page) && platform.poll)syncState().catch(e=>{if(platform.user)message(e.message);});
  if(page==='history' && changed)loadHistory().catch(e=>message(e.message));
  if(page==='scan-settings' && !platform.config) loadSettings().catch(e=>message(e.message));
  activatePage(page);
}
function activatePage(page) {
  const modules=pageModules();
  for(const [name,module] of Object.entries(modules)) {
    if(name===page)module?.open?.();
    else if(module?.leave)module.leave();
    else if(name==='gpus'||name==='processes')module?.close?.();
  }
  if(page==='dashboard')window.DashboardUI?.render();
  if(['cluster','allocations'].includes(page))window.ClusterUI?.refresh();
}
window.addEventListener('popstate',()=>showPage(window.location.hash.slice(1)||(!platform.nodeID?'cluster':'dashboard'),false));
