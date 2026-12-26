'use strict';
const Usage = (() => {
  const {esc,fmt,percent,percentLabel}=DiskCapacity;
  const palette=['#b94f2e','#566e4f','#d6a35c','#596767','#899671','#985c49','#c5c0b2'];
  const time=at=>at?new Date(at*1000).toLocaleTimeString('zh-CN',{hour12:false}):'—';
  function segments(usage) {
    const items=usage.entries.filter(e=>e.allocated>0).sort((a,b)=>b.allocated-a.allocated).slice(0,6);
    const rest=usage.allocated-items.reduce((n,e)=>n+e.allocated,0);
    if(rest>0)items.push({name:'其他及目录自身',allocated:rest,kind:'other'});
    return items;
  }
  const amount=row=>(row.gaps?'≈ ':row.pending||row.errors?'≥ ':'')+fmt(row.allocated);
  function text(el,value){
    if(el.textContent!==value)el.textContent=value;
  }
  function identity(row){
    if(row.pick==='more')return 'more';
    return JSON.stringify([row.kind,row.name,row.container,row.source,row.pick!=null]);
  }
  // A different rank is still the same item. Keep its bar and focus across samples.
  function sync(parent,items,create,update,keyOf=identity){
    const old=Array.from(parent.children);
    const nodes=items.map((item,i)=>{
      const key=keyOf(item,i),at=old.findIndex(el=>el.usageKey===key);
      const el=at<0?create(item):old.splice(at,1)[0];
      el.usageKey=key;
      update(el,item,i);
      return el;
    });
    old.forEach(el=>el.remove());
    nodes.forEach((el,i)=>{
      const before=parent.children[i]||null;
      if(el===before)return;
      const focused=el===document.activeElement;
      parent.insertBefore(el,before);
      if(focused)el.focus({preventScroll:true});
    });
  }
  function action(el,item){
    if(item.kind==='directory')el.dataset.dir=item.name;
    else delete el.dataset.dir;
    if(item.pick!=null)el.dataset.pick=item.pick;
    else delete el.dataset.pick;
  }
  function legend(item){
    const key=document.createElement(item.kind==='directory'||item.pick!=null?'button':'div');
    key.className='usage-key';
    if(key.tagName==='DIV')key.tabIndex=0;
    key.innerHTML='<i></i><span></span><strong></strong><small></small>';
    return key;
  }
  function arc(){
    const el=document.createElementNS('http://www.w3.org/2000/svg','circle');
    el.setAttribute('cx',60);
    el.setAttribute('cy',60);
    el.setAttribute('r',50);
    el.setAttribute('pathLength',100);
    return el;
  }
  function chart(usage){
    const total=usage.allocated;
    let offset=0;
    return (usage.items||segments(usage)).map((item,i)=>{
      const width=percent(item.allocated,total);
      const row={...item,offset,width,color:item.color||palette[i%palette.length],share:percentLabel(item.allocated,total)};
      offset+=width;
      return row;
    });
  }
  function sources(figure,items){
    const ring=figure.querySelector('.usage-ring');
    const bits=[];
    items.forEach((group,i)=>{
      let offset=group.offset;
      group.sources?.forEach((row,j)=>{
        if(row.allocated<=0)return;
        const width=group.width*row.allocated/group.allocated;
        bits.push({row,i,j,group,width,offset});
        offset+=width;
      });
    });
    ring.classList.toggle('usage-orbits',bits.length>0);
    sync(ring.querySelector('.usage-branches'),bits,arc,(el,{row,i,j,group,width,offset})=>{
      el.dataset.branch=i;
      el.dataset.sourceIndex=j;
      el.dataset.name=row.name;
      el.dataset.amount=amount(row);
      el.dataset.share='组内 '+percentLabel(row.allocated,group.allocated);
      action(el,group);
      el.setAttribute('r','48');
      el.setAttribute('stroke',`color-mix(in srgb,${group.color} ${74-j%3*14}%,#f6f5f1)`);
      el.setAttribute('stroke-dasharray',Math.max(0,width-Math.min(.18,width*.1))+' 100');
      el.setAttribute('stroke-dashoffset',-offset);
    },b=>JSON.stringify([identity(b.group),identity(b.row)]));
    return bits.length>0;
  }
  function drawChart(figure,usage){
    const items=chart(usage);
    if(!figure.querySelector('.usage-ring')){
      figure.innerHTML=`<div class="usage-ring"><svg viewBox="0 0 120 120" aria-hidden="true" fill="none" stroke-width="13">
        <circle class="usage-track" cx="60" cy="60" r="50" stroke="#e8e6dd"/>
        <g class="usage-arcs"></g>
        <circle class="usage-seam" cx="60" cy="60" r="41" />
        <g class="usage-branches"></g>
        <circle class="usage-ticks" cx="60" cy="60" r="58" pathLength="100" />
        <circle class="usage-ticks major" cx="60" cy="60" r="58.3" pathLength="100" /></svg>
        <div class="usage-total"><small></small><strong></strong></div>
        <div class="usage-focus" aria-hidden="true"><small></small><strong></strong><span></span></div></div>
        <div class="usage-keys"></div><span class="usage-empty"></span>
        <span class="usage-spoken" role="status"></span>
        <svg class="usage-guide" aria-hidden="true"><path/><circle r="3.5"/></svg>`;
    }
    const caption=usage.caption||(usage.gaps?'最近统计':usage.pending||usage.errors?'已索引占用':'目录占用');
    text(figure.querySelector('.usage-total small'),caption);
    text(figure.querySelector('.usage-total strong'),usage.items?amount(usage):fmt(usage.allocated));
    const keys=figure.querySelector('.usage-keys');
    keys.hidden=!items.length;
    const empty=figure.querySelector('.usage-empty');
    empty.hidden=!!items.length;
    if(!items.length)text(empty,usage.items?'暂无归属记录':'目录为空');
    // Balance the first and last rows around the far side of the ring.
    const slices=figure.querySelector('.usage-arcs');
    const balance=items.length?items[0].width-items.at(-1).width:0;
    slices.style.transform=`rotate(${180-balance*1.8}deg)`;
    figure.querySelector('.usage-branches').style.transform=slices.style.transform;
    const branch=figure.querySelector('[data-branch].linked');
    const hasSources=sources(figure,items);
    sync(slices,items,arc,(el,item,i)=>{
      el.dataset.arc=i;
      el.setAttribute('r',hasSources?41:50);
      el.classList.remove('linked');
      action(el,item);
      el.setAttribute('stroke',item.color);
      el.setAttribute('stroke-dasharray',item.width+' 100');
      el.setAttribute('stroke-dashoffset',-item.offset);
    },(_,i)=>i);
    sync(keys,items,legend,(key,item,i)=>{
      key.dataset.item=i;
      action(key,item);
      key.style.setProperty('--key',item.color);
      key.style.setProperty('--share',item.width+'%');
      text(key.querySelector('span'),item.name+(item.kind==='directory'?' /':''));
      text(key.querySelector('strong'),amount(item));
      text(key.querySelector('small'),item.share);
    });
    const active=keys.querySelector('.linked');
    const same=branch&&figure.contains(branch)&&branch.dataset.branch===active?.dataset.item;
    if(!same)branch?.classList.remove('linked');
    if(active)showFocus(figure,active,same?branch:null);
    else{
      figure.querySelector('.usage-guide').classList.remove('active');
      text(figure.querySelector('.usage-spoken'),'');
    }
  }
  // Work in ring-centred coordinates, with positive x towards the legend.
  function guidePath(angle,r,x,y,stacked){
    const side=angle<0?-1:1,a=Math.abs(angle);
    const dot=r*.93,outer=r+12;
    const start=[dot*Math.cos(a),side*dot*Math.sin(a)];
    const endY=stacked?Math.min(y-13,r+34):y;
    const bx=stacked?x:x-(x-outer)*.53;
    const by=stacked?Math.max(r*.2,side*outer*Math.sin(Math.min(a,Math.PI/2))):y;
    const tangent=Math.atan2(side*by,bx)+Math.acos(Math.min(1,outer/Math.hypot(bx,by)));
    const b=Math.min(a,tangent),px=outer*Math.cos(b),py=side*outer*Math.sin(b);
    let path='M'+start;
    // The far side joins the outgoing curve tangentially, without an elbow.
    if(a>b){
      const k=4/3*outer*Math.tan((a-b)/4);
      const reach=k+.2*Math.hypot(bx-px,by-py);
      const out=[outer*Math.cos(a)+reach*Math.sin(a),side*(outer*Math.sin(a)-reach*Math.cos(a))];
      const join=[px+(bx-px)*.24-k*Math.sin(b),py+(by-py)*.24+side*k*Math.cos(b)];
      path+=` C${out} ${join} ${(px+bx)/2},${(py+by)/2}`;
    }
    const pull=a>b ? .76 : .34;
    path+=` C${px+(bx-px)*pull},${py+(by-py)*pull} ${bx},${by} ${x},${endY}`;
    if(stacked)path+=` V${y-13} Q${x},${y} ${x-13},${y}`;
    return {path,start};
  }
  function positionGuide(figure){
    const guide=figure.querySelector('.usage-guide'),arc=figure.querySelector('[data-branch].linked')||figure.querySelector('[data-arc].linked');
    const marker=figure.querySelector('.usage-key.linked i');
    if(!guide||!marker||!arc)return;
    if(arc.getAnimations().length||arc.parentNode.getAnimations().length)scheduleGuide(figure);
    const style=getComputedStyle(arc);
    const width=parseFloat(style.strokeDasharray)*Math.PI/50;
    guide.classList.toggle('active',width>0);
    if(!width)return;
    const ring=arc.ownerSVGElement.getBoundingClientRect(),end=marker.getBoundingClientRect();
    if(!ring.width)return;
    const box=guide.getBoundingClientRect(),r=ring.width/2,cx=ring.left+r,cy=ring.top+r;
    const stacked=end.left<ring.right;
    const x=stacked?cx-end.left+17:end.left-cx-4,y=end.top+end.height/2-cy;
    const rotation=new DOMMatrix(getComputedStyle(arc.parentNode).transform);
    const mid=Math.atan2(rotation.b,rotation.a)-parseFloat(style.strokeDashoffset)*Math.PI/50+width/2;
    const aim=stacked?0:Math.atan2(y,x);
    const delta=Math.atan2(Math.sin(aim-mid),Math.cos(aim-mid));
    const range=Math.max(0,width/2-.12);
    const angle=mid+Math.max(-range,Math.min(delta,range));
    const {path,start}=guidePath(Math.atan2(Math.sin(angle),Math.cos(angle)),r,x,y,stacked);
    guide.style.color=style.stroke;
    guide.setAttribute('viewBox',`${box.left-cx} ${box.top-cy} ${box.width} ${box.height}`);
    guide.style.transform=stacked?'scaleX(-1)':'';
    guide.querySelector('path').setAttribute('d',path);
    guide.querySelector('circle').setAttribute('cx',start[0]);
    guide.querySelector('circle').setAttribute('cy',start[1]);
  }
  function scheduleGuide(figure){
    if(figure.guideFrame)return;
    figure.guideFrame=requestAnimationFrame(()=>{
      figure.guideFrame=0;
      positionGuide(figure);
    });
  }
  function showFocus(figure,key,branch){
    const center=figure.querySelector('.usage-focus');
    text(center.querySelector('small'),branch?.dataset.name||key.querySelector('span').textContent);
    text(center.querySelector('strong'),branch?.dataset.amount||key.querySelector('strong').textContent);
    text(center.querySelector('span'),branch?.dataset.share||key.querySelector('small').textContent);
    branch?.classList.add('linked');
    figure.querySelectorAll('[data-branch]').forEach(el=>el.classList.toggle('related',!branch&&el.dataset.branch===key.dataset.item));
    const spoken=branch&&document.activeElement===key?[branch.dataset.name,branch.dataset.amount,branch.dataset.share].join(' · '):'';
    text(figure.querySelector('.usage-spoken'),spoken);
    figure.querySelector(`[data-arc="${key.dataset.item}"]`)?.classList.add('linked');
    key.classList.add('linked');
    scheduleGuide(figure);
  }
  function interactions(root){
    function highlight(el,fallback){
      const hit=el?.closest?.('[data-arc],[data-branch],[data-item]')||fallback?.closest?.('[data-item]');
      const source=root.querySelector('[data-branch].linked');
      if(hit?.classList.contains('linked')&&(!source||source===hit))return;
      root.querySelectorAll('.usage-figure .linked,.usage-figure .related,.usage-guide.active').forEach(e=>e.classList.remove('linked','related','active'));
      root.querySelectorAll('.usage-spoken').forEach(e=>text(e,''));
      if(!hit||!root.contains(hit))return;
      const figure=hit.closest('.usage-figure'),id=hit.dataset.arc??hit.dataset.branch??hit.dataset.item;
      const key=figure.querySelector(`[data-item="${id}"]`);
      if(key)showFocus(figure,key,hit.dataset.branch!=null?hit:null);
    }
    root.addEventListener('keydown',e=>{
      const key=e.target.closest('.usage-key');
      if(!key||!['ArrowLeft','ArrowRight','Escape'].includes(e.key))return;
      const figure=key.closest('.usage-figure');
      const rows=[key,...figure.querySelectorAll(`[data-branch="${key.dataset.item}"]`)];
      if(rows.length===1)return;
      e.preventDefault();
      const index=Math.max(0,rows.indexOf(figure.querySelector('[data-branch].linked')));
      const next=(index+(e.key==='ArrowLeft'?-1:1)+rows.length)%rows.length;
      highlight(e.key==='Escape'?key:rows[next]);
    });
    root.addEventListener('focusin',e=>highlight(e.target));
    root.addEventListener('pointerover',e=>highlight(e.target,document.activeElement));
    root.addEventListener('pointerout',e=>highlight(e.relatedTarget,document.activeElement));
    root.addEventListener('focusout',e=>highlight(e.relatedTarget));
    const resize=new ResizeObserver(entries=>{
      for(const {target} of entries)if(target.querySelector('.linked'))scheduleGuide(target);
    });
    root.querySelectorAll('.usage-figure').forEach(figure=>resize.observe(figure));
  }
  function files(rows,usage) {
    const sorted=rows.slice().sort((a,b)=>(b.allocated??-1)-(a.allocated??-1)||a.name.localeCompare(b.name));
    return sorted.map(r=>{
      const dir=r.kind==='directory',size=r.allocated;
      const icon=dir?'M2 5h7l2 2h11v13H2Z':'M6 2h8l5 5v15H6Z M14 2v6h5';
      const label=`<svg viewBox="0 0 24 24" aria-hidden="true"><path d="${icon}"/></svg><span>${esc(r.name)}${dir?'/':''}</span>`;
      const name=dir?`<button data-dir="${esc(r.name)}">${label}</button>`:`<span>${label}</span>`;
      const share=size!=null && usage?.allocated?percentLabel(size,usage.allocated):'—';
      const date=r.mtime?new Date(r.mtime*1000).toLocaleString('zh-CN',{hour12:false}):'—';
      return `<li><div>${name}</div><span>${size==null?'—':(r.gaps?'≈ ':r.pending||r.errors?'≥ ':'')+fmt(size)}</span><span>${share}</span><time>${date}</time></li>`;
    }).join('')||'<li class="usage-empty">此目录没有文件</li>';
  }
  return {drawChart,files,time,interactions,sync,text,identity,amount};
})();
