'use strict';
(()=>{
  const $=id=>document.getElementById(id);
  const {esc}=DiskCapacity;
  const username=decodeURIComponent(location.pathname.split('/')[2]);
  const endpoint='/api/status/'+encodeURIComponent(username);
  const storageKey='alpha.member-session.'+username;
  const state={token:'',data:null,busy:false,epoch:0,timer:null,request:null,keysDirty:false,keysSaving:false,page:'',node:null,confirmed:null};
  const labels={unallocated:'尚无容器',pending:'等待分配',running:'正在分配',ready:'已分配容器',failed:'分配失败',deleting:'正在回收',deleted:'尚无容器'};
  function stored(value){try{if(value===undefined)return sessionStorage.getItem(storageKey)||'';if(value)sessionStorage.setItem(storageKey,value);else sessionStorage.removeItem(storageKey);}catch{}return '';}
  function controls(){
    document.querySelectorAll('[data-choice]').forEach(input=>{input.disabled=state.busy||input.dataset.unavailable==='true';});
    $('loginSubmit').disabled=state.busy;$('keysSubmit').disabled=state.busy;$('memberKeys').disabled=state.keysSaving;
    $('refreshStatus').disabled=state.busy;$('passwordSubmit').disabled=state.busy;
    document.querySelectorAll('[data-apply]').forEach(button=>{button.disabled=state.busy||button.dataset.available!=='true';});
  }
  function clearSession(message=''){
    state.epoch++;state.request?.abort();state.request=null;
    gpuUI.reset();diskUI.reset();state.page='';state.node=null;
    $('nodeOptions').replaceChildren();delete $('nodeOptions').markup;$('nodePicker').hidden=true;
    for(const view of views)view.hidden=true;
    for(const id of ['memberName','memberID','profileName','sshAccessState','sshGuideNote','checkedAt'])$(id).textContent='';
    $('loginPanel').append($('statusError'));
    for(const link of links)link.hash=link.dataset.page;
    for(const details of document.querySelectorAll('#statusContent details[open]'))details.open=false;
    clearTimeout(state.timer);
    state.token='';
    state.data=null;
    state.busy=false;
    state.applying=null;
    state.confirmed=null;
    stored('');
    state.keysDirty=false;
    state.keysSaving=false;
    $('keysForm').reset();
    $('keysError').textContent='';
    $('keysMessage').textContent='';
    $('keysSyncState').textContent='';
    $('loginPassword').value='';$('passwordForm').reset();$('passwordError').textContent='';$('loginPanel').hidden=false;$('statusContent').hidden=true;
    $('statusNodes').replaceChildren();$('sshConfig').textContent='';$('sshCommands').replaceChildren();$('controlStatusAddress').textContent='';$('memberIdentity').textContent='使用者 · '+username;
    $('statusError').textContent=message;$('statusMessage').textContent='';$('sshCopyStatus').textContent='';controls();
  }
  async function request(path,options={}){
    const controller=new AbortController();state.request=controller;
    try{
      const response=await fetch(path,{...options,cache:'no-store',credentials:'omit',signal:controller.signal,
        headers:{'Authorization':'Bearer '+state.token,...(options.body?{'Content-Type':'application/json'}:{})}});
      let value;try{value=await response.json();}catch{throw Error('服务返回的数据无效，请刷新重试');}
      if(!response.ok){const error=Error(value.error||'请求失败');error.status=response.status;throw error;}
      return value;
    }finally{if(state.request===controller)state.request=null;}
  }
  async function metrics(page,query,signal){
    const {epoch,node}=state;
    query.set('node_id',node);
    const options={signal,cache:'no-store',credentials:'omit',headers:{Authorization:'Bearer '+state.token}};
    const response=page==='gpu'?await fetch(endpoint+'/gpu?'+query,options):await fetch(endpoint+'/disk?'+query,options);
    if(response.ok)return response.json();
    const data=await response.json().catch(()=>null);
    const error=Object.assign(Error(data?.error||'用量查询失败'),{status:response.status});
    if(epoch===state.epoch&&!signal.aborted){
      if(response.status===401)clearSession(error.message);
      if(response.status===403&&state.page===page&&state.node===node){
        state.data.nodes.find(n=>n.node_id===node).metricsDenied=true;
        $('statusError').textContent=error.message;
        history.replaceState(null,'','#containers');
        render();
      }
    }
    throw error;
  }
  const gpuUI=GPUUI.create($('statusGPUView'),{
    active:()=>!!state.token&&state.page==='gpu'&&!!state.node&&!document.hidden,
    request:(path,{signal})=>metrics('gpu',new URLSearchParams(path.split('?')[1]),signal)
  });
  const diskUI=OnlineDisk.create($('statusDiskView'),{
    active:()=>!!state.token&&state.page==='disk'&&!!state.node&&!document.hidden,
    request:({action,...params},signal)=>{
      const query=new URLSearchParams(params);
      if(action==='usage')query.set('usage','1');
      return metrics('disk',query,signal);
    }
  });
  const links=Array.from($('memberNav').querySelectorAll('[data-page]'));
  const views=document.querySelectorAll('[data-view]');
  const monitors={gpu:gpuUI,disk:diskUI};
  const canMonitor=n=>!n.metricsDenied&&(n.allowed||n.containers.length>0);
  function renderPicker(nodes){
    $('nodePicker').hidden=!monitors[state.page];
    if($('nodePicker').hidden){$('nodeOptions').replaceChildren();return;}
    $('pickerTitle').textContent=nodes.length>1?'切换计算节点':'计算节点';
    const options=$('nodeOptions');
    const previous=document.activeElement?.dataset.switchNode;
    const buttons=nodes.map(n=>{
      const selected=n.node_id===state.node;
      return `<button type="button" data-switch-node="${esc(n.node_id)}" aria-pressed="${selected}" ${nodes.length===1?'disabled':''}>
        <span class="node-label">${esc(n.node_name)}</span>
        <span class="connection ${n.online?'':'offline'}">${n.online?'在线':'离线'}</span>
        <svg viewBox="0 0 20 20" aria-hidden="true"><path d="m4 10 4 4 8-8"/></svg>
      </button>`;
    }).join('');
    if(options.markup===buttons&&options.childElementCount===nodes.length)return;
    options.markup=buttons;
    options.innerHTML=buttons;
    if(previous)Array.from(options.children).find(el=>el.dataset.switchNode===previous)?.focus({preventScroll:true});
  }
  function selectedLink(nodes,name,id){
    for(const el of links)if(monitors[el.dataset.page])el.hidden=!nodes.length;
    const link=links.find(el=>el.dataset.page===name)||links[0];
    if(!monitors[link.dataset.page]||nodes.length&&(!id||nodes.some(n=>n.node_id===id)))return link;
    history.replaceState(null,'','#containers');
    return links[0];
  }
  function navigate(){
    if(!state.data)return;
    const [name,id]=location.hash.slice(1).split('/');
    const nodes=state.data.nodes.filter(canMonitor),link=selectedLink(nodes,name,id);
    const page=link.dataset.page,preferred=monitors[page]&&id ? id : state.node;
    const next=nodes.find(n=>n.node_id===preferred)||
      nodes.find(n=>n.online&&containers(n).length)||nodes.find(n=>n.online)||nodes[0];
    const node=next?.node_id||null,changed=page!==state.page;
    if(!changed&&node===state.node){renderPicker(nodes);return;}
    monitors[state.page]?.reset();
    state.page=page;state.node=node;
    for(const el of links){
      if(monitors[el.dataset.page])el.hash=el.dataset.page+(node?'/'+node:'');
      if(el===link)el.setAttribute('aria-current','page');
      else el.removeAttribute('aria-current');
    }
    for(const view of views)view.hidden=view.dataset.view!==page||!!monitors[page]&&!node;
    $('pageTitle').textContent=link.textContent;
    renderPicker(nodes);
    if(monitors[page]&&node)monitors[page].open();
    if(changed){
      window.scrollTo(0,0);
      $('pageTitle').focus({preventScroll:true});
    }
  }
  window.addEventListener('hashchange',navigate);
  $('memberNav').addEventListener('click',event=>{
    if(event.target.closest('[aria-current=page]'))window.scrollTo(0,0);
  });
  $('nodeOptions').addEventListener('click',event=>{
    const button=event.target.closest('[data-switch-node]');
    if(button&&button.dataset.switchNode!==state.node)location.hash=state.page+'/'+button.dataset.switchNode;
  });
  function reconcileInventory(nodes){
    const previous=new Map(state.data?.nodes.map(n=>[n.node_id,n.missingIDs]));
    for(const node of nodes){
      if(!node.online||node.connection_error){
        node.missingIDs=previous.get(node.node_id)||new Set();
        continue;
      }
      node.missingIDs=new Set(node.containers.filter(c=>c.managed&&c.state==='').map(c=>c.id));
      if(node.container_id&&!node.containers.some(c=>c.id===node.container_id))node.missingIDs.add(node.container_id);
      if(node.can_reselect&&node.target_id)node.missingIDs.add(node.target_id);
    }
  }
  const missingAssignment=node=>node.missingIDs.has(node.container_id||node.target_id);
  function containers(node){
    const rows=node.containers.filter(c=>!node.missingIDs.has(c.id));
    if(node.container_id&&!missingAssignment(node)&&!rows.some(c=>c.id===node.container_id))rows.unshift({id:node.container_id,name:node.name,state:'',managed:true});
    return rows;
  }
  function renderGuide(data){
    const control=data.control,access=data.access;
    $('controlStatusAddress').textContent=control.status_url?'我的总控入口 · '+control.status_url:'尚未分配分享节点，请联系管理员。';
    $('sshAccessState').textContent=access.key_state==='ready'?'当前公钥已同步到跳板。':'跳板公钥尚未就绪，请联系管理员。'+(access.error||'');
    const config=access.share_host?['Host alpha-jump','  HostName '+access.share_host,'  User alpha-jump','  Port '+access.share_ssh_port,'  # 自定义私钥路径时，取消下面两行注释并修改路径','  # IdentityFile ~/.ssh/id_ed25519','  # IdentitiesOnly yes']:[];
    const connections=[];
    for(const node of data.nodes){
      if(!access.share_host||!node.container_id||!node.port||node.state!=='ready'||missingAssignment(node))continue;
      const alias='alpha-'+username+'-'+node.node_id.slice(0,8);
      config.push('','Host '+alias,'  HostName '+node.internal_ip,'  User root','  Port '+node.port,'  # 自定义私钥路径时，取消下面两行注释并修改路径','  # IdentityFile ~/.ssh/id_ed25519','  # IdentitiesOnly yes','  ProxyJump alpha-jump');
      connections.push({node,alias});
    }
    $('copySSHConfig').disabled=!config.length;
    $('sshConfig').textContent=config.length?config.join('\n')+'\n':'尚未分配分享节点，请联系管理员。';
    $('sshCommands').innerHTML=connections.map(({node,alias})=>`<p>${esc(node.node_name)} · <code>ssh ${esc(alias)}</code>${node.online?'':' <span class="muted">（节点离线，恢复后连接）</span>'}</p>`).join('');
    $('sshGuideNote').textContent=connections.length?'配置已填好跳板地址、节点内网 IP 和容器端口。缺少端口时请联系管理员。':'尚无容器时先在“我的容器”中申请。已分配但缺少端口时请联系管理员。';
  }
  function containerChoices(node){
    const candidates=node.candidates||[];
    const option=(value,title,detail,claimed=false)=>`<label class="container-option"><input type="radio" name="container-${esc(node.node_id)}" data-choice="${esc(node.node_id)}" value="${esc(value)}" data-unavailable="${claimed||!node.online}" ${state.busy||claimed||!node.online?'disabled':''}><span class="option-content"><span class="option-title">${esc(title)}</span><span class="option-detail">${esc(detail)}</span></span>${claimed?'<span class="claimed-badge">已领养</span>':''}</label>`;
    return `<fieldset class="container-picker"><legend>选择容器</legend>
      ${option('create','新建一个','使用默认环境，创建专属容器')}
      <p class="candidate-heading">领养已有容器 · ${candidates.filter(c=>!c.claimed).length} 个可选</p>
      <p class="choice-hint">保留原数据和密码</p>
      <div class="candidate-list">${candidates.map(c=>option(c.id,c.name,`${c.id.slice(0,12)}${(c.claimed_by||c.owner)?' · '+(c.claimed_by||c.owner):''}`,c.claimed)).join('')||`<p class="choice-empty">${node.candidates_error?'暂时无法读取已有容器':'暂无已有容器，可以选择新建'}</p>`}</div>
    </fieldset>`;
  }
  function applyButton(n,applying){
    return `<button class="apply" data-apply="${esc(n.node_id)}" data-available="${n.online}" aria-label="${esc((n.state==='failed'?'重试':'申请')+' '+n.node_name+' 的容器')}" ${state.busy||!n.online?'disabled':''}>${applying?'正在分配…':!n.online?'节点离线':n.state==='failed'?'重试分配':'申请容器'}<span aria-hidden="true">${applying?'…':'→'}</span></button>`;
  }
  function applicationControls(n,expanded,applying,canApply){
    if(!n.allowed)return '';
    return `${n.can_reselect?`<details class="request-container" ${expanded?'open':''}>
            <summary>原领养目标已不在列表，重新选择</summary>
            <p class="node-note">节点会核对原容器和归属，确认已解除后才能改选。</p>
            ${containerChoices(n)}
            <button class="apply" data-apply="${esc(n.node_id)}" data-reselect="true" data-available="${n.online}">确认重选</button>
          </details>`:''}
          ${canApply&&!n.mode?`<details class="request-container" ${expanded?'open':''}>
            <summary>新建或领养容器</summary>${containerChoices(n)}${applyButton(n,applying)}
          </details>`:canApply?applyButton(n,applying):''}`;
  }
  function allocationLabel(n,applying,hasContainer){
    if(applying)return '正在分配';
    if(n.state==='ready'&&missingAssignment(n))return '原容器待核对';
    if(!hasContainer||n.state==='failed')return labels[n.state]||n.state;
    return !n.mode&&n.state==='unallocated'?'已有容器，待领养':'已分配容器';
  }
  function allocationPanel(n,expanded){
      const own=containers(n),hasContainer=own.length>0,missing=missingAssignment(n);
      const canApply=n.allowed&&['unallocated','failed','deleted'].includes(n.state);
      const applying=n.node_id===state.applying;
      return `<div class="allocation"><strong>${esc(allocationLabel(n,applying,hasContainer))}</strong>
          ${canApply&&n.mode?`<p class="node-note">原选择：${n.mode==='adopt'?'领养 · '+esc(n.target_id):'新建一个'}；重试将继续原分配。</p>`:''}
          ${!n.allowed?'<p class="node-note">此节点已撤销容器分配权限，已有容器和数据保留。</p>':''}
          ${n.candidates_error?`<p class="node-note">已有容器列表暂不可用：${esc(n.candidates_error)}</p>`:''}
          ${own.length?`<ul class="container-list">${own.map(c=>`<li><code>${esc(c.name||c.id)}</code><small>${esc(c.state||'已登记 · 运行状态待采集')}</small></li>`).join('')}</ul>`:''}
          ${missing&&!n.can_reselect?'<p class="node-note">上次读取的容器清单中未找到原容器。请联系管理员核对。</p>':''}
          ${n.port&&!missing?`<p class="node-note">SSH · root @ ${esc(n.internal_ip)} · 端口 ${esc(n.port)}</p>`:''}
          ${!hasContainer&&!n.online&&canApply?'<p class="node-note">节点恢复在线后可申请。</p>':''}
          ${['pending','running'].includes(n.state)?'<p class="node-note">申请处理中，状态会自动更新。</p>':''}
          ${n.error?`<p class="error">${esc(n.error)}</p>`:''}
          ${applicationControls(n,expanded,applying,canApply)}
        </div>`;
  }
  function render(){
    const data=state.data;
    $('memberName').textContent=$('profileName').textContent=data.username;
    $('memberID').textContent='成员 ID · '+data.member_id;
    if($('loginPanel').contains($('statusError')))$('pageHeader').after($('statusError'));
    $('loginPanel').hidden=true;$('statusContent').hidden=false;
    $('totalNodes').textContent=data.nodes.length;
    $('onlineNodes').textContent=data.nodes.filter(n=>n.online).length;
    $('allocatedNodes').textContent=data.nodes.filter(n=>containers(n).length>0).length;
    $('checkedAt').textContent='节点更新于 '+new Date(data.checked_at*1000).toLocaleTimeString('zh-CN',{hour12:false});
    renderGuide(data);
    navigate();
    if(!state.keysDirty)$('memberKeys').value=data.ssh_public_key;
    const keyLabels={pending:'等待下发',failed:'下发失败',ready:'已同步'};
    $('keysSyncState').textContent=['跳板 · '+(keyLabels[data.access.key_state]||'等待下发')+(data.access.error?' · '+data.access.error:''),...data.nodes.filter(n=>n.key_state).map(n=>n.node_name+' · '+(keyLabels[n.key_state]||n.key_state)+(n.key_error?' · '+n.key_error:''))].join('\n');
    renderNodes(data.nodes);
  }
  function renderNodes(nodes){
    const expanded=new Set(Array.from($('statusNodes').querySelectorAll('details[open]'),el=>el.closest('[data-node]').dataset.node));
    const active=document.activeElement;
    const focused={apply:active?.dataset?.apply,choice:active?.dataset?.choice,value:active?.value};
    const choices=new Map(Array.from(document.querySelectorAll('[data-choice]:checked')).map(el=>[el.dataset.choice,el.value]));
    $('statusNodes').innerHTML=nodes.map(n=>{
      return `<article class="node" data-node="${esc(n.node_id)}">
        <header class="node-top">
          <svg aria-hidden="true"><use href="#server"/></svg><h2>${esc(n.node_name)}</h2>
          <span class="connection ${n.online?'':'offline'}">${n.online?'在线':'离线'}</span>
          ${canMonitor(n)?`<div class="node-links">
            <a href="#gpu/${esc(n.node_id)}"><svg aria-hidden="true"><use href="#chip"/></svg>GPU 用量</a>
            <a href="#disk/${esc(n.node_id)}"><svg aria-hidden="true"><use href="#drive"/></svg>存储用量</a>
          </div>`:''}
        </header>
        <div class="node-body">
          <dl class="details">
            <div><dt>内网 IP</dt><dd>${esc(n.internal_ip||'未知')}</dd></div>
            <div><dt>主机</dt><dd>${esc(n.host||'未知')}</dd></div>
            <div><dt>节点容器总数</dt><dd>${n.online&&!n.connection_error?esc(n.container_count):'未知'}</dd></div>
            <div><dt>最近采集</dt><dd>${esc(n.observed_at?new Date(n.observed_at).toLocaleString('zh-CN'):'尚无采集记录')}</dd></div>
          </dl>
          ${allocationPanel(n,expanded.has(n.node_id))}
        </div>
        ${n.connection_error?`<p class="node-note">${esc(n.connection_error)}</p>`:''}
        </article>`;
    }).join('')||'<p class="empty">暂时没有节点，管理员添加后会在这里显示。</p>';
    for(const el of document.querySelectorAll('[data-choice]'))el.checked=el.value===choices.get(el.dataset.choice)&&el.dataset.unavailable!=='true';
    controls();
    if(focused.apply)Array.from(document.querySelectorAll('[data-apply]')).find(el=>el.dataset.apply===focused.apply)?.focus({preventScroll:true});
    if(focused.choice)Array.from(document.querySelectorAll('[data-choice]')).find(el=>el.dataset.choice===focused.choice&&el.value===focused.value)?.focus({preventScroll:true});
  }
  function schedule(){clearTimeout(state.timer);if(state.token&&!document.hidden)state.timer=setTimeout(()=>refresh(),10000);}
  function failed(error,checkIdentity=true){
    if(error.status===401||checkIdentity&&error.status===403){clearSession(error.message);return;}
    $('statusError').textContent=error.message+(state.data?'。当前显示上次查询结果。':'');
  }
  async function refresh(){
    if(state.busy||!state.token)return;
    const epoch=state.epoch;state.busy=true;controls();
    try{
      const data=await request(endpoint);
      if(epoch!==state.epoch)return;
      reconcileInventory(data.nodes);
      state.data=data;
      stored(state.token);
      $('loginPassword').value='';
      $('statusError').textContent='';
      if(state.confirmed&&!data.nodes.some(n=>n.node_id===state.confirmed&&n.state==='ready'&&!missingAssignment(n))){
        state.confirmed=null;
        $('statusMessage').textContent='';
      }
      render();
    }catch(error){if(epoch===state.epoch)failed(error);}
    finally{if(epoch===state.epoch){state.busy=false;controls();schedule();}}
  }
  async function apply(nodeID,reselect){
    if(state.busy)return;
    const node=state.data?.nodes.find(n=>n.node_id===nodeID);
    if(!node||!node.online)return;
    const selected=Array.from(document.querySelectorAll('[data-choice]:checked')).find(el=>el.dataset.choice===nodeID)?.value;
    if((reselect||!node.mode)&&!selected){$('statusError').textContent='请先选择领养已有容器或新建一个';return;}
    const retry=node.mode&&!reselect;
    const mode=retry?node.mode:selected==='create'?'create':'adopt';
    const container_id=retry?node.target_id:mode==='adopt'?selected:'';
    const choice={node_id:nodeID,mode,container_id};
    if(reselect){
      choice.previous_target_id=node.target_id;
      choice.previous_state=node.state;
    }
    const epoch=state.epoch;state.busy=true;state.applying=nodeID;clearTimeout(state.timer);
    $('statusError').textContent='';$('statusMessage').textContent='正在为 '+node.node_name+' 分配容器…';render();
    try{
      const result=await request(endpoint+'/containers',{method:'POST',body:JSON.stringify(choice)});
      if(epoch!==state.epoch)return;
      const allocation=result.nodes.find(n=>n.node_id===nodeID);
      if(!allocation||allocation.state!=='ready')throw Error('容器尚未就绪，请刷新查看申请结果');
      Object.assign(node,allocation,{can_reselect:false});
      node.missingIDs.delete(allocation.container_id);
      state.confirmed=nodeID;
      $('statusMessage').textContent=node.node_name+' 分配成功 · '+allocation.name;
    }catch(error){
      if(epoch!==state.epoch)return;
      $('statusMessage').textContent='';failed(error,false);
      if(state.data&&!reselect){node.state='failed';node.error=error.message;}
    }finally{
      if(epoch===state.epoch){state.busy=false;state.applying=null;if(state.data)render();else controls();schedule();}
    }
  }
  $('loginForm').addEventListener('submit',async event=>{
    event.preventDefault();if(state.busy)return;
    const epoch=state.epoch;state.busy=true;controls();
    try{
      const value=await request(endpoint+'/login',{method:'POST',body:JSON.stringify({password:$('loginPassword').value})});
      if(epoch!==state.epoch)return;
      state.token=value.session_token;stored(state.token);$('loginPassword').value='';
    }catch(error){if(epoch===state.epoch)failed(error);}
    finally{if(epoch===state.epoch){state.busy=false;controls();if(state.token)refresh();}}
  });
  $('memberKeys').addEventListener('input',()=>{state.keysDirty=true;$('keysMessage').textContent='';});
  $('keysForm').addEventListener('submit',async event=>{
    event.preventDefault();if(state.busy)return;
    const epoch=state.epoch;
    state.busy=true;
    state.keysSaving=true;
    clearTimeout(state.timer);
    controls();
    $('keysError').textContent='';
    $('keysMessage').textContent='';
    try{
      await request(endpoint+'/keys',{method:'POST',body:JSON.stringify({ssh_public_key:$('memberKeys').value})});
      if(epoch===state.epoch){state.keysDirty=false;$('keysMessage').textContent='公钥已保存，已提交自动下发。下方显示同步结果；失败后处理节点问题并再次保存即可重试。';}
    }catch(error){if(epoch===state.epoch){if(error.status===401||error.status===403)clearSession(error.message);else $('keysError').textContent=error.message;}}
    finally{if(epoch===state.epoch){state.busy=false;state.keysSaving=false;controls();refresh();}}
  });
  $('passwordForm').addEventListener('submit',async event=>{
    event.preventDefault();if(state.busy)return;
    if($('newMemberPassword').value!==$('confirmMemberPassword').value){$('passwordError').textContent='两次输入的密码不一致。';return;}
    const epoch=state.epoch;state.busy=true;clearTimeout(state.timer);controls();$('passwordError').textContent='';
    try{
      await request(endpoint+'/password',{method:'POST',body:JSON.stringify({current_password:$('currentPassword').value,password:$('newMemberPassword').value})});
      if(epoch===state.epoch){clearSession('密码已修改，请使用新密码登录。');$('loginPassword').focus();}
    }catch(error){if(epoch===state.epoch){if(error.status===401)clearSession(error.message);else $('passwordError').textContent=error.message;}}
    finally{if(epoch===state.epoch){state.busy=false;controls();schedule();}}
  });
  $('refreshStatus').addEventListener('click',()=>refresh());
  $('copySSHConfig').addEventListener('click',async()=>{
    const epoch=state.epoch;
    try{await AlphaClipboard.writeText($('sshConfig').textContent);if(epoch===state.epoch)$('sshCopyStatus').textContent='SSH 配置已复制，请追加保存到本机 ~/.ssh/config；仅使用自定义私钥路径时需要修改注释项。';}
    catch{if(epoch===state.epoch)$('sshCopyStatus').textContent='请手动复制上方 SSH 配置。';}
  });
  $('logout').addEventListener('click',()=>{
    const token=state.token;clearSession();$('loginPassword').focus();
    fetch(endpoint+'/logout',{method:'POST',credentials:'omit',headers:{Authorization:'Bearer '+token}}).catch(()=>{});
  });
  $('statusNodes').addEventListener('click',event=>{const button=event.target.closest('[data-apply]');if(button&&!button.disabled)apply(button.dataset.apply,button.dataset.reselect==='true');});
  document.addEventListener('visibilitychange',()=>{if(document.hidden){clearTimeout(state.timer);gpuUI.close();diskUI.pause();}else{refresh();if(state.page==='gpu')gpuUI.open();if(state.page==='disk')diskUI.resume();}});
  window.addEventListener('pagehide',()=>{state.epoch++;clearTimeout(state.timer);gpuUI.close();diskUI.reset();state.request?.abort();});
  window.addEventListener('pageshow',event=>{if(event.persisted){state.busy=false;state.applying=null;refresh();monitors[state.page]?.open();}});
  $('memberIdentity').textContent='使用者 · '+username;
  state.token=stored();if(state.token)refresh();
})();
