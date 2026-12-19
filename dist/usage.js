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
  function polar(percent,r=50){
    const angle=percent*Math.PI/50;
    return [60+Math.sin(angle)*r,60-Math.cos(angle)*r];
  }
  function wedge(start,width){
    const end=start+Math.min(width,99.99999);
    return `M${polar(start)} A50 50 0 ${width>50?1:0} 1 ${polar(end)}`;
  }
  function chart(usage){
    const total=usage.allocated,items=usage.items||segments(usage);
    let offset=0;
    const arcs=[],labels=[];
    items.forEach((e,i)=>{
      const width=percent(e.allocated,total),color=e.color||palette[i%palette.length];
      const dir=e.kind==='directory';
      const action=dir?'data-dir="'+esc(e.name)+'"':e.pick!=null?'data-pick="'+esc(e.pick)+'"':'';
      if(width>0){
        arcs.push(`<path data-arc="${i}" data-angle="${offset+width/2}" ${action} d="${wedge(offset,width)}"
          fill="none" stroke="${color}" stroke-width="13" pathLength="1"><title>${esc(e.name)} · ${fmt(e.allocated)}</title></path>`);
      }
      offset+=width;
      const tag=action?'button':'div';
      labels.push(`<${tag} data-item="${i}" class="usage-key" style="--key:${color};--share:${width}%" ${action}>
        <i></i><span>${esc(e.name)}${dir?' /':''}</span><strong>${e.gaps?'≈ ':e.pending||e.errors?'≥ ':''}${fmt(e.allocated)}</strong><small>${percentLabel(e.allocated,total)}</small>
      </${tag}>`);
    });
    const caption=usage.caption||(usage.gaps?'最近统计':usage.pending||usage.errors?'已索引占用':'目录占用');
    return `<div class="usage-ring"><svg viewBox="0 0 120 120" aria-hidden="true">
      <circle cx="60" cy="60" r="50" stroke="#eeeae1" stroke-width="13" fill="none"/>${arcs.join('')}</svg>
      <div><small>${esc(caption)}</small><strong>${fmt(total)}</strong></div></div>
      <div class="usage-keys">${labels.join('')||'目录为空'}</div>
      <svg class="usage-lead" aria-hidden="true"><path pathLength="1"/><circle r="4"/></svg>`;
  }
  function connect(figure,arc,key){
    const box=figure.getBoundingClientRect(),ring=arc.ownerSVGElement.getBoundingClientRect();
    const end=key.querySelector('i').getBoundingClientRect(),r=ring.width/2;
    const cx=ring.left+r-box.left,cy=ring.top+r-box.top;
    const angle=Number(arc.dataset.angle),p=polar(angle,54);
    const x=cx+(p[0]-60)*r/60,y=cy+(p[1]-60)*r/60;
    const tx=end.left+end.width/2-box.left,ty=end.top+end.height/2-box.top;
    const vertical=end.top>=ring.bottom&&end.left<ring.right;
    const edge=vertical?50:25;
    const span=((edge-angle+150)%100)-50;
    const start=polar(angle,61),ex=cx+(start[0]-60)*r/60,ey=cy+(start[1]-60)*r/60;
    const radius=r*61/60;
    const ax=vertical?cx:cx+radius,ay=vertical?cy+radius:cy;
    const link=figure.querySelector('.usage-lead');
    const bend=vertical?`C${ax} ${ay+20} ${tx} ${ay+10} ${tx} ${ty}`:`C${ax+28} ${ay} ${tx-28} ${ty} ${tx} ${ty}`;
    const stroke=arc.getAttribute('stroke');
    link.style.color=stroke==='#d6d3c9'?'#817e72':stroke;
    link.querySelector('path').setAttribute('d',`M${x} ${y} L${ex} ${ey} A${radius} ${radius} 0 0 ${span>0?1:0} ${ax} ${ay} ${bend}`);
    const dot=link.querySelector('circle');
    dot.setAttribute('cx',x);dot.setAttribute('cy',y);
    link.classList.add('active');
  }
  function interactions(root){
    function highlight(el){
      const hit=el?.closest?.('[data-arc],[data-item]'),figure=hit?.closest('.usage-figure');
      const id=hit?.dataset.arc??hit?.dataset.item;
      if(hit?.classList.contains('linked'))return;
      root.querySelectorAll('.linked,.usage-lead.active').forEach(e=>e.classList.remove('linked','active'));
      if(!figure||!root.contains(figure))return;
      const arc=figure.querySelector(`[data-arc="${id}"]`),key=figure.querySelector(`[data-item="${id}"]`);
      if(!arc||!key)return;
      arc.classList.add('linked');key.classList.add('linked');
      connect(figure,arc,key);
    }
    for(const type of ['pointerover','focusin'])root.addEventListener(type,e=>highlight(e.target));
    for(const type of ['pointerout','focusout'])root.addEventListener(type,e=>highlight(e.relatedTarget));
    new ResizeObserver(()=>highlight(null)).observe(root);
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
  return {chart,files,segments,time,interactions};
})();
