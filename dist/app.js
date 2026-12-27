'use strict';
const $ = id => document.getElementById(id);
const {esc,fmt}=DiskCapacity;
function message(text) { $('message').textContent = text; $('message').hidden = !text; }

function directoryPage(rows,requested){
  const size=10,pages=Math.max(1,Math.ceil(rows.length/size));
  const page=Math.max(0,Math.min(requested,pages-1));
  return {page,pages,items:rows.slice(page*size,(page+1)*size)};
}
function directoryPager(prefix,render,list) {
  const search=$(prefix+'Search'),pager=$(prefix+'Pager');
  const filter=$(prefix+'Filter');
  const previous=pager.querySelector('[data-prev]'),next=pager.querySelector('[data-next]');
  let page=0;
  function change(delta){
    page+=delta;
    Motion.reflow(list,render);
    search.scrollIntoView({block:'nearest'});
  }
  previous.addEventListener('click',()=>change(-1));
  next.addEventListener('click',()=>change(1));
  function first(){page=0;Motion.reflow(list,render);}
  search.addEventListener('input',first);
  if(filter){
    list.addEventListener('click',Motion.toggle);
    filter.addEventListener('change',()=>{first();Motion.select(filter);});
    Motion.select(filter);
  }
  return {
    reset(saved){
      search.value=saved?.query||'';page=saved?.page||0;pager.hidden=true;
      if(!filter)return;
      const choice=saved&&[...filter.querySelectorAll('input')].find(el=>el.value===saved.filter);
      (choice||filter.querySelector('input')).checked=true;
      Motion.select(filter);
    },
    get page(){return page;},
    get filter(){return filter?.querySelector(':checked')?.value||'all';},
    slice(rows){
      const result=directoryPage(rows,page);
      page=result.page;
      const pages=result.pages;
      pager.hidden=pages===1;
      previous.disabled=page===0;
      next.disabled=page===pages-1;
      pager.querySelector('span').textContent=`第 ${page+1} / ${pages} 页`;
      return result.items;
    }
  };
}

const containerStates={
  running:'运行中',exited:'已停止',restarting:'重启中',paused:'已暂停',created:'尚未启动',
  removing:'移除中',dead:'异常',missing:'未找到',unknown:'状态未知'
};
function containerStatus(state){
  return `<span class="container-state" data-state="${esc(state)}">${esc(containerStates[state]||state||'状态未知')}</span>`;
}

function containerIdentifier(id){
  return `<span class="container-id">
    <code title="${esc(id)}">${esc(id)}</code>
    <button type="button" data-copy-id="${esc(id)}" aria-label="复制容器 ID">复制 ID</button>
    <span role="status"></span>
  </span>`;
}
async function copyContainerText(event){
  const button=event.target.closest('[data-copy-ssh],[data-copy-id]');
  if(!button)return;
  const status=button.nextElementSibling;
  try{await AlphaClipboard.writeText(button.previousElementSibling.textContent);status.textContent='已复制';}
  catch{status.textContent='复制失败，请手动复制。';}
}
