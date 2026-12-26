'use strict';
const Motion=(()=>{
  const enabled=window.matchMedia?.('(prefers-reduced-motion: no-preference)');
  const selected=new WeakMap();
  function timing(el,id,token){
    const style=getComputedStyle(el);
    const duration=parseFloat(style.getPropertyValue('--motion-'+token))||200;
    const easing=style.getPropertyValue('--motion-curve').trim()||'ease-out';
    return {id:'alpha-'+id,duration,easing};
  }
  enabled?.addEventListener('change',()=>{
    if(!enabled.matches)document.getAnimations().forEach(a=>{
      if(a.id.startsWith('alpha-'))a.finish();
    });
  });

  function select(group){
    if(!group||!enabled||!window.KeyframeEffect||!('pseudoElement' in KeyframeEffect.prototype))return;
    const item=group.querySelector('button.active,button[aria-pressed=true],label:has(:checked)');
    const previous=selected.get(group);
    selected.set(group,item);
    if(!enabled.matches||!previous||!item||item===previous)return;
    const from=previous.getBoundingClientRect(),to=item.getBoundingClientRect();
    if(!from.width||!to.width||!from.height||!to.height)return;
    const x=from.left-to.left,y=from.top-to.top;
    const start=`translate(${x}px,${y}px) scale(${from.width/to.width},${from.height/to.height})`;
    item.animate({transform:[start,'none']},{...timing(item,'choice','switch'),pseudoElement:'::before'});
  }

  function arrive(panel){
    if(!enabled?.matches||!panel.animate)return;
    panel.getAnimations().forEach(a=>{if(a.id==='alpha-arrive')a.cancel();});
    panel.animate({opacity:[.45,1],transform:['translateY(6px)','none']},timing(panel,'arrive','switch'));
  }

  // Keep the native details content mounted until the closing motion finishes.
  // A second click starts at the current height, even halfway through a fold.
  function fold(panel,open){
    const details=panel.closest('details');
    function show(visible){
      if(details)details.open=visible;
      else panel.hidden=!visible;
    }
    const visible=details?details.open:!panel.hidden;
    const height=visible?panel.getBoundingClientRect().height:0;
    const opacity=visible?getComputedStyle(panel).opacity:0;
    for(const a of panel.getAnimations?.()||[]){
      if(a.id==='alpha-fold'){a.onfinish=null;a.cancel();}
    }
    panel.inert=false;
    if(!enabled?.matches||!panel.animate)return show(open);
    show(true);
    panel.inert=!open;
    const end=open?panel.firstElementChild.getBoundingClientRect().height:0;
    const animation=panel.animate({height:[height+'px',end+'px'],opacity:[opacity,open?1:0]},{
      ...timing(panel,'fold',open?'enter':'exit'),fill:'both'
    });
    animation.onfinish=()=>{
      show(open);
      panel.inert=false;
      animation.cancel();
    };
  }

  function toggle(event){
    const summary=event.target.closest('summary');
    if(!summary||event.defaultPrevented||!enabled?.matches)return;
    const panel=summary.nextElementSibling;
    event.preventDefault();
    fold(panel,!summary.parentElement.open||panel.inert);
  }

  function layout(list){
    const groups=list.querySelectorAll('[data-flow-group]'),result=new Map();
    for(const group of groups.length?groups:[list]){
      const {top,height}=group.getBoundingClientRect();
      const rows=new Map();
      for(const el of group.querySelectorAll('[data-flow]')){
        const box=el.getBoundingClientRect();
        rows.set(el.dataset.flow,{el,y:box.top-top,height:box.height});
      }
      result.set(group.dataset.flowGroup,{group,height,rows});
    }
    return result;
  }
  function moveRows(first,last,timing){
    const limit=Math.min(innerHeight/3,240);
    const distance=d=>Math.max(-limit,Math.min(limit,d));
    const el=last.group;
    if(!first)return el.animate({opacity:[0,1],transform:['translateY(9px)','none']},timing);
    if(first.height!==last.height&&el.localName!=='tbody'){
      const start=last.height+distance(first.height-last.height);
      el.animate({height:[start+'px',last.height+'px'],overflow:['clip','clip']},timing);
    }
    const overlap=[...last.rows.keys()].some(key=>first.rows.has(key));
    let edge=first.rows.values().next().value?.y||0;
    for(const [key,row] of last.rows){
      const prev=first.rows.get(key);
      if(prev)edge=prev.y+prev.height;
      const dy=overlap?distance((prev?.y??edge)-row.y):9;
      const clip=overlap?Math.max(0,row.height-(prev?.height||0)):0;
      if(prev&&Math.abs(dy)<1&&clip<1)continue;
      const frames={transform:[`translateY(${dy}px)`,'none']};
      if(!prev)frames.opacity=[0,1];
      if(clip)frames.clipPath=[`inset(0 0 ${clip}px)`,'inset(0)'];
      row.el.animate(frames,timing);
    }
  }

  // Read layouts before and after a user-initiated render. Polls bypass this.
  function reflow(list,render){
    if(!enabled?.matches||!list.animate||!list.getClientRects().length)return render();
    const first=layout(list);
    for(const {group} of first.values()){
      group.getAnimations().forEach(a=>{if(a.id==='alpha-flow')a.cancel();});
    }
    render();
    const options=timing(list,'flow','flow');
    const last=layout(list);
    for(const [key,group] of last)moveRows(first.get(key),group,options);
  }
  return {fold,toggle,reflow,select,arrive};
})();
