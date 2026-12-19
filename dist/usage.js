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
  function drawChart(figure,usage){
    const items=chart(usage);
    if(!figure.querySelector('.usage-ring')){
      figure.innerHTML=`<div class="usage-ring"><svg viewBox="0 0 120 120" aria-hidden="true" fill="none" stroke-width="13">
        <circle cx="60" cy="60" r="50" stroke="#eeeae1"/><g transform="rotate(-90 60 60)"></g></svg>
        <div class="usage-total"><small></small><strong></strong></div>
        <div class="usage-focus" aria-hidden="true"><small></small><strong></strong><span></span></div></div>
        <div class="usage-keys"></div><span class="usage-empty">目录为空</span>`;
    }
    const caption=usage.caption||(usage.gaps?'最近统计':usage.pending||usage.errors?'已索引占用':'目录占用');
    text(figure.querySelector('.usage-total small'),caption);
    text(figure.querySelector('.usage-total strong'),fmt(usage.allocated));
    const keys=figure.querySelector('.usage-keys');
    keys.hidden=!items.length;
    figure.querySelector('.usage-empty').hidden=!!items.length;
    // Adjacent arcs share a moving boundary even when two items swap ranks.
    sync(figure.querySelector('svg g'),items,arc,(el,item,i)=>{
      el.dataset.arc=i;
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
    if(active)showFocus(figure,active);
  }
  function showFocus(figure,key){
    const center=figure.querySelector('.usage-focus');
    text(center.querySelector('small'),key.querySelector('span').textContent);
    text(center.querySelector('strong'),key.querySelector('strong').textContent);
    text(center.querySelector('span'),key.querySelector('small').textContent);
    figure.querySelector(`[data-arc="${key.dataset.item}"]`)?.classList.add('linked');
    key.classList.add('linked');
  }
  function interactions(root){
    function highlight(el){
      const hit=el?.closest?.('[data-arc],[data-item]');
      if(hit?.classList.contains('linked'))return;
      root.querySelectorAll('.usage-figure .linked').forEach(e=>e.classList.remove('linked'));
      if(!hit||!root.contains(hit))return;
      const figure=hit.closest('.usage-figure'),id=hit.dataset.arc??hit.dataset.item;
      const key=figure.querySelector(`[data-item="${id}"]`);
      if(key)showFocus(figure,key);
    }
    for(const type of ['pointerover','focusin'])root.addEventListener(type,e=>highlight(e.target));
    for(const type of ['pointerout','focusout'])root.addEventListener(type,e=>highlight(e.relatedTarget));
  }
  function files(rows,usage) {
    const known=new Map(usage?.entries.map(e=>[e.name,e]));
    const bytes=r=>{
      const item=known.get(r.name);
      return item && item.kind===r.kind && !item.errors?item.allocated:r.allocated;
    };
    const sorted=rows.slice().sort((a,b)=>(bytes(b)??-1)-(bytes(a)??-1)||a.name.localeCompare(b.name));
    return sorted.map(r=>{
      const dir=r.kind==='directory',size=bytes(r);
      const icon=dir?'M2 5h7l2 2h11v13H2Z':'M6 2h8l5 5v15H6Z M14 2v6h5';
      const label=`<svg viewBox="0 0 24 24" aria-hidden="true"><path d="${icon}"/></svg><span>${esc(r.name)}${dir?'/':''}</span>`;
      const name=dir?`<button data-dir="${esc(r.name)}">${label}</button>`:`<span>${label}</span>`;
      const share=size!=null && usage?.allocated?percentLabel(size,usage.allocated):'—';
      const date=r.mtime?new Date(r.mtime*1000).toLocaleString('zh-CN',{hour12:false}):'—';
      return `<li><div>${name}</div><span>${size==null?'—':(r.gaps?'≈ ':r.pending||r.errors?'≥ ':'')+fmt(size)}</span><span>${share}</span><time>${date}</time></li>`;
    }).join('')||'<li class="usage-empty">此目录没有文件</li>';
  }
  return {chart,drawChart,files,segments,time,amount,interactions,sync,text};
})();
